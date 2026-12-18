//go:build apitest

package identity_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/oauth"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

func setAPIGraceOffsetMillis(t *testing.T, in *apitest.Instance, rawTok string, offsetMS int64) {
	t.Helper()
	d := in.Store.Dialect()
	p := d.Placeholder
	res, err := in.Store.SQL().ExecContext(t.Context(),
		"UPDATE reg_tokens SET grace_until = "+d.NowPlusMillis(p(1))+" WHERE token_hash = "+p(2), //nolint:gosec // dialect text and placeholders only; values are bound
		offsetMS, credential.Hash(rawTok))
	if err != nil {
		t.Fatalf("set grace_until offset %dms: %v", offsetMS, err)
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		t.Fatalf("set grace_until rows=%d err=%v, want 1", n, err)
	}
}

func apiIdentityID(t *testing.T, in *apitest.Instance, clientID string) int64 {
	t.Helper()
	p := in.Store.Dialect().Placeholder
	var id int64
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT id FROM identities WHERE name = "+p(1), clientID).Scan(&id); err != nil {
		t.Fatalf("lookup identity id for %s: %v", clientID, err)
	}
	return id
}

func apiCountsForAgent(t *testing.T, in *apitest.Instance, clientID string) (liveCreds, liveRegs, graceRows int) {
	t.Helper()
	p := in.Store.Dialect().Placeholder
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM credentials c JOIN identities i ON i.id = c.live_identity_id WHERE i.name = "+p(1),
		clientID).Scan(&liveCreds); err != nil {
		t.Fatalf("count live creds: %v", err)
	}
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM reg_tokens r JOIN identities i ON i.id = r.live_identity_id WHERE i.name = "+p(1),
		clientID).Scan(&liveRegs); err != nil {
		t.Fatalf("count live reg_tokens: %v", err)
	}
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM reg_tokens r JOIN identities i ON i.id = r.identity_id WHERE i.name = "+p(1)+" AND r.grace_until IS NOT NULL",
		clientID).Scan(&graceRows); err != nil {
		t.Fatalf("count grace_until rows: %v", err)
	}
	return liveCreds, liveRegs, graceRows
}

func updateClientOK(t *testing.T, in *apitest.Instance, clientID, bearer, body string) updClientRegResp {
	t.Helper()
	st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+clientID, "application/json",
		body, "Authorization", "Bearer "+bearer)
	if st != http.StatusOK {
		t.Fatalf("updateClient(%s) = %d (%s), want 200", clientID, st, safeErrCode(raw))
	}
	var out updClientRegResp
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal updateClient response: %v", err)
	}
	return out
}

func jwtUpdateBody(t *testing.T, clientID string, k credential.JWK) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{ //nolint:gosec // OAuth 2.0 auth method name, not a credential
		"client_id":                  clientID,
		"token_endpoint_auth_method": "private_key_jwt",
		"jwks":                       map[string]any{"keys": []map[string]any{jwkJSONMap(k)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func updateClientAuditLines(t *testing.T, in *apitest.Instance, target string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, rec := range auditLines(t, in, "update_client") {
		if rec["target"] == target {
			out = append(out, rec)
		}
	}
	return out
}

type pausedReqResult struct {
	status int
	hdr    http.Header
	raw    []byte
	err    error
}

// pauseClientReq launches one request in a goroutine, waits until it reaches
// hookPoint, and returns a release closure plus a channel carrying its result.
// The worker always sends its result (including any transport or read error) so
// the caller fails on its own goroutine rather than hanging on ch.
func pauseClientReq(t *testing.T, hookPoint string, in *apitest.Instance, method, path, contentType, body string, headers ...string) (release func(), done <-chan pausedReqResult) {
	t.Helper()
	reached, rel := hook.Pause(t, hookPoint)
	ctx := t.Context()
	ch := make(chan pausedReqResult, 1)
	go func() {
		st, hdr, raw, err := tryRawReq(ctx, in, method, path, contentType, body, headers...)
		ch <- pausedReqResult{status: st, hdr: hdr, raw: raw, err: err}
	}()
	select {
	case <-reached:
		return rel, ch
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("request failed before hook %s: %v", hookPoint, r.err)
		}
		t.Fatalf("request reached completion before hook %s: status %d", hookPoint, r.status)
		return nil, nil
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for hook %s", hookPoint)
		return nil, nil
	}
}

func awaitPausedReq(t *testing.T, done <-chan pausedReqResult) pausedReqResult {
	t.Helper()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("paused request failed: %v", r.err)
		}
		return r
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for paused request after release")
		return pausedReqResult{}
	}
}

