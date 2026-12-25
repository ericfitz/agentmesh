//go:build apitest

package cross

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

const scopesPath = "/v1/scopes"

func TestRule_access_33_CreateScope(t *testing.T) {
	in := apitest.StartReal(t)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	name := in.Env.Unique("team")
	var scope api.Scope
	if st := in.JSON(t, "POST", scopesPath, &admin, map[string]string{"name": name}, &scope); st != 201 {
		t.Fatalf("create HTTP %d", st)
	}
	if scope.Id <= 0 || scope.Name != name || scope.State != "open" || time.Time(scope.CreatedAt).IsZero() || scope.DoneAt != nil || scope.RetiredAt != nil {
		t.Fatalf("scope %+v", scope)
	}
	// The scope is usable at once: the controller provisions a team in it.
	var ch api.Channel
	if st := in.JSON(t, "POST", "/v1/channels", &admin, map[string]string{"name": name + "/chat", "kind": "chat"}, &ch); st != 201 || ch.Scope == nil || *ch.Scope != scope.Id {
		t.Fatalf("channel in the new scope: HTTP %d %+v", st, ch)
	}
	prefix := in.Env.Unique("used")
	createChat(t, in, admin, prefix+"/chat")
	for _, tc := range []struct {
		label, name, code string
		status            int
	}{
		{"taken", name, "conflict", 409},
		{"channel prefix", prefix, "conflict", 409},
		{"reserved", "general", "validation", 400},
	} {
		t.Run(tc.label, func(t *testing.T) {
			st, raw := in.Do(t, "POST", scopesPath, &admin, map[string]string{"name": tc.name})
			requireProblem(t, st, raw, tc.status, tc.code, false)
		})
	}
}

// An administrator demoted while the request waits for its locks creates nothing.
func TestCreateScope_AfterActorDemoted(t *testing.T) {
	in := apitest.StartReal(t)
	fixture.NewAgent(t, in.Env, fixture.WithAdmin()) // preserve a live administrator
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	name := in.Env.Unique("demoted")
	st, raw := pausedDo(t, in, admin, "POST", scopesPath, map[string]string{"name": name}, "chat.create_scope.before_lock",
		func() { changeAdmin(t, in, admin, false) })
	requireProblem(t, st, raw, 403, "forbidden", false)
	checkCount(t, in, 0, "SELECT COUNT(*) FROM scopes WHERE name="+in.Env.DB.Dialect().Placeholder(1), name)
}

// A new scope and a channel under its name, in both orders: the second waits
// for the first to commit, then sees it (access-31, access-33).
func TestRule_access_33_PrefixRace(t *testing.T) {
	in := apitest.StartReal(t)
	// Two callers, so the wait is for the prefix and not for one caller's row.
	a, b := fixture.NewAgent(t, in.Env, fixture.WithAdmin()), fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	race := func(t *testing.T, point, firstPath string, first any, secondPath string, second any) raceOutcome {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		reached, release := hook.Pause(t, point)
		defer release()
		one, two, waiting := make(chan raceOutcome, 1), make(chan raceOutcome, 1), make(chan error, 1)
		go func() {
			st, raw, err := in.TryDo(ctx, "POST", firstPath, &a, first)
			one <- raceOutcome{st, raw, err}
		}()
		select {
		case <-reached:
		case <-one:
			t.Fatalf("first request ended before %s", point)
		}
		go func() {
			st, raw, err := in.TryDo(ctx, "POST", secondPath, &b, second)
			two <- raceOutcome{st, raw, err}
			waiting <- err
		}()
		in.Env.WaitForLockWaiter(t, waiting)
		release()
		if r := <-one; r.err != nil || r.status != 201 {
			t.Fatalf("first request: HTTP %d, transport failed %v", r.status, r.err != nil)
		}
		r := <-two
		if r.err != nil {
			t.Fatal("second request: transport failed")
		}
		return r
	}
	t.Run("channel first", func(t *testing.T) {
		name := in.Env.Unique("chfirst")
		r := race(t, "channels.create.after_insert", "/v1/channels", map[string]string{"name": name + "/chat", "kind": "chat"},
			scopesPath, map[string]string{"name": name})
		requireProblem(t, r.status, r.raw, 409, "conflict", false)
		checkCount(t, in, 0, "SELECT COUNT(*) FROM scopes WHERE name="+in.Env.DB.Dialect().Placeholder(1), name)
	})
	t.Run("scope first", func(t *testing.T) {
		name := in.Env.Unique("scfirst")
		r := race(t, "channels.create_scope.after_insert", scopesPath, map[string]string{"name": name},
			"/v1/channels", map[string]string{"name": name + "/chat", "kind": "chat"})
		var ch api.Channel
		if r.status != 201 || json.Unmarshal(r.raw, &ch) != nil || ch.Scope == nil {
			t.Fatalf("channel after the scope: HTTP %d, want 201 inside the scope", r.status)
		}
	})
}
