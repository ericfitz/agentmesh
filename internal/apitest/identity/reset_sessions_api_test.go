//go:build apitest

package identity_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

// resetCredential ends every unclosed session of the identity (ADR 0005
// Decision 24 amendment, issue #179). This fails if the handler skips it.
func TestRule_identity_52_ResetEndsSessions(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	target := fixture.NewAgent(t, in.Env)
	for range 2 {
		st, _, raw := rawReq(t, in, http.MethodPost, "/v1/sessions", "application/json", `{}`, "Authorization", "Bearer "+target.Token)
		if st != http.StatusCreated {
			t.Fatalf("openSession = %d (%s), want 201", st, safeErrCode(raw))
		}
	}
	db := in.Env.DB
	p := db.Dialect().Placeholder(1)
	count := func() int {
		var n int
		if err := db.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sessions WHERE closed_at IS NULL AND identity_id="+p, target.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(); n != 2 {
		t.Fatalf("%d unclosed sessions before reset, want 2", n)
	}
	st, _, raw := rawReq(t, in, http.MethodPost, fmt.Sprintf("/v1/identities/%d/reset-credential", target.ID), "", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusOK {
		t.Fatalf("resetCredential = %d (%s), want 200", st, safeErrCode(raw))
	}
	if n := count(); n != 0 {
		t.Fatalf("%d unclosed sessions after reset, want 0", n)
	}
	if st, _, _ := rawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+target.Token); st != http.StatusUnauthorized {
		t.Fatalf("old server token after reset = %d, want 401", st)
	}
}
