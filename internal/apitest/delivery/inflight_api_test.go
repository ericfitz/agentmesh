//go:build apitest

package delivery

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

// Stop two different writes before either takes X's identity row. Each has
// a connection. Y and the administrator must still be able to make progress.
func TestInFlightIsolation(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) { c.DBMaxOpenConns = 4; c.DBMaxIdleConns = 4 })
	x := fixture.NewAgent(t, in.Env)
	y := fixture.NewAgent(t, in.Env)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	session := openSession(t, in, x, nil, 201)
	touch := sessionsPath + "/" + session.Id + "/touch"
	path := subPath(fixture.NewChannel(t, in.Env, x))
	measure := func(method, path string, a *fixture.Agent) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		status, _, err := in.TryDo(ctx, method, path, a, nil)
		if err != nil || status != 200 {
			t.Fatalf("%s HTTP %d, transport error %t", method, status, err != nil)
		}
	}
	reset := func(id int64) {
		measure("POST", fmt.Sprintf("/v1/identities/%d/reset-credential", id), &admin)
	}
	read := func() { measure("GET", "/v1/whoami", &y) }
	pause := func(point, method, path string) func() {
		t.Helper()
		reached, release := hook.Pause(t, point)
		done := make(chan int, 1)
		go func() {
			status, _, err := in.TryDo(t.Context(), method, path, &x, nil)
			if err != nil {
				status = 0
			}
			done <- status
		}()
		select {
		case <-reached:
		case code := <-done:
			t.Fatalf("%s returned HTTP %d before pause", point, code)
		case <-time.After(30 * time.Second):
			t.Fatalf("timeout at %s", point)
		}
		return func() {
			release()
			// Reset may invalidate X's credential while its requests are paused.
			if code := <-done; code != 200 && code != 201 && code != 401 {
				t.Errorf("%s returned HTTP %d", point, code)
			}
		}
	}
	defer pause("delivery.open.before_lock", "POST", sessionsPath)()
	defer pause("delivery.subscribe.before_lock", "PUT", path)()
	read()
	before := in.Store.SQL().Stats()
	for _, target := range []string{sessionsPath, touch, "/v1/enrollment-tokens"} {
		var body any
		if target == "/v1/enrollment-tokens" {
			body = map[string]int{"uses": 1}
		}
		status, raw := in.Do(t, "POST", target, &x, body, "Agentmesh-Session", session.Id)
		code, retry, _ := in.Problem(t, raw)
		if status != 429 || code != "rate_limited" || !retry {
			t.Fatalf("over limit: HTTP %d retryable=%t", status, retry)
		}
	}
	if after := in.Store.SQL().Stats(); after.InUse != 2 || after.WaitCount != before.WaitCount {
		t.Errorf("refused writes left %d active and %d pool waits", after.InUse, after.WaitCount-before.WaitCount)
	}
	// Keep touching until the administrator resets X. A 401 is possible
	// once the reset has invalidated its server token.
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	finished := make(chan int, 1)
	started := make(chan struct{})
	go func() {
		defer close(finished)
		for i := 0; ctx.Err() == nil; i++ {
			status, _, err := in.TryDo(ctx, "POST", touch, &x, nil)
			if ctx.Err() != nil {
				return
			}
			if err != nil || (status != 429 && (i == 0 || status != 401)) {
				finished <- status
				return
			}
			if i == 0 {
				close(started)
			}
			if status == 401 {
				return
			}
		}
	}()
	select {
	case <-started:
	case code := <-finished:
		t.Fatalf("first touch HTTP %d", code)
	}
	read()
	reset(x.ID)
	stop()
	if code, ok := <-finished; ok {
		t.Fatalf("repeated touch HTTP %d", code)
	}
}