func TestPauseClientReq_WorkerErrorDoesNotHang(t *testing.T) {
	const pt = "apitest.pause_client_req.worker_error"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hook.Reach(r.Context(), pt)
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, _, err := hj.Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(srv.Close)

	in := &apitest.Instance{URL: srv.URL, Client: srv.Client()}
	release, ch := pauseClientReq(t, pt, in, http.MethodGet, "/boom", "", "")
	release()

	select {
	case r := <-ch:
		if r.err == nil {
			t.Fatalf("expected worker transport error, got status %d", r.status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pauseClientReq hung after worker transport error")
	}
}

func TestRule_identity_72_RepeatAfterLostResponse(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})

	t.Run("client_secret_basic", func(t *testing.T) {
		reg := registerSecretAgent(t, in, "grace-lost-sec")
		body := fmt.Sprintf(`{"client_id":%q}`, reg.ClientID)

		// First update succeeds, pretend its response was lost.
		rot1 := updateClientOK(t, in, reg.ClientID, reg.RegistrationAccessToken, body)
		// Repeat with the same token succeeds and returns fresh distinct credentials.
		rot2 := updateClientOK(t, in, reg.ClientID, reg.RegistrationAccessToken, body)
		if rot2.ClientSecret == "" || rot2.ClientSecret == rot1.ClientSecret || rot2.RegistrationAccessToken == rot1.RegistrationAccessToken {
			t.Fatalf("repeat did not issue fresh credentials: hasSecret=%v secretDiff=%v regDiff=%v",
				rot2.ClientSecret != "", rot2.ClientSecret != rot1.ClientSecret, rot2.RegistrationAccessToken != rot1.RegistrationAccessToken)
		}

		// First answer's secret and reg token are refused.
		if st, _, raw := clientRawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials", "Authorization", basicHeader(reg.ClientID, rot1.ClientSecret)); st != http.StatusUnauthorized {
			t.Fatalf("lost-response secret = %d (%s), want 401", st, safeErrCode(raw))
		}
		if st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
			body, "Authorization", "Bearer "+rot1.RegistrationAccessToken); st != http.StatusUnauthorized {
			t.Fatalf("lost-response reg token = %d (%s), want 401", st, safeErrCode(raw))
		}

		// Second answer's secret and reg token both work.
		tok := issueBasicToken(t, in, reg.ClientID, rot2.ClientSecret)
		if st, _, _ := clientRawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tok); st != http.StatusOK {
			t.Fatalf("repeat secret token whoami = %d, want 200", st)
		}
		_ = updateClientOK(t, in, reg.ClientID, rot2.RegistrationAccessToken, body)
	})

	t.Run("private_key_jwt", func(t *testing.T) {
		k1, _ := genClientEdKey(t, "gl-k1")
		k2, priv2 := genClientEdKey(t, "gl-k2")
		k3, priv3 := genClientEdKey(t, "gl-k3")
		reg := registerJWTAgent(t, in, "grace-lost-jwt", k1)

		// First update installs k2; pretend response was lost.
		rot1 := updateClientOK(t, in, reg.ClientID, reg.RegistrationAccessToken, jwtUpdateBody(t, reg.ClientID, k2))
		// Repeat with same token installs k3 and issues a different reg token.
		rot2 := updateClientOK(t, in, reg.ClientID, reg.RegistrationAccessToken, jwtUpdateBody(t, reg.ClientID, k3))
		if rot2.RegistrationAccessToken == rot1.RegistrationAccessToken {
			t.Fatal("jwt repeat returned identical registration access token")
		}

		dbNow, err := in.Store.Now(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		// k2 and rot1's reg token are refused.
		a2 := signClientEdAssertion(t, priv2, "gl-k2", reg.ClientID, in.URL, "gl-jti-k2", dbNow)
		if st, _, raw := clientRawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			assertionForm(reg.ClientID, oauth.AssertionTypeJWTBearer, a2)); st != http.StatusUnauthorized {
			t.Fatalf("lost-response k2 assertion = %d (%s), want 401", st, safeErrCode(raw))
		}
		if st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
			jwtUpdateBody(t, reg.ClientID, k3), "Authorization", "Bearer "+rot1.RegistrationAccessToken); st != http.StatusUnauthorized {
			t.Fatalf("lost-response jwt reg token = %d (%s), want 401", st, safeErrCode(raw))
		}

		// k3 and rot2's reg token both work.
		a3 := signClientEdAssertion(t, priv3, "gl-k3", reg.ClientID, in.URL, "gl-jti-k3", dbNow)
		if st, _, raw := clientRawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			assertionForm(reg.ClientID, oauth.AssertionTypeJWTBearer, a3)); st != http.StatusOK {
			t.Fatalf("repeat k3 assertion = %d (%s), want 200", st, safeErrCode(raw))
		}
		_ = updateClientOK(t, in, reg.ClientID, rot2.RegistrationAccessToken, jwtUpdateBody(t, reg.ClientID, k3))
	})
}

