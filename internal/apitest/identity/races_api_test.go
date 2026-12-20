//go:build apitest

package identity_test

import (
	"database/sql"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

// Joint 3: two-replica revocation and Stream A write races.
// Note: TestRule_api_72_LastAdminRace (two-replica mutual & self last-admin
// retirement races, forced both orders + 20 unsynchronized rounds) lives in
// retire_api_test.go in this package.

func TestRule_identity_57_RevokedOnEveryReplica(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
		c.RegistrationTokenGrace = 10 * time.Minute
	})
	adm := fixture.NewAgent(t, a.Env, fixture.WithAdmin())

	createAgent := func(prefix string) (api.CreatedIdentity, string) {
		t.Helper()
		name := a.Env.Unique(prefix)
		st, _, raw := rawReq(t, a, http.MethodPost, "/v1/identities", "application/json",
			fmt.Sprintf(`{"name":%q,"kind":"agent"}`, name),
			"Authorization", "Bearer "+adm.Token)
		if st != http.StatusCreated {
			t.Fatalf("createIdentity(%s) = %d (%s)", prefix, st, safeErrCode(raw))
		}
		var out api.CreatedIdentity
		decodeJSON(t, raw, &out, "createIdentity")
		return out, name
	}

	created, targetName := createAgent("rev57rep")
	currSecret := *created.ClientSecret
	currReg := *created.RegistrationAccessToken

	st, _, raw := rawReq(t, b, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials",
		"Authorization", basicHeader(targetName, currSecret))
	if st != http.StatusOK {
		t.Fatalf("pre-retire /oauth/token on B = %d (%s)", st, safeErrCode(raw))
	}
	var tokResp api.TokenResponse
	decodeJSON(t, raw, &tokResp, "token")
	if st, _, _ := rawReq(t, b, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tokResp.AccessToken); st != http.StatusOK {
		t.Fatalf("pre-retire /v1/whoami on B = %d, want 200", st)
	}

	st, _, raw = rawReq(t, a, http.MethodPost, "/v1/enrollment-tokens", "application/json",
		fmt.Sprintf(`{"uses":1,"identity_name":%q}`, targetName),
		"Authorization", "Bearer "+adm.Token)
	if st != http.StatusCreated {
		t.Fatalf("createEnrollmentToken = %d (%s)", st, safeErrCode(raw))
	}
	var boundTok api.CreatedEnrollmentToken
	decodeJSON(t, raw, &boundTok, "createEnrollmentToken")

	// Prepare a second rotated agent without calling /oauth/token (Decision 42
	// ends grace on /oauth/token) so BOTH graceReg (in its grace_until window)
	// and rotReg are demonstrably valid on B right before retirement on A
	// (Task A.16 / Decision 45).
	graceCreated, graceName := createAgent("rev57grc")
	graceReg := *graceCreated.RegistrationAccessToken
	st, _, raw = rawReq(t, a, http.MethodPut, "/oauth/register/"+graceName, "application/json",
		fmt.Sprintf(`{"client_id":%q,"token_endpoint_auth_method":"client_secret_basic"}`, graceName),
		"Authorization", "Bearer "+graceReg)
	if st != http.StatusOK {
		t.Fatalf("updateClient (prepare grace window) = %d (%s)", st, safeErrCode(raw))
	}
	var rotated api.ClientRegistration
	decodeJSON(t, raw, &rotated, "updateClient")
	rotReg := rotated.RegistrationAccessToken

	idsB := newIdentitiesStore(b)
	// Positive controls on replica B before retirement so post-retire 401 checks
	// cannot pass vacuously on empty or uncreated tokens.
	if rv, err := idsB.LookupRegToken(t.Context(), b.Store.SQL(), currReg); err != nil || !rv.Valid() || rv.IdentityID() != created.Identity.Id {
		t.Fatalf("pre-retire LookupRegToken(currReg) on B = (%+v, %v), want valid", rv, err)
	}
	if rv, err := idsB.LookupRegToken(t.Context(), b.Store.SQL(), graceReg); err != nil || !rv.Valid() || rv.IdentityID() != graceCreated.Identity.Id {
		t.Fatalf("pre-retire LookupRegToken(graceReg) on B = (%+v, %v), want valid", rv, err)
	}
	if rv, err := idsB.LookupRegToken(t.Context(), b.Store.SQL(), rotReg); err != nil || !rv.Valid() || rv.IdentityID() != graceCreated.Identity.Id {
		t.Fatalf("pre-retire LookupRegToken(rotReg) on B = (%+v, %v), want valid", rv, err)
	}
	if peek, err := idsB.PeekEnrollToken(t.Context(), b.Store.SQL(), boundTok.Token); err != nil || peek.ID != boundTok.EnrollmentToken.Id || peek.UsesLeft != 1 || peek.RevokedAt != nil {
		t.Fatalf("pre-retire PeekEnrollToken(boundTok) on B = (%+v, %v), want live 1-use token %d", peek, err, boundTok.EnrollmentToken.Id)
	}

	for label, id := range map[string]int64{"target": created.Identity.Id, "grace": graceCreated.Identity.Id} {
		st, _, raw = rawReq(t, a, http.MethodPost, retireURL(id), "", "", "Authorization", "Bearer "+adm.Token)
		if st != http.StatusOK {
			t.Fatalf("retire %s on A = %d (%s)", label, st, safeErrCode(raw))
		}
	}

	// Immediately on replica B: secret, current reg token, grace-window reg
	// token, server token, and bound enrollment token all fail.
	st, _, raw = rawReq(t, b, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials",
		"Authorization", basicHeader(targetName, currSecret))
	if st != http.StatusUnauthorized || safeErrCode(raw) != "invalid_client" {
		t.Fatalf("post-retire /oauth/token on B = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}
	st, _, raw = rawReq(t, b, http.MethodPut, "/oauth/register/"+targetName, "application/json",
		fmt.Sprintf(`{"client_id":%q,"token_endpoint_auth_method":"client_secret_basic"}`, targetName),
		"Authorization", "Bearer "+currReg)
	if st != http.StatusUnauthorized {
		t.Fatalf("post-retire updateClient (target current reg token) on B = %d (%s), want 401", st, safeErrCode(raw))
	}
	for label, regTok := range map[string]string{"grace": graceReg, "rotated_current": rotReg} {
		st, _, raw = rawReq(t, b, http.MethodPut, "/oauth/register/"+graceName, "application/json",
			fmt.Sprintf(`{"client_id":%q,"token_endpoint_auth_method":"client_secret_basic"}`, graceName),
			"Authorization", "Bearer "+regTok)
		if st != http.StatusUnauthorized {
			t.Fatalf("post-retire updateClient (%s reg token) on B = %d (%s), want 401", label, st, safeErrCode(raw))
		}
	}
	st, _, raw = rawReq(t, b, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tokResp.AccessToken)
	if st != http.StatusUnauthorized || safeErrCode(raw) != "unauthenticated" {
		t.Fatalf("post-retire /v1/whoami on B = %d (%s), want 401 unauthenticated", st, safeErrCode(raw))
	}
	st, _, raw = rawReq(t, b, http.MethodPost, "/oauth/register", "application/json",
		fmt.Sprintf(`{"client_name":%q}`, targetName),
		"Authorization", "Bearer "+boundTok.Token)
	if st != http.StatusUnauthorized {
		t.Fatalf("post-retire /oauth/register with bound token on B = %d (%s), want 401", st, safeErrCode(raw))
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
			setup: func(_ *testing.T, a *apitest.Instance, _ fixture.Agent) (string, string, func(*testing.T)) {
				newName := a.Env.Unique("awcr")
				return "/v1/identities", fmt.Sprintf(`{"name":%q,"kind":"agent"}`, newName), func(t *testing.T) {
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
			setup: func(_ *testing.T, a *apitest.Instance, _ fixture.Agent) (string, string, func(*testing.T)) {
				lbl := a.Env.Unique("awet")
				return "/v1/enrollment-tokens", fmt.Sprintf(`{"uses":1,"label":%q}`, lbl), func(t *testing.T) {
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
			name:      "resetCredential",
			hookPoint: "identity.reset.before_lock",
			method:    http.MethodPost,
			setup: func(t *testing.T, a *apitest.Instance, _ fixture.Agent) (string, string, func(*testing.T)) {
				victim := fixture.NewAgent(t, a.Env)
				return fmt.Sprintf("/v1/identities/%d/reset-credential", victim.ID), "", func(t *testing.T) {
					t.Helper()
					if st, _, _ := rawReq(t, a, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+victim.Token); st != http.StatusOK {
						t.Fatalf("denied resetCredential invalidated victim token (HTTP %d)", st)
					}
					if n := countInt(t, a, "SELECT count(*) FROM enroll_tokens WHERE identity_id = "+a.Store.Dialect().Placeholder(1), victim.ID); n != 0 {
						t.Fatalf("denied resetCredential issued %d reset tokens", n)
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
