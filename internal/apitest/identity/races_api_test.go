//go:build apitest

package identity_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

// Joint 3: two-replica revocation and Stream A write races.
// Note: TestRule_api_72_LastAdminRace (two-replica mutual & self last-admin
// retirement races, forced both orders + 20 unsynchronized rounds) lives in
// retire_api_test.go in this package.

func TestRule_identity_57_ResetTokenRevokedOnEveryReplica(t *testing.T) {
	a, b := apitest.StartRealPair(t)
	adm := fixture.NewAgent(t, a.Env, fixture.WithAdmin())
	target := fixture.NewAgent(t, a.Env)
	var reset resetResp
	if st := a.JSON(t, "POST", fmt.Sprintf("/v1/identities/%d/reset-credential", target.ID), &adm, nil, &reset); st != 200 {
		t.Fatalf("reset on A: HTTP %d", st)
	}
	if peek, err := newIdentitiesStore(b).PeekEnrollToken(t.Context(), b.Store.SQL(), reset.EnrollmentToken); err != nil || !peek.Replaces || peek.UsesLeft != 1 || peek.RevokedAt != nil {
		t.Fatal("expected a live replacement token on B")
	}
	if st, _ := a.Do(t, "POST", retireURL(target.ID), &adm, nil); st != 200 {
		t.Fatalf("retire on A: HTTP %d", st)
	}
	st, _, raw := rawReq(t, b, "POST", "/oauth/register", "application/json", fmt.Sprintf(`{"client_name":%q}`, target.Name), "Authorization", "Bearer "+reset.EnrollmentToken)
	if st != 401 || safeErrCode(raw) != "invalid_client" {
		t.Fatalf("post-retire registration on B = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}
}

func TestRetire_RacesTokenIssue(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	adm := fixture.NewAgent(t, a.Env, fixture.WithAdmin())

	createAgent := func(t *testing.T, label string) (int64, string, string) {
		t.Helper()
		name := a.Env.Unique(label)
		st, _, raw := rawReq(t, a, http.MethodPost, "/v1/identities", "application/json",
			fmt.Sprintf(`{"name":%q,"kind":"agent"}`, name),
			"Authorization", "Bearer "+adm.Token)
		if st != http.StatusCreated {
			t.Fatalf("createIdentity = %d (%s)", st, safeErrCode(raw))
		}
		var created api.CreatedIdentity
		decodeJSON(t, raw, &created, "createIdentity")
		return created.Identity.Id, name, *created.ClientSecret
	}

	t.Run("retire_first", func(t *testing.T) {
		id, name, sec := createAgent(t, "rtokapi1")
		release, tokDone := pauseClientReq(t, "identity.token.before_lock", a, http.MethodPost, "/oauth/token",
			"application/x-www-form-urlencoded", "grant_type=client_credentials",
			"Authorization", basicHeader(name, sec))
		defer release()

		st, _, raw := rawReq(t, b, http.MethodPost, retireURL(id), "", "", "Authorization", "Bearer "+adm.Token)
		if st != http.StatusOK {
			t.Fatalf("retire on B = %d (%s)", st, safeErrCode(raw))
		}
		release()
		got := awaitPausedReq(t, tokDone)
		if got.status != http.StatusUnauthorized || safeErrCode(got.raw) != "invalid_client" {
			t.Fatalf("token request after retire = %d (%s), want 401 invalid_client", got.status, safeErrCode(got.raw))
		}
		if n := countInt(t, a, "SELECT count(*) FROM server_tokens WHERE identity_id = "+a.Store.Dialect().Placeholder(1), id); n != 0 {
			t.Fatalf("server_tokens count after retire = %d, want 0", n)
		}
	})

	t.Run("issue_first", func(t *testing.T) {
		id, name, sec := createAgent(t, "rtokapi2")
		release, retDone := pauseClientReq(t, "identity.retire.before_lock", b, http.MethodPost, retireURL(id),
			"", "", "Authorization", "Bearer "+adm.Token)
		defer release()

		st, _, raw := rawReq(t, a, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials",
			"Authorization", basicHeader(name, sec))
		if st != http.StatusOK {
			t.Fatalf("token issue on A = %d (%s)", st, safeErrCode(raw))
		}
		var tokResp api.TokenResponse
		decodeJSON(t, raw, &tokResp, "token")
		if st, _, _ := rawReq(t, a, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tokResp.AccessToken); st != http.StatusOK {
			t.Fatalf("issued token whoami before retire = %d, want 200", st)
		}

		release()
		got := awaitPausedReq(t, retDone)
		if got.status != http.StatusOK {
			t.Fatalf("retire on B = %d (%s), want 200", got.status, safeErrCode(got.raw))
		}
		if n := countInt(t, a, "SELECT count(*) FROM server_tokens WHERE identity_id = "+a.Store.Dialect().Placeholder(1), id); n != 0 {
			t.Fatalf("server_tokens count after retire = %d, want 0", n)
		}
		for label, inst := range map[string]*apitest.Instance{"A": a, "B": b} {
			st, _, raw := rawReq(t, inst, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tokResp.AccessToken)
			if st != http.StatusUnauthorized || safeErrCode(raw) != "unauthenticated" {
				t.Fatalf("issued token whoami on %s after retire = %d (%s), want 401 unauthenticated", label, st, safeErrCode(raw))
			}
		}
	})
}

type adminWriteCase struct {
	name      string
	hookPoint string
	method    string
	setup     func(t *testing.T, a *apitest.Instance, otherAdmin fixture.Agent) (path, body string, checkUnchanged func(t *testing.T))
}

func adminWriteCases() []adminWriteCase {
	return []adminWriteCase{
		{
			name:      "createIdentity",
			hookPoint: "identity.create.before_lock",
			method:    http.MethodPost,
			setup: func(t *testing.T, a *apitest.Instance, _ fixture.Agent) (string, string, func(*testing.T)) {
				scope := fixture.NewScope(t, a.Env, a.Env.Unique("actor"))
				newName := a.Env.Unique("awcr")
				return "/v1/identities", fmt.Sprintf(`{"name":%q,"kind":"agent","scope":%d}`, newName, scope), func(t *testing.T) {
					t.Helper()
					if n := countInt(t, a, "SELECT count(*) FROM identities WHERE name = "+a.Store.Dialect().Placeholder(1), newName); n != 0 {
						t.Fatalf("denied createIdentity created %d rows for %s", n, newName)
					}
				}
			},
		},
		{
			name:      "createEnrollmentToken",
			hookPoint: "identity.create_enrollment_token.before_lock",
			method:    http.MethodPost,
			setup: func(t *testing.T, a *apitest.Instance, _ fixture.Agent) (string, string, func(*testing.T)) {
				scope := fixture.NewScope(t, a.Env, a.Env.Unique("actor"))
				lbl := a.Env.Unique("awet")
				return "/v1/enrollment-tokens", fmt.Sprintf(`{"uses":1,"label":%q,"scope":%d}`, lbl, scope), func(t *testing.T) {
					t.Helper()
					if n := countInt(t, a, "SELECT count(*) FROM enroll_tokens WHERE label = "+a.Store.Dialect().Placeholder(1), lbl); n != 0 {
						t.Fatalf("denied createEnrollmentToken created %d rows for label %s", n, lbl)
					}
				}
			},
		},
		{
			name:      "revokeEnrollmentToken",
			hookPoint: "identity.revoke_enrollment_token.before_lock",
			method:    http.MethodPost,
			setup: func(t *testing.T, a *apitest.Instance, otherAdmin fixture.Agent) (string, string, func(*testing.T)) {
				st, _, raw := rawReq(t, a, http.MethodPost, "/v1/enrollment-tokens", "application/json", `{"uses":1}`,
					"Authorization", "Bearer "+otherAdmin.Token)
				if st != http.StatusCreated {
					t.Fatalf("seed enroll token = %d (%s)", st, safeErrCode(raw))
				}
				var tok api.CreatedEnrollmentToken
				decodeJSON(t, raw, &tok, "seed enroll token")
				tokID := tok.EnrollmentToken.Id
				return fmt.Sprintf("/v1/enrollment-tokens/%d/revoke", tokID), "", func(t *testing.T) {
					t.Helper()
					if n := countInt(t, a, "SELECT count(*) FROM enroll_tokens WHERE id = "+a.Store.Dialect().Placeholder(1)+" AND revoked_at IS NULL", tokID); n != 1 {
						t.Fatalf("denied revokeEnrollmentToken revoked token %d", tokID)
					}
				}
			},
		},
		{
			name:      "retireIdentity",
			hookPoint: "identity.retire.before_lock",
			method:    http.MethodPost,
			setup: func(t *testing.T, a *apitest.Instance, _ fixture.Agent) (string, string, func(*testing.T)) {
				victim := fixture.NewAgent(t, a.Env)
				return retireURL(victim.ID), "", func(t *testing.T) {
					t.Helper()
					if st, _, _ := rawReq(t, a, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+victim.Token); st != http.StatusOK {
						t.Fatalf("denied retireIdentity invalidated victim token (HTTP %d)", st)
					}
					if n := countInt(t, a, "SELECT count(*) FROM identities WHERE id = "+a.Store.Dialect().Placeholder(1)+" AND retired_at IS NULL", victim.ID); n != 1 {
						t.Fatalf("denied retireIdentity retired victim %d", victim.ID)
					}
				}
			},
		},
	}
}

func runAdminWriteActorRace(t *testing.T, wantStatus int, wantCode string, mutateActor func(t *testing.T, b *apitest.Instance, otherAdmin, actor fixture.Agent)) {
	t.Helper()
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	otherAdmin := fixture.NewAgent(t, a.Env, fixture.WithAdmin())

	for _, tc := range adminWriteCases() {
		t.Run(tc.name, func(t *testing.T) {
			actor := fixture.NewAgent(t, a.Env, fixture.WithAdmin())
			path, body, checkUnchanged := tc.setup(t, a, otherAdmin)
			ct := ""
			if body != "" {
				ct = "application/json"
			}
			release, done := pauseClientReq(t, tc.hookPoint, a, tc.method, path, ct, body, "Authorization", "Bearer "+actor.Token)
			defer release()

			mutateActor(t, b, otherAdmin, actor)
			release()

			got := awaitPausedReq(t, done)
			if got.status != wantStatus || safeErrCode(got.raw) != wantCode {
				t.Fatalf("%s = %d (%s), want %d %s", tc.name, got.status, safeErrCode(got.raw), wantStatus, wantCode)
			}
			checkUnchanged(t)
			// A caller refused at the in-transaction recheck is not audited
			// (ADR 0005 Decision 34).
			for line := range strings.SplitSeq(a.LogText(), "\n") {
				var rec map[string]any
				if json.Unmarshal([]byte(line), &rec) == nil && rec["audit"] == true && rec["actor"] == actor.Name {
					t.Fatalf("%s: refused caller was audited: operation %v outcome %v", tc.name, rec["operation"], rec["outcome"])
				}
			}
		})
	}
}

func TestAdminWrite_AfterActorRetired(t *testing.T) {
	runAdminWriteActorRace(t, http.StatusUnauthorized, "unauthenticated", func(t *testing.T, b *apitest.Instance, otherAdmin, actor fixture.Agent) {
		t.Helper()
		st, _, raw := rawReq(t, b, http.MethodPost, retireURL(actor.ID), "", "", "Authorization", "Bearer "+otherAdmin.Token)
		if st != http.StatusOK {
			t.Fatalf("retire actor on B = %d (%s)", st, safeErrCode(raw))
		}
	})
}

// TestAdminWrite_AfterActorDemoted demotes the acting admin through the store's
// RemoveAdmin directly (there is no HTTP demotion endpoint in Part 2; host/DB
// writers are trusted administrators under the deployment model).
func TestAdminWrite_AfterActorDemoted(t *testing.T) {
	runAdminWriteActorRace(t, http.StatusForbidden, "forbidden", func(t *testing.T, b *apitest.Instance, _, actor fixture.Agent) {
		t.Helper()
		ids := newIdentitiesStore(b)
		if err := b.Store.InTx(t.Context(), func(tx *sql.Tx) error {
			return ids.RemoveAdmin(t.Context(), tx, actor.ID, false)
		}); err != nil {
			t.Fatalf("demote actor on B: %v", err)
		}
	})
}