func TestRule_identity_72_FirstTokenEndsWindow(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})

	// Secret client: obtaining a server token with the new secret ends the window.
	sec := registerSecretAgent(t, in, "grace-firsttok-sec")
	secBody := fmt.Sprintf(`{"client_id":%q}`, sec.ClientID)
	rotSec := updateClientOK(t, in, sec.ClientID, sec.RegistrationAccessToken, secBody)
	_ = issueBasicToken(t, in, sec.ClientID, rotSec.ClientSecret)

	if st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+sec.ClientID, "application/json",
		secBody, "Authorization", "Bearer "+sec.RegistrationAccessToken); st != http.StatusUnauthorized || safeErrCode(raw) != "invalid_client" {
		t.Fatalf("secret old reg token after first server token = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}

	// Key client: obtaining a server token with the new key does NOT end the window.
	k1, _ := genClientEdKey(t, "ft-k1")
	k2, priv2 := genClientEdKey(t, "ft-k2")
	k3, _ := genClientEdKey(t, "ft-k3")
	jwt := registerJWTAgent(t, in, "grace-firsttok-jwt", k1)
	_ = updateClientOK(t, in, jwt.ClientID, jwt.RegistrationAccessToken, jwtUpdateBody(t, jwt.ClientID, k2))
	dbNow, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	a2 := signClientEdAssertion(t, priv2, "ft-k2", jwt.ClientID, in.URL, "ft-jti-k2", dbNow)
	if st, _, raw := clientRawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		assertionForm(jwt.ClientID, oauth.AssertionTypeJWTBearer, a2)); st != http.StatusOK {
		t.Fatalf("jwt issueToken = %d (%s), want 200", st, safeErrCode(raw))
	}
	// Old registration access token still works for key client.
	_ = updateClientOK(t, in, jwt.ClientID, jwt.RegistrationAccessToken, jwtUpdateBody(t, jwt.ClientID, k3))
}

