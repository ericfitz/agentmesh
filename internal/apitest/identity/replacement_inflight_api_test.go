//go:build apitest

package identity_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

func TestInFlightReplacement(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) { c.DBMaxOpenConns = 3; c.Registration = "enrollment" })
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	x := fixture.NewAgent(t, in.Env)
	var reset resetResp
	if st := in.JSON(t, "POST", fmt.Sprintf("/v1/identities/%d/reset-credential", x.ID), &admin, nil, &reset); st != 200 || reset.EnrollmentToken == "" {
		t.Fatalf("reset HTTP %d", st)
	}
	body := fmt.Sprintf(`{"client_name":%q}`, x.Name)
	header := "Bearer " + reset.EnrollmentToken
	reached, release := hook.Pause(t, "identity.register.before_spend")
	defer release()
	done := make(chan int, 1)
	go func() {
		st, _, _, err := tryRawReq(t.Context(), in, "POST", "/oauth/register", "application/json", body, "Authorization", header)
		if err != nil {
			st = 0
		}
		done <- st
	}()
	select {
	case <-reached:
	case code := <-done:
		t.Fatalf("replacement HTTP %d before pause", code)
	case <-time.After(30 * time.Second):
		t.Fatal("replacement did not reach pause")
	}
	st, h, raw := rawReq(t, in, "POST", "/oauth/register", "application/json", body, "Authorization", header)
	var e struct{ Error string }
	if st != 429 || h.Get("Retry-After") != "1" || json.Unmarshal(raw, &e) != nil || e.Error != "temporarily_unavailable" {
		t.Fatalf("concurrent replacement HTTP %d", st)
	}
	if got := in.Store.SQL().Stats().InUse; got != 1 {
		t.Fatalf("connections in use %d, want one held transaction", got)
	}
	release()
	if code := <-done; code != 201 {
		t.Fatalf("replacement HTTP %d", code)
	}
}
