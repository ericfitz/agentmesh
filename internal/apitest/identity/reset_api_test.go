//go:build apitest

package identity_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/locks"
)

type resetResp struct {
	EnrollmentToken string    `json:"enrollment_token"`
	ExpiresAt       time.Time `json:"expires_at"`
}

type resetTokenResp struct {
	AccessToken string `json:"access_token"`
}

func resetRawReq(t *testing.T, in *apitest.Instance, method, path, contentType, body string, headers ...string) (int, http.Header, []byte) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, in.URL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := in.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, b
}

func TestRule_identity_52_Reset(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	adm := fixture.NewAgent(t, a.Env, fixture.WithAdmin())

	// Create an agent with client_secret_basic so it has a secret and a registration access token.
	targetName := a.Env.Unique("reset-target-1")
	st, _, raw := resetRawReq(t, a, http.MethodPost, "/v1/identities", "application/json",
		fmt.Sprintf(`{"name":%q,"kind":"agent","token_endpoint_auth_method":"client_secret_basic"}`, targetName),
		"Authorization", "Bearer "+adm.Token)
	if st != http.StatusCreated {
		t.Fatalf("createIdentity = %d %s, want 201", st, raw)
	}
	var created struct {
		Identity struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"identity"`
		ClientSecret            string `json:"client_secret"`
		RegistrationAccessToken string `json:"registration_access_token"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	if created.Identity.ID <= 0 || created.ClientSecret == "" || created.RegistrationAccessToken == "" {
		t.Fatalf("unexpected createIdentity body: %s", raw)
	}

	// Obtain a server token for the agent before reset and confirm it works on replica B.
	st, _, raw = resetRawReq(t, a, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials", "Authorization", basicHeader(targetName, created.ClientSecret))
	if st != http.StatusOK {
		t.Fatalf("pre-reset issueToken = %d %s, want 200", st, raw)
	}
	var preTok resetTokenResp
	if err := json.Unmarshal(raw, &preTok); err != nil {
		t.Fatal(err)
	}
	st, _, _ = resetRawReq(t, b, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+preTok.AccessToken)
	if st != http.StatusOK {
		t.Fatalf("pre-reset whoami on replica B = %d, want 200", st)
	}

	dbBefore, err := a.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	// Reset credential on replica A.
	st, hdr, raw := resetRawReq(t, a, http.MethodPost, fmt.Sprintf("/v1/identities/%d/reset-credential", created.Identity.ID),
		"", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusOK {
		t.Fatalf("resetCredential = %d %s, want 200", st, raw)
	}
	if hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", hdr.Get("Cache-Control"))
	}
	var rr resetResp
	if err := json.Unmarshal(raw, &rr); err != nil {
		t.Fatalf("unmarshal resetCredential: %v (%s)", err, raw)
	}
	if !strings.HasPrefix(rr.EnrollmentToken, "amenr_") {
		t.Fatalf("enrollment_token = %q, want amenr_ prefix", rr.EnrollmentToken)
	}
	dbAfter, err := a.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	minExp := dbBefore.Add(identities.ResetTokenLifetime - 2*time.Second)
	maxExp := dbAfter.Add(identities.ResetTokenLifetime + 2*time.Second)
	if rr.ExpiresAt.Before(minExp) || rr.ExpiresAt.After(maxExp) {
		t.Fatalf("expires_at = %v, want within [%v, %v] (~5m ahead by DB clock)", rr.ExpiresAt, minExp, maxExp)
	}

	// On replica B: old secret, old server token, and old registration access token are all revoked.
	st, _, _ = resetRawReq(t, b, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials", "Authorization", basicHeader(targetName, created.ClientSecret))
	if st != http.StatusUnauthorized {
		t.Fatalf("old secret on replica B = %d, want 401", st)
	}
	st, _, _ = resetRawReq(t, b, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+preTok.AccessToken)
	if st != http.StatusUnauthorized {
		t.Fatalf("old server token on replica B = %d, want 401", st)
	}
	p := a.Store.Dialect().Placeholder
	var liveReg int
	if err := a.Store.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM reg_tokens WHERE live_identity_id = "+p(1), created.Identity.ID).Scan(&liveReg); err != nil {
		t.Fatal(err)
	}
	if liveReg != 0 {
		t.Fatalf("live reg_tokens after reset = %d, want 0", liveReg)
	}

	// Reset also ends an open registration access token grace window on every
	// replica (identity-52, identity-72).
	graceTarget := registerSecretAgent(t, a, "reset-grace-52")
	_ = updateClientOK(t, a, graceTarget.ClientID, graceTarget.RegistrationAccessToken, fmt.Sprintf(`{"client_id":%q}`, graceTarget.ClientID))
	graceID := apiIdentityID(t, a, graceTarget.ClientID)
	if st, _, raw := resetRawReq(t, a, http.MethodPost, fmt.Sprintf("/v1/identities/%d/reset-credential", graceID),
		"", "", "Authorization", "Bearer "+adm.Token); st != http.StatusOK {
		t.Fatalf("resetCredential(graceTarget) = %d (%s), want 200", st, safeErrCode(raw))
	}
	if st, _, raw := clientRawReq(t, b, http.MethodPut, "/oauth/register/"+graceTarget.ClientID, "application/json",
		fmt.Sprintf(`{"client_id":%q}`, graceTarget.ClientID), "Authorization", "Bearer "+graceTarget.RegistrationAccessToken); st != http.StatusUnauthorized {
		t.Fatalf("window reg token on replica B after reset = %d (%s), want 401", st, safeErrCode(raw))
	}
	if _, _, graceRows := apiCountsForAgent(t, a, graceTarget.ClientID); graceRows != 0 {
		t.Fatalf("grace_until rows after reset = %d, want 0", graceRows)
	}

	// Register with the reset token on replica B -> 201, keeps the identity's id, replaces credential.
	st, _, raw = resetRawReq(t, b, http.MethodPost, "/oauth/register", "application/json",
		fmt.Sprintf(`{"client_name":%q,"token_endpoint_auth_method":"client_secret_basic"}`, targetName),
		"Authorization", "Bearer "+rr.EnrollmentToken)
	if st != http.StatusCreated {
		t.Fatalf("register with reset token = %d %s, want 201", st, raw)
	}
	var reg struct {
		ClientID                string `json:"client_id"`
		ClientSecret            string `json:"client_secret"`
		RegistrationAccessToken string `json:"registration_access_token"`
	}
	if err := json.Unmarshal(raw, &reg); err != nil {
		t.Fatal(err)
	}
	if reg.ClientID != targetName || reg.ClientSecret == "" || reg.ClientSecret == created.ClientSecret {
		t.Fatalf("unexpected register response: %+v", reg)
	}

	// New secret works on replica A and whoami confirms the original identity id is kept.
	st, _, raw = resetRawReq(t, a, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials", "Authorization", basicHeader(targetName, reg.ClientSecret))
	if st != http.StatusOK {
		t.Fatalf("new secret issueToken on replica A = %d %s, want 200", st, raw)
	}
	var postTok resetTokenResp
	if err := json.Unmarshal(raw, &postTok); err != nil {
		t.Fatal(err)
	}
	st, _, raw = resetRawReq(t, a, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+postTok.AccessToken)
	if st != http.StatusOK {
		t.Fatalf("post-reset whoami = %d %s, want 200", st, raw)
	}
	var me struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &me); err != nil {
		t.Fatal(err)
	}
	if me.ID != created.Identity.ID || me.Name != targetName {
		t.Fatalf("whoami after reset = %+v, want id=%d name=%s", me, created.Identity.ID, targetName)
	}

	// A second registration with the spent reset token is 401 invalid_client.
	st, _, raw = resetRawReq(t, a, http.MethodPost, "/oauth/register", "application/json",
		fmt.Sprintf(`{"client_name":%q,"token_endpoint_auth_method":"client_secret_basic"}`, targetName),
		"Authorization", "Bearer "+rr.EnrollmentToken)
	if st != http.StatusUnauthorized || !strings.Contains(string(raw), `"invalid_client"`) {
		t.Fatalf("second register with reset token = %d %s, want 401 invalid_client", st, raw)
	}
}

func TestRule_identity_52_TwoResets(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	target := fixture.NewAgent(t, in.Env)

	resetPath := fmt.Sprintf("/v1/identities/%d/reset-credential", target.ID)
	st, _, raw1 := resetRawReq(t, in, http.MethodPost, resetPath, "", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusOK {
		t.Fatalf("first reset = %d %s, want 200", st, raw1)
	}
	var r1 resetResp
	if err := json.Unmarshal(raw1, &r1); err != nil {
		t.Fatal(err)
	}

	st, _, raw2 := resetRawReq(t, in, http.MethodPost, resetPath, "", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusOK {
		t.Fatalf("second reset = %d %s, want 200", st, raw2)
	}
	var r2 resetResp
	if err := json.Unmarshal(raw2, &r2); err != nil {
		t.Fatal(err)
	}
	if r1.EnrollmentToken == r2.EnrollmentToken {
		t.Fatal("two resets returned the same token")
	}

	regBody := fmt.Sprintf(`{"client_name":%q,"token_endpoint_auth_method":"client_secret_basic"}`, target.Name)
	st, _, raw := resetRawReq(t, in, http.MethodPost, "/oauth/register", "application/json", regBody,
		"Authorization", "Bearer "+r1.EnrollmentToken)
	if st != http.StatusUnauthorized || !strings.Contains(string(raw), `"invalid_client"`) {
		t.Fatalf("register with superseded first reset token = %d %s, want 401 invalid_client", st, raw)
	}

	st, _, raw = resetRawReq(t, in, http.MethodPost, "/oauth/register", "application/json", regBody,
		"Authorization", "Bearer "+r2.EnrollmentToken)
	if st != http.StatusCreated {
		t.Fatalf("register with second reset token = %d %s, want 201", st, raw)
	}
}

func TestRule_identity_52_RetiredConflict(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	nonAdm := fixture.NewAgent(t, in.Env)
	retTarget := fixture.NewAgent(t, in.Env)

	p := in.Store.Dialect().Placeholder
	if _, err := in.Store.SQL().ExecContext(t.Context(),
		"UPDATE identities SET retired_at = "+in.Store.Dialect().Now()+" WHERE id = "+p(1), retTarget.ID); err != nil { //nolint:gosec // dialect text and placeholder only; id is bound
		t.Fatal(err)
	}

	var serverID int64
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT id FROM identities WHERE name = "+p(1), "server").Scan(&serverID); err != nil {
		t.Fatal(err)
	}

	checkProblem := func(label, tok string, id int64, wantStatus int, wantCode string, wantRetryable bool) {
		t.Helper()
		st, _, raw := resetRawReq(t, in, http.MethodPost, fmt.Sprintf("/v1/identities/%d/reset-credential", id),
			"", "", "Authorization", "Bearer "+tok)
		if st != wantStatus {
			t.Fatalf("%s: status = %d %s, want %d", label, st, raw, wantStatus)
		}
		var prob struct {
			Code      string `json:"code"`
			Retryable bool   `json:"retryable"`
		}
		if err := json.Unmarshal(raw, &prob); err != nil {
			t.Fatalf("%s: unmarshal problem: %v (%s)", label, err, raw)
		}
		if prob.Code != wantCode || prob.Retryable != wantRetryable {
			t.Fatalf("%s: problem = %+v, want code=%q retryable=%v", label, prob, wantCode, wantRetryable)
		}
	}

	// Admin against retired, server, and nonexistent targets.
	checkProblem("admin->retired", adm.Token, retTarget.ID, http.StatusConflict, "conflict", false)
	checkProblem("admin->server", adm.Token, serverID, http.StatusConflict, "conflict", false)
	checkProblem("admin->missing", adm.Token, 999999999, http.StatusNotFound, "not_found", false)

	// Non-admin gets 403 forbidden in all three cases (no existence or state leak).
	checkProblem("non-admin->retired", nonAdm.Token, retTarget.ID, http.StatusForbidden, "forbidden", false)
	checkProblem("non-admin->server", nonAdm.Token, serverID, http.StatusForbidden, "forbidden", false)
	checkProblem("non-admin->missing", nonAdm.Token, 999999999, http.StatusForbidden, "forbidden", false)

	// Idempotency-Key is refused with 400 validation (api-50).
	liveTarget := fixture.NewAgent(t, in.Env)
	st, _, raw := resetRawReq(t, in, http.MethodPost, fmt.Sprintf("/v1/identities/%d/reset-credential", liveTarget.ID),
		"", "", "Authorization", "Bearer "+adm.Token, "Idempotency-Key", "reset-idem-key-1")
	if st != http.StatusBadRequest || !strings.Contains(string(raw), `"validation"`) {
		t.Fatalf("Idempotency-Key on resetCredential = %d %s, want 400 validation", st, raw)
	}
}

func TestRule_log_05_ResetCredential(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	target := fixture.NewAgent(t, in.Env)

	st, _, raw := resetRawReq(t, in, http.MethodPost, fmt.Sprintf("/v1/identities/%d/reset-credential", target.ID),
		"", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusOK {
		t.Fatalf("resetCredential = %d %s, want 200", st, raw)
	}
	var rr resetResp
	if err := json.Unmarshal(raw, &rr); err != nil {
		t.Fatal(err)
	}

	logs := in.LogText()
	if strings.Contains(logs, rr.EnrollmentToken) {
		t.Fatal("resetCredential audit log leaked enrollment_token secret")
	}
	lines := auditLines(t, in, "reset_credential")
	if len(lines) != 1 {
		t.Fatalf("reset_credential audit lines = %d, want 1:\n%s", len(lines), logs)
	}
	if got := lines[0]; got["outcome"] != "ok" || got["actor"] != adm.Name || got["target"] != strconv.FormatInt(target.ID, 10) || got["target_name"] != target.Name {
		t.Fatalf("reset_credential audit line = %v, want outcome ok, actor %q, target %q and target_name %q", got, adm.Name, strconv.FormatInt(target.ID, 10), target.Name)
	}

	// The reset token row exists, bound to the target.
	var n int
	p := in.Store.Dialect().Placeholder
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM enroll_tokens WHERE identity_id = "+p(1)+" AND replaces = "+p(2),
		target.ID, in.Store.Dialect().Bool(true)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("reset enroll_tokens rows for the target = %d, want 1", n)
	}
}

// TestRule_identity_52_BootstrapBoundKeepsKind_API verifies Decision 33 over
// HTTP: resetting a bootstrap-bound agent refuses a credential method switch
// with 400 invalid_client_metadata, leaves the reset token unspent, and
// succeeds when redeemed with the original method.
func TestRule_identity_52_BootstrapBoundKeepsKind_API(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	name := in.Env.Unique("bound-reset")

	// Create a client_secret_basic agent and bind it in bootstrap_bindings.
	createBody, err := json.Marshal(map[string]any{
		"name":                       name,
		"kind":                       "agent",
		"token_endpoint_auth_method": "client_secret_basic",
	})
	if err != nil {
		t.Fatal(err)
	}
	st, _, raw := resetRawReq(t, in, http.MethodPost, "/v1/identities", "application/json",
		string(createBody), "Authorization", "Bearer "+adm.Token)
	if st != http.StatusCreated {
		t.Fatalf("createIdentity = %d %s, want 201", st, raw)
	}
	var created struct {
		Identity struct {
			ID int64 `json:"id"`
		} `json:"identity"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}

	d := in.Store.Dialect()
	p := d.Placeholder
	if _, err := in.Store.SQL().ExecContext(t.Context(),
		"INSERT INTO bootstrap_bindings (entry_kind, entry_name, object_id, created_at) VALUES ('identity', "+p(1)+", "+p(2)+", "+d.Now()+")", //nolint:gosec // dialect text and placeholders only; values are bound
		name, created.Identity.ID); err != nil {
		t.Fatal(err)
	}

	// Admin resets the bootstrap-bound agent's credential.
	st, _, raw = resetRawReq(t, in, http.MethodPost, fmt.Sprintf("/v1/identities/%d/reset-credential", created.Identity.ID),
		"", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusOK {
		t.Fatalf("resetCredential = %d %s, want 200", st, raw)
	}
	var rr resetResp
	if err := json.Unmarshal(raw, &rr); err != nil {
		t.Fatal(err)
	}

	// Attempting to switch to private_key_jwt is refused with 400 invalid_client_metadata.
	switchBody, err := json.Marshal(map[string]any{ //nolint:gosec // OAuth token_endpoint_auth_method name, not a secret
		"client_name":                name,
		"token_endpoint_auth_method": "private_key_jwt",
		"jwks":                       map[string]any{"keys": []any{makeTestEd25519JWK(t, "k1")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	st, _, raw = resetRawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		string(switchBody), "Authorization", "Bearer "+rr.EnrollmentToken)
	if st != http.StatusBadRequest || !strings.Contains(string(raw), `"invalid_client_metadata"`) {
		t.Fatalf("bootstrap-bound method switch = %d %s, want 400 invalid_client_metadata", st, raw)
	}

	// The reset token was NOT spent, so redeeming with the original method succeeds.
	sameBody, err := json.Marshal(map[string]any{
		"client_name":                name,
		"token_endpoint_auth_method": "client_secret_basic",
	})
	if err != nil {
		t.Fatal(err)
	}
	st, _, raw = resetRawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		string(sameBody), "Authorization", "Bearer "+rr.EnrollmentToken)
	if st != http.StatusCreated {
		t.Fatalf("bootstrap-bound same-method redeem = %d %s, want 201", st, raw)
	}
}

// TestRule_identity_52_AdminDemotedOrRetiredAtLock verifies that the
// in-transaction administrator re-check under LockCaller refuses a reset when
// the acting administrator is demoted or retired on another replica before the
// lock is acquired, leaving the target's credentials and tokens untouched.
func TestRule_identity_52_AdminDemotedOrRetiredAtLock(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	_ = fixture.NewAgent(t, a.Env, fixture.WithAdmin()) // keeps last-admin guard satisfied

	seedTarget := func(t *testing.T, adm fixture.Agent, prefix string) (id int64, name, secret, tok string) {
		t.Helper()
		name = a.Env.Unique(prefix)
		st, _, raw := resetRawReq(t, a, http.MethodPost, "/v1/identities", "application/json",
			fmt.Sprintf(`{"name":%q,"kind":"agent","token_endpoint_auth_method":"client_secret_basic"}`, name),
			"Authorization", "Bearer "+adm.Token)
		if st != http.StatusCreated {
			t.Fatalf("create target = %d %s, want 201", st, raw)
		}
		var created struct {
			Identity struct {
				ID int64 `json:"id"`
			} `json:"identity"`
			ClientSecret string `json:"client_secret"`
		}
		if err := json.Unmarshal(raw, &created); err != nil {
			t.Fatal(err)
		}
		st, _, raw = resetRawReq(t, a, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials", "Authorization", basicHeader(name, created.ClientSecret))
		if st != http.StatusOK {
			t.Fatalf("issue target token = %d %s, want 200", st, raw)
		}
		var tr resetTokenResp
		if err := json.Unmarshal(raw, &tr); err != nil {
			t.Fatal(err)
		}
		return created.Identity.ID, name, created.ClientSecret, tr.AccessToken
	}

	assertUntouched := func(t *testing.T, id int64, name, secret, tok string) {
		t.Helper()
		st, _, raw := resetRawReq(t, b, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials", "Authorization", basicHeader(name, secret))
		if st != http.StatusOK {
			t.Fatalf("target secret after refused reset = %d %s, want 200", st, raw)
		}
		st, _, raw = resetRawReq(t, b, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tok)
		if st != http.StatusOK {
			t.Fatalf("target server token after refused reset = %d %s, want 200", st, raw)
		}
		p := b.Store.Dialect().Placeholder
		var resetTokens int
		if err := b.Store.SQL().QueryRowContext(t.Context(),
			"SELECT count(*) FROM enroll_tokens WHERE identity_id = "+p(1)+" AND replaces = "+p(2), //nolint:gosec // dialect placeholder only; values are bound
			id, b.Store.Dialect().Bool(true)).Scan(&resetTokens); err != nil {
			t.Fatal(err)
		}
		if resetTokens != 0 {
			t.Fatalf("reset enroll_tokens issued after refusal = %d, want 0", resetTokens)
		}
	}

	t.Run("just_demoted_admin", func(t *testing.T) {
		actor := fixture.NewAgent(t, a.Env, fixture.WithAdmin())
		tid, tname, tsec, ttok := seedTarget(t, actor, "demoted-target")

		reached, release := hook.Pause(t, "identity.reset.before_lock")
		type result struct {
			status int
			body   []byte
		}
		resCh := make(chan result, 1)
		go func() {
			st, _, raw := resetRawReq(t, a, http.MethodPost, fmt.Sprintf("/v1/identities/%d/reset-credential", tid),
				"", "", "Authorization", "Bearer "+actor.Token)
			resCh <- result{status: st, body: raw}
		}()

		select {
		case <-reached:
		case r := <-resCh:
			t.Fatalf("reset finished before hook: %d %s", r.status, r.body)
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for identity.reset.before_lock")
		}

		ids := newIdentitiesStore(b)
		if err := b.Store.InTx(t.Context(), func(tx *sql.Tx) error {
			if err := locks.Acquire(t.Context(), tx, b.Store.Dialect(), "admins", store.LockWait); err != nil {
				return err
			}
			return ids.RemoveAdmin(t.Context(), tx, actor.ID, false)
		}); err != nil {
			release()
			t.Fatalf("demote actor on replica B: %v", err)
		}
		release()

		res := <-resCh
		if res.status != http.StatusForbidden || !strings.Contains(string(res.body), `"forbidden"`) {
			t.Fatalf("demoted admin reset = %d %s, want 403 forbidden", res.status, res.body)
		}
		assertUntouched(t, tid, tname, tsec, ttok)
	})

	t.Run("just_retired_admin", func(t *testing.T) {
		actor := fixture.NewAgent(t, a.Env, fixture.WithAdmin())
		tid, tname, tsec, ttok := seedTarget(t, actor, "retired-target")

		reached, release := hook.Pause(t, "identity.reset.before_lock")
		type result struct {
			status int
			body   []byte
		}
		resCh := make(chan result, 1)
		go func() {
			st, _, raw := resetRawReq(t, a, http.MethodPost, fmt.Sprintf("/v1/identities/%d/reset-credential", tid),
				"", "", "Authorization", "Bearer "+actor.Token)
			resCh <- result{status: st, body: raw}
		}()

		select {
		case <-reached:
		case r := <-resCh:
			t.Fatalf("reset finished before hook: %d %s", r.status, r.body)
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for identity.reset.before_lock")
		}

		d := b.Store.Dialect()
		p := d.Placeholder
		if _, err := b.Store.SQL().ExecContext(t.Context(),
			"UPDATE identities SET retired_at = "+d.Now()+", admin = "+p(1)+" WHERE id = "+p(2), //nolint:gosec // dialect text and placeholders only; values are bound
			d.Bool(false), actor.ID); err != nil {
			release()
			t.Fatalf("retire actor on replica B: %v", err)
		}
		release()

		res := <-resCh
		if res.status != http.StatusUnauthorized || !strings.Contains(string(res.body), `"unauthenticated"`) {
			t.Fatalf("retired admin reset = %d %s, want 401 unauthenticated", res.status, res.body)
		}
		assertUntouched(t, tid, tname, tsec, ttok)
	})
}