func TestRule_identity_72_Deadline(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	reg := registerSecretAgent(t, in, "grace-deadline")
	body := fmt.Sprintf(`{"client_id":%q}`, reg.ClientID)
	_ = updateClientOK(t, in, reg.ClientID, reg.RegistrationAccessToken, body)

	setAPIGraceOffsetMillis(t, in, reg.RegistrationAccessToken, -1000)

	if st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
		body, "Authorization", "Bearer "+reg.RegistrationAccessToken); st != http.StatusUnauthorized || safeErrCode(raw) != "invalid_client" {
		t.Fatalf("past-deadline reg token = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}
}

func TestRule_identity_72_WindowOff(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.RateAuthPerMinute = 200
		c.RegistrationTokenGrace = 0
	})

	// 1. Immediate refusal of the old registration access token right after update.
	reg := registerSecretAgent(t, a, "grace-off-seq")
	body := fmt.Sprintf(`{"client_id":%q}`, reg.ClientID)
	rot := updateClientOK(t, a, reg.ClientID, reg.RegistrationAccessToken, body)
	if st, _, raw := clientRawReq(t, a, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
		body, "Authorization", "Bearer "+reg.RegistrationAccessToken); st != http.StatusUnauthorized || safeErrCode(raw) != "invalid_client" {
		t.Fatalf("window-off old reg token = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}
	_ = issueBasicToken(t, b, reg.ClientID, rot.ClientSecret)

	// 2. Concurrent updates with one token: forced order -> exactly one 200 and one 401.
	conc := registerSecretAgent(t, a, "grace-off-conc")
	cbody := fmt.Sprintf(`{"client_id":%q}`, conc.ClientID)
	release, resA := pauseClientReq(t, "identity.update_client.before_lock",
		a, http.MethodPut, "/oauth/register/"+conc.ClientID, "application/json",
		cbody, "Authorization", "Bearer "+conc.RegistrationAccessToken)

	rotB := updateClientOK(t, b, conc.ClientID, conc.RegistrationAccessToken, cbody)
	release()
	if got := awaitPausedReq(t, resA); got.status != http.StatusUnauthorized {
		t.Fatalf("window-off replica A after release = %d, want 401", got.status)
	}
	_ = issueBasicToken(t, a, conc.ClientID, rotB.ClientSecret)
}

func TestRule_identity_72_SettingZeroHonorsAndEnds(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
		c.RegistrationTokenGrace = 0
	})
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())

	seedWithExternalWindow := func(prefix string) (orig, rot1 updClientRegResp) {
		t.Helper()
		orig = registerSecretAgent(t, in, prefix)
		body := fmt.Sprintf(`{"client_id":%q}`, orig.ClientID)
		rot1 = updateClientOK(t, in, orig.ClientID, orig.RegistrationAccessToken, body)
		// Simulate another replica with grace > 0 having written grace_until.
		setAPIGraceOffsetMillis(t, in, orig.RegistrationAccessToken, int64((10 * time.Minute).Milliseconds()))
		return orig, rot1
	}

	t.Run("repeat succeeds and leaves no window", func(t *testing.T) {
		orig, _ := seedWithExternalWindow("grace-z0-rep")
		body := fmt.Sprintf(`{"client_id":%q}`, orig.ClientID)
		_ = updateClientOK(t, in, orig.ClientID, orig.RegistrationAccessToken, body)
		_, _, graceRows := apiCountsForAgent(t, in, orig.ClientID)
		if graceRows != 0 {
			t.Fatalf("grace rows after setting=0 repeat = %d, want 0", graceRows)
		}
		if st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+orig.ClientID, "application/json",
			body, "Authorization", "Bearer "+orig.RegistrationAccessToken); st != http.StatusUnauthorized {
			t.Fatalf("second repeat after setting=0 repeat = %d (%s), want 401", st, safeErrCode(raw))
		}
	})

	t.Run("token request ends window", func(t *testing.T) {
		orig, rot1 := seedWithExternalWindow("grace-z0-tok")
		body := fmt.Sprintf(`{"client_id":%q}`, orig.ClientID)
		_ = issueBasicToken(t, in, orig.ClientID, rot1.ClientSecret)
		if st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+orig.ClientID, "application/json",
			body, "Authorization", "Bearer "+orig.RegistrationAccessToken); st != http.StatusUnauthorized {
			t.Fatalf("window token after token request = %d (%s), want 401", st, safeErrCode(raw))
		}
	})

	t.Run("resetCredential ends window", func(t *testing.T) {
		orig, _ := seedWithExternalWindow("grace-z0-rst")
		id := apiIdentityID(t, in, orig.ClientID)
		if st, _, raw := clientRawReq(t, in, http.MethodPost, fmt.Sprintf("/v1/identities/%d/reset-credential", id),
			"", "", "Authorization", "Bearer "+adm.Token); st != http.StatusOK {
			t.Fatalf("resetCredential = %d (%s), want 200", st, safeErrCode(raw))
		}
		body := fmt.Sprintf(`{"client_id":%q}`, orig.ClientID)
		if st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+orig.ClientID, "application/json",
			body, "Authorization", "Bearer "+orig.RegistrationAccessToken); st != http.StatusUnauthorized {
			t.Fatalf("window token after resetCredential = %d (%s), want 401", st, safeErrCode(raw))
		}
	})
}

func TestRule_identity_72_ResetEndsWindow(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	reg := registerSecretAgent(t, in, "grace-reset-ends")
	body := fmt.Sprintf(`{"client_id":%q}`, reg.ClientID)
	_ = updateClientOK(t, in, reg.ClientID, reg.RegistrationAccessToken, body)
	id := apiIdentityID(t, in, reg.ClientID)

	st, _, raw := clientRawReq(t, in, http.MethodPost, fmt.Sprintf("/v1/identities/%d/reset-credential", id),
		"", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusOK {
		t.Fatalf("resetCredential = %d (%s), want 200", st, safeErrCode(raw))
	}
	var rr struct {
		EnrollmentToken string `json:"enrollment_token"`
	}
	if err := json.Unmarshal(raw, &rr); err != nil {
		t.Fatalf("unmarshal resetCredential: %v", err)
	}

	// Token that was in its window is 401 after reset.
	if st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
		body, "Authorization", "Bearer "+reg.RegistrationAccessToken); st != http.StatusUnauthorized {
		t.Fatalf("window token after reset = %d (%s), want 401", st, safeErrCode(raw))
	}

	// Re-register with the reset token; old window token stays 401.
	st, _, raw = clientRawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		fmt.Sprintf(`{"client_name":%q,"token_endpoint_auth_method":"client_secret_basic"}`, reg.ClientID),
		"Authorization", "Bearer "+rr.EnrollmentToken)
	if st != http.StatusCreated {
		t.Fatalf("register with reset token = %d (%s), want 201", st, safeErrCode(raw))
	}
	if st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
		body, "Authorization", "Bearer "+reg.RegistrationAccessToken); st != http.StatusUnauthorized {
		t.Fatalf("window token after re-register = %d (%s), want 401", st, safeErrCode(raw))
	}
}

func TestGrace_TwoUpdatesOneToken(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.RateAuthPerMinute = 200
	})

	// 1. Both forced orders through identity.update_client.before_lock.
	for _, tc := range []struct {
		name           string
		paused, runner *apitest.Instance
	}{
		{"A paused, B commits first", a, b},
		{"B paused, A commits first", b, a},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := registerSecretAgent(t, a, "grace-two-forced")
			body := fmt.Sprintf(`{"client_id":%q}`, reg.ClientID)

			release, ch := pauseClientReq(t, "identity.update_client.before_lock",
				tc.paused, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
				body, "Authorization", "Bearer "+reg.RegistrationAccessToken)

			first := updateClientOK(t, tc.runner, reg.ClientID, reg.RegistrationAccessToken, body)
			release()
			got := awaitPausedReq(t, ch)
			if got.status != http.StatusOK {
				t.Fatalf("paused replica after release = %d, want 200", got.status)
			}
			var second updClientRegResp
			if err := json.Unmarshal(got.raw, &second); err != nil {
				t.Fatalf("unmarshal second response: %v", err)
			}

			// Later commit's secret works; earlier commit's secret is refused.
			_ = issueBasicToken(t, tc.runner, reg.ClientID, second.ClientSecret)
			if st, _, raw := clientRawReq(t, tc.paused, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
				"grant_type=client_credentials", "Authorization", basicHeader(reg.ClientID, first.ClientSecret)); st != http.StatusUnauthorized {
				t.Fatalf("earlier commit secret = %d (%s), want 401", st, safeErrCode(raw))
			}

			// Audit attribute check: runner saw "current", paused replica saw "grace" under lock
			// even though its lookup before the lock saw the current token.
			runnerLines := updateClientAuditLines(t, tc.runner, reg.ClientID)
			pausedLines := updateClientAuditLines(t, tc.paused, reg.ClientID)
			runnerOK := len(runnerLines) == 1 && runnerLines[0]["outcome"] == "ok"
			runnerSource := len(runnerLines) == 1 && runnerLines[0]["reg_token_source"] == "current"
			if !runnerOK || !runnerSource {
				t.Fatalf("first-commit audit: count=%d outcome_ok=%v source_current=%v, want count=1 outcome_ok=true source_current=true",
					len(runnerLines), runnerOK, runnerSource)
			}
			pausedOK := len(pausedLines) == 1 && pausedLines[0]["outcome"] == "ok"
			pausedSource := len(pausedLines) == 1 && pausedLines[0]["reg_token_source"] == "grace"
			if !pausedOK || !pausedSource {
				t.Fatalf("second-commit audit: count=%d outcome_ok=%v source_grace=%v, want count=1 outcome_ok=true source_grace=true",
					len(pausedLines), pausedOK, pausedSource)
			}
		})
	}

	// 2. 20 unsynchronized rounds across both replicas.
	for round := range 20 {
		reg := registerSecretAgent(t, a, fmt.Sprintf("grace-two-%02d", round))
		rbody := fmt.Sprintf(`{"client_id":%q}`, reg.ClientID)
		ctx := t.Context()
		var wg sync.WaitGroup
		statuses := make([]int, 2)
		resps := make([]updClientRegResp, 2)
		errs := make([]error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			st, _, raw, err := tryRawReq(ctx, a, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
				rbody, "Authorization", "Bearer "+reg.RegistrationAccessToken)
			statuses[0], errs[0] = st, err
			if err == nil && st == http.StatusOK {
				_ = json.Unmarshal(raw, &resps[0])
			}
		}()
		go func() {
			defer wg.Done()
			st, _, raw, err := tryRawReq(ctx, b, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
				rbody, "Authorization", "Bearer "+reg.RegistrationAccessToken)
			statuses[1], errs[1] = st, err
			if err == nil && st == http.StatusOK {
				_ = json.Unmarshal(raw, &resps[1])
			}
		}()
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d replica %d: %v", round, i, err)
			}
		}

		if statuses[0] != http.StatusOK || statuses[1] != http.StatusOK {
			t.Fatalf("round %d: statuses = %v, want [200 200]", round, statuses)
		}
		liveCreds, liveRegs, graceRows := apiCountsForAgent(t, a, reg.ClientID)
		if liveCreds != 1 || liveRegs != 1 || graceRows != 1 {
			t.Fatalf("round %d: counts = (creds=%d regs=%d grace=%d), want (1, 1, 1)", round, liveCreds, liveRegs, graceRows)
		}

		// Exactly one of the two returned secrets obtains a server token (the later commit);
		// the other is refused.
		st0, _, _ := clientRawReq(t, a, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials", "Authorization", basicHeader(reg.ClientID, resps[0].ClientSecret))
		st1, _, _ := clientRawReq(t, b, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials", "Authorization", basicHeader(reg.ClientID, resps[1].ClientSecret))
		if (st0 != http.StatusOK || st1 != http.StatusUnauthorized) && (st0 != http.StatusUnauthorized || st1 != http.StatusOK) {
			t.Fatalf("round %d: token statuses for the two secrets = (%d, %d), want one 200 and one 401", round, st0, st1)
		}
	}
}

func TestGrace_RepeatRacesTokenIssue(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.RateAuthPerMinute = 200
	})

	t.Run("token issue commits first", func(t *testing.T) {
		reg := registerSecretAgent(t, a, "grace-race-tokfirst")
		body := fmt.Sprintf(`{"client_id":%q}`, reg.ClientID)
		rot1 := updateClientOK(t, a, reg.ClientID, reg.RegistrationAccessToken, body)

		release, repCh := pauseClientReq(t, "identity.update_client.before_lock",
			a, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
			body, "Authorization", "Bearer "+reg.RegistrationAccessToken)

		_ = issueBasicToken(t, b, reg.ClientID, rot1.ClientSecret)
		release()

		if got := awaitPausedReq(t, repCh); got.status != http.StatusUnauthorized {
			t.Fatalf("repeat after token issue = %d, want 401", got.status)
		}
		// Credential is unchanged and still obtains tokens.
		_ = issueBasicToken(t, a, reg.ClientID, rot1.ClientSecret)
	})

	t.Run("repeat commits first", func(t *testing.T) {
		reg := registerSecretAgent(t, a, "grace-race-repfirst")
		body := fmt.Sprintf(`{"client_id":%q}`, reg.ClientID)
		rot1 := updateClientOK(t, a, reg.ClientID, reg.RegistrationAccessToken, body)

		release, tokCh := pauseClientReq(t, "identity.token.before_lock",
			a, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials", "Authorization", basicHeader(reg.ClientID, rot1.ClientSecret))

		rot2 := updateClientOK(t, b, reg.ClientID, reg.RegistrationAccessToken, body)
		release()

		if got := awaitPausedReq(t, tokCh); got.status != http.StatusUnauthorized {
			t.Fatalf("token issue after repeat = %d, want 401", got.status)
		}
		// Losing token request left the repeat's window open.
		_, _, graceRows := apiCountsForAgent(t, a, reg.ClientID)
		if graceRows != 1 {
			t.Fatalf("grace rows after losing token request = %d, want 1", graceRows)
		}
		// Window token still repeats, superseding rot2.
		_ = updateClientOK(t, a, reg.ClientID, reg.RegistrationAccessToken, body)
		if st, _, _ := clientRawReq(t, b, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials", "Authorization", basicHeader(reg.ClientID, rot2.ClientSecret)); st != http.StatusUnauthorized {
			t.Fatalf("superseded rot2 secret after third repeat = %d, want 401", st)
		}
	})
}

func TestGrace_ResetRacesRepeat(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.RateAuthPerMinute = 200
	})
	adm := fixture.NewAgent(t, a.Env, fixture.WithAdmin())

	t.Run("repeat commits before reset", func(t *testing.T) {
		reg := registerSecretAgent(t, a, "grace-rst-repfirst")
		body := fmt.Sprintf(`{"client_id":%q}`, reg.ClientID)
		_ = updateClientOK(t, a, reg.ClientID, reg.RegistrationAccessToken, body)
		id := apiIdentityID(t, a, reg.ClientID)

		release, rstCh := pauseClientReq(t, "identity.reset.before_lock",
			a, http.MethodPost, fmt.Sprintf("/v1/identities/%d/reset-credential", id),
			"", "", "Authorization", "Bearer "+adm.Token)

		rot2 := updateClientOK(t, b, reg.ClientID, reg.RegistrationAccessToken, body)
		release()
		if got := awaitPausedReq(t, rstCh); got.status != http.StatusOK {
			t.Fatalf("reset after repeat = %d, want 200", got.status)
		}

		liveCreds, liveRegs, graceRows := apiCountsForAgent(t, a, reg.ClientID)
		if liveCreds != 0 || liveRegs != 0 || graceRows != 0 {
			t.Fatalf("counts after repeat+reset = (creds=%d regs=%d grace=%d), want (0, 0, 0)", liveCreds, liveRegs, graceRows)
		}
		if st, _, _ := clientRawReq(t, b, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
			body, "Authorization", "Bearer "+rot2.RegistrationAccessToken); st != http.StatusUnauthorized {
			t.Fatalf("rot2 reg token after reset = %d, want 401", st)
		}
		if st, _, _ := clientRawReq(t, b, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
			body, "Authorization", "Bearer "+reg.RegistrationAccessToken); st != http.StatusUnauthorized {
			t.Fatalf("window token after reset = %d, want 401", st)
		}
	})

	t.Run("reset commits before repeat", func(t *testing.T) {
		reg := registerSecretAgent(t, a, "grace-rst-rstfirst")
		body := fmt.Sprintf(`{"client_id":%q}`, reg.ClientID)
		_ = updateClientOK(t, a, reg.ClientID, reg.RegistrationAccessToken, body)
		id := apiIdentityID(t, a, reg.ClientID)

		release, repCh := pauseClientReq(t, "identity.update_client.before_lock",
			a, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
			body, "Authorization", "Bearer "+reg.RegistrationAccessToken)

		if st, _, raw := clientRawReq(t, b, http.MethodPost, fmt.Sprintf("/v1/identities/%d/reset-credential", id),
			"", "", "Authorization", "Bearer "+adm.Token); st != http.StatusOK {
			release()
			t.Fatalf("reset = %d (%s), want 200", st, safeErrCode(raw))
		}
		release()
		if got := awaitPausedReq(t, repCh); got.status != http.StatusUnauthorized {
			t.Fatalf("repeat after reset = %d, want 401", got.status)
		}

		liveCreds, liveRegs, graceRows := apiCountsForAgent(t, a, reg.ClientID)
		if liveCreds != 0 || liveRegs != 0 || graceRows != 0 {
			t.Fatalf("counts after reset+repeat = (creds=%d regs=%d grace=%d), want (0, 0, 0)", liveCreds, liveRegs, graceRows)
		}
	})
}

func TestGrace_EndsOnEveryReplica(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})

	t.Run("ended by token request on A, refused on B", func(t *testing.T) {
		reg := registerSecretAgent(t, a, "grace-rep-endtok")
		body := fmt.Sprintf(`{"client_id":%q}`, reg.ClientID)
		rot1 := updateClientOK(t, a, reg.ClientID, reg.RegistrationAccessToken, body)
		_ = issueBasicToken(t, a, reg.ClientID, rot1.ClientSecret)

		if st, _, raw := clientRawReq(t, b, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
			body, "Authorization", "Bearer "+reg.RegistrationAccessToken); st != http.StatusUnauthorized || safeErrCode(raw) != "invalid_client" {
			t.Fatalf("replica B after token end on A = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
		}
	})

	t.Run("ended by current-token update on A, refused on B", func(t *testing.T) {
		reg := registerSecretAgent(t, a, "grace-rep-endupd")
		body := fmt.Sprintf(`{"client_id":%q}`, reg.ClientID)
		rot1 := updateClientOK(t, a, reg.ClientID, reg.RegistrationAccessToken, body)
		_ = updateClientOK(t, a, reg.ClientID, rot1.RegistrationAccessToken, body)

		if st, _, raw := clientRawReq(t, b, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
			body, "Authorization", "Bearer "+reg.RegistrationAccessToken); st != http.StatusUnauthorized || safeErrCode(raw) != "invalid_client" {
			t.Fatalf("replica B after current-token update on A = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
		}
	})
}
