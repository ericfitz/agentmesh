//go:build apitest

package identity_test

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports/portstest"
)

func retireURL(id int64) string {
	return fmt.Sprintf("/v1/identities/%d/retire", id)
}

func countInt(t *testing.T, in *apitest.Instance, query string, args ...any) int {
	t.Helper()
	var n int
	if err := in.Store.SQL().QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func retireCounts(t *testing.T, in *apitest.Instance, id int64) (openSessions, subs, cursors, liveInboxes int) {
	t.Helper()
	p := in.Store.Dialect().Placeholder
	openSessions = countInt(t, in, "SELECT count(*) FROM sessions WHERE identity_id = "+p(1)+" AND closed_at IS NULL", id)
	subs = countInt(t, in, "SELECT count(*) FROM subscriptions WHERE identity_id = "+p(1), id)
	cursors = countInt(t, in, "SELECT count(*) FROM cursors c JOIN sessions s ON s.id = c.session_id WHERE s.identity_id = "+p(1), id)
	liveInboxes = countInt(t, in, "SELECT count(*) FROM channels WHERE owner_id = "+p(1)+" AND kind = 'inbox' AND live_name IS NOT NULL", id)
	return openSessions, subs, cursors, liveInboxes
}

func problemRetryable(t *testing.T, raw []byte, what string) bool {
	t.Helper()
	var prob struct {
		Retryable bool `json:"retryable"`
	}
	decodeJSON(t, raw, &prob, what)
	return prob.Retryable
}

func TestRule_identity_51_Retire(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	target := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	chID := fixture.NewChannel(t, in.Env, target)
	sessName := fixture.OpenSession(t, in.Env, target)

	// Subscribe the target to the channel so retirement clears subscriptions too.
	st, _, raw := rawReq(t, in, http.MethodPut, fmt.Sprintf("/v1/channels/%d/subscription", chID),
		"", "", "Authorization", "Bearer "+target.Token, "Agentmesh-Session", sessName)
	if st != http.StatusOK && st != http.StatusNoContent && st != http.StatusCreated {
		t.Fatalf("subscribe = %d (%s)", st, safeErrCode(raw))
	}

	msgsBefore := countInt(t, in, "SELECT count(*) FROM messages")
	_, watchBefore, err := counters.Read(t.Context(), in.Store.SQL(), in.Store.Dialect())
	if err != nil {
		t.Fatal(err)
	}
	dbBefore, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	st, _, raw = rawReq(t, in, http.MethodPost, retireURL(target.ID), "", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusOK {
		t.Fatalf("retireIdentity = %d (%s), want 200", st, safeErrCode(raw))
	}
	var got api.Identity
	decodeJSON(t, raw, &got, "retireIdentity")
	dbAfter, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got.Id != target.ID || got.Name != target.Name || got.Kind != api.IdentityKindAgent || got.Admin || got.RetiredAt == nil {
		t.Fatalf("unexpected retire response: %+v", got)
	}
	gotAt := time.Time(*got.RetiredAt)
	if gotAt.Before(dbBefore.Add(-2*time.Second)) || gotAt.After(dbAfter.Add(2*time.Second)) {
		t.Fatalf("retired_at = %v outside [%v, %v]", gotAt, dbBefore, dbAfter)
	}
	// identity-69: retirement writes no notice into any channel.
	if msgsAfter := countInt(t, in, "SELECT count(*) FROM messages"); msgsAfter != msgsBefore {
		t.Fatalf("messages count changed on retire: %d -> %d, want no notice (identity-69)", msgsBefore, msgsAfter)
	}

	// Sessions closed, subscriptions removed, inbox hidden, watch counter bumped once,
	// admin_refs and ACL entries retained as history (identity-51, identity-55).
	p := in.Store.Dialect().Placeholder
	openSessions, subs, _, liveInboxes := retireCounts(t, in, target.ID)
	adminRefs := countInt(t, in, "SELECT count(*) FROM admin_refs WHERE identity_id = "+p(1), target.ID)
	aclEntries := countInt(t, in, "SELECT count(*) FROM acl_identities WHERE identity_id = "+p(1), target.ID)
	if openSessions != 0 || subs != 0 || liveInboxes != 0 {
		t.Fatalf("after retire: openSessions=%d subs=%d liveInboxes=%d, want all 0", openSessions, subs, liveInboxes)
	}
	if adminRefs == 0 || aclEntries == 0 {
		t.Fatalf("history dropped on retire: adminRefs=%d aclEntries=%d, want both > 0", adminRefs, aclEntries)
	}
	_, watchAfter, err := counters.Read(t.Context(), in.Store.SQL(), in.Store.Dialect())
	if err != nil {
		t.Fatal(err)
	}
	if watchAfter != watchBefore+1 {
		t.Fatalf("watch counter = %d, want %d (+1)", watchAfter, watchBefore+1)
	}

	// Retired former admin's bearer token fails with 401 on an admin operation.
	st, _, _ = rawReq(t, in, http.MethodPost, "/v1/enrollment-tokens", "application/json", `{"uses":1}`,
		"Authorization", "Bearer "+target.Token)
	if st != http.StatusUnauthorized {
		t.Fatalf("retired former admin bearer on admin op = %d, want 401", st)
	}

	// Target's closed session returns 404 to a fresh admin with no session or inbox name leaked.
	st, _, raw = rawReq(t, in, http.MethodDelete, "/v1/sessions/"+sessName, "", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusNotFound || safeErrCode(raw) != "not_found" {
		t.Fatalf("fresh admin close retired session = %d (%s), want 404 not_found", st, safeErrCode(raw))
	}
	var nfProb struct {
		Code   string `json:"code"`
		Detail string `json:"detail"`
	}
	decodeJSON(t, raw, &nfProb, "retired session 404")
	if nfProb.Detail != "The object was not found." || strings.Contains(string(raw), target.Name) {
		t.Fatalf("404 on retired target session leaked details: detail=%q", nfProb.Detail)
	}

	// Walk every page and match exact ID: default list hides retired identity;
	// include_retired=true includes it (#9240).
	hasID := func(items []identitySummaryBody, id int64) bool {
		for _, it := range items {
			if it.ID == id {
				return true
			}
		}
		return false
	}
	if hasID(listAllIdentities(t, in, adm, "limit=200"), target.ID) {
		t.Fatalf("default list still contains retired identity id=%d", target.ID)
	}
	if !hasID(listAllIdentities(t, in, adm, "limit=200&include_retired=true"), target.ID) {
		t.Fatalf("include_retired=true list missing retired identity id=%d", target.ID)
	}
}

func TestRule_identity_55_RetiredMatchesNothing(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	target := fixture.NewAgent(t, in.Env)

	st, _, raw := rawReq(t, in, http.MethodPost, retireURL(target.ID), "", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusOK {
		t.Fatalf("retire = %d (%s), want 200", st, safeErrCode(raw))
	}

	// Retired identity name remains permanently reserved (identity-55).
	st, _, raw = rawReq(t, in, http.MethodPost, "/v1/identities", "application/json",
		fmt.Sprintf(`{"name":%q,"kind":"agent"}`, target.Name), "Authorization", "Bearer "+adm.Token)
	if st != http.StatusConflict || safeErrCode(raw) != "conflict" {
		t.Fatalf("reuse retired name = %d (%s), want 409 conflict", st, safeErrCode(raw))
	}
}

func TestRule_identity_57_Revocations(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
		c.RegistrationTokenGrace = 10 * time.Minute
	})
	adm := fixture.NewAgent(t, a.Env, fixture.WithAdmin())
	idsB := newIdentitiesStore(b)

	// 1. Agent with secret, current reg token, live server token, and bound enroll token.
	reg := registerSecretAgent(t, a, "retire-rev-57")
	rot := updateClientOK(t, a, reg.ClientID, reg.RegistrationAccessToken, fmt.Sprintf(`{"client_id":%q}`, reg.ClientID))
	targetID := apiIdentityID(t, a, reg.ClientID)

	// Positive before-retire controls for secret, server token, and current reg token.
	st, _, raw := rawReq(t, a, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials", "Authorization", basicHeader(reg.ClientID, rot.ClientSecret))
	if st != http.StatusOK {
		t.Fatalf("pre-retire issueToken = %d (%s), want 200", st, safeErrCode(raw))
	}
	var tok resetTokenResp
	decodeJSON(t, raw, &tok, "issueToken")
	if st, _, _ := rawReq(t, b, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tok.AccessToken); st != http.StatusOK {
		t.Fatalf("pre-retire whoami on replica B = %d, want 200", st)
	}
	if rv, err := idsB.LookupRegToken(t.Context(), b.Store.SQL(), rot.RegistrationAccessToken); err != nil || !rv.Valid() || rv.IdentityID() != targetID {
		t.Fatalf("pre-retire current reg token lookup: view=%+v err=%v", rv, err)
	}

	// 2. Separate rotated agent with NO /oauth/token issued under its rotated secret,
	// so its superseded registration token's grace window is genuinely LIVE before
	// retirement (Decision 42 ends grace on first server token; #9237/#9239/#9240).
	regGrace := registerSecretAgent(t, a, "retire-grace-57")
	rotGrace := updateClientOK(t, a, regGrace.ClientID, regGrace.RegistrationAccessToken, fmt.Sprintf(`{"client_id":%q}`, regGrace.ClientID))
	graceTargetID := apiIdentityID(t, a, regGrace.ClientID)
	if rv, err := idsB.LookupRegToken(t.Context(), b.Store.SQL(), regGrace.RegistrationAccessToken); err != nil || !rv.Valid() || rv.IdentityID() != graceTargetID {
		t.Fatalf("pre-retire grace reg token must be active before retirement: view=%+v err=%v", rv, err)
	}
	if rv, err := idsB.LookupRegToken(t.Context(), b.Store.SQL(), rotGrace.RegistrationAccessToken); err != nil || !rv.Valid() || rv.IdentityID() != graceTargetID {
		t.Fatalf("pre-retire rotated current reg token must be active: view=%+v err=%v", rv, err)
	}
	st, _, raw = rawReq(t, a, http.MethodPost, retireURL(graceTargetID), "", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusOK {
		t.Fatalf("retire grace agent = %d (%s), want 200", st, safeErrCode(raw))
	}
	// After retirement, BOTH the superseded grace token and rotated current token answer 401 on replica B.
	st, _, raw = rawReq(t, b, http.MethodPut, "/oauth/register/"+regGrace.ClientID, "application/json",
		fmt.Sprintf(`{"client_id":%q}`, regGrace.ClientID), "Authorization", "Bearer "+regGrace.RegistrationAccessToken)
	if st != http.StatusUnauthorized || safeErrCode(raw) != "invalid_client" {
		t.Fatalf("retired grace reg token on replica B = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}
	st, _, raw = rawReq(t, b, http.MethodPut, "/oauth/register/"+regGrace.ClientID, "application/json",
		fmt.Sprintf(`{"client_id":%q}`, regGrace.ClientID), "Authorization", "Bearer "+rotGrace.RegistrationAccessToken)
	if st != http.StatusUnauthorized || safeErrCode(raw) != "invalid_client" {
		t.Fatalf("retired grace agent current reg token on replica B = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}

	createEnroll := func(srv *apitest.Instance, body string) string {
		t.Helper()
		st, _, raw := rawReq(t, srv, http.MethodPost, "/v1/enrollment-tokens", "application/json", body, "Authorization", "Bearer "+adm.Token)
		if st != http.StatusCreated {
			t.Fatalf("createEnrollmentToken = %d (%s), want 201", st, safeErrCode(raw))
		}
		var resp api.CreatedEnrollmentToken
		decodeJSON(t, raw, &resp, "createEnrollmentToken")
		return resp.Token
	}
	unboundTok := createEnroll(a, `{"uses":1}`)
	nameBoundTok := createEnroll(a, fmt.Sprintf(`{"uses":1,"identity_name":%q}`, reg.ClientID))

	if peek, err := idsB.PeekEnrollToken(t.Context(), b.Store.SQL(), nameBoundTok); err != nil || peek.UsesLeft != 1 || peek.RevokedAt != nil {
		t.Fatal("expected a live name-bound token on B")
	}

	// Retire target on replica A while concurrently requesting a new name-bound
	// token on replica B: LockForIssue serializes on lock_rows("admins"), so
	// no token can slip into a gap between LockForRetire and commit.
	release, resCh := pauseClientReq(t, "identities.retire.after_lock_for_retire",
		a, http.MethodPost, retireURL(targetID), "", "", "Authorization", "Bearer "+adm.Token)

	type enrollResp struct {
		status int
		raw    []byte
		err    error
	}
	postTokCh := make(chan enrollResp, 1)
	go func() {
		reqCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		st, _, raw, err := tryRawReq(reqCtx, b, http.MethodPost, "/v1/enrollment-tokens", "application/json",
			fmt.Sprintf(`{"uses":1,"identity_name":%q}`, reg.ClientID), "Authorization", "Bearer "+adm.Token)
		postTokCh <- enrollResp{st, raw, err}
	}()
	select {
	case <-postTokCh:
		release()
		t.Fatal("createEnrollmentToken completed while LockForRetire held admins")
	case <-time.After(250 * time.Millisecond):
	}
	release()

	res := awaitPausedReq(t, resCh)
	if res.status != http.StatusOK {
		t.Fatalf("retire = %d (%s), want 200", res.status, safeErrCode(res.raw))
	}
	postTok := <-postTokCh
	if postTok.err != nil {
		t.Fatalf("post-retire createEnrollmentToken transport error: %v", postTok.err)
	}
	if postTok.status != http.StatusCreated {
		t.Fatalf("post-retire createEnrollmentToken = %d (%s), want 201", postTok.status, safeErrCode(postTok.raw))
	}
	var postTokBody api.CreatedEnrollmentToken
	decodeJSON(t, postTok.raw, &postTokBody, "post-retire createEnrollmentToken")
	postRetireNameTok := postTokBody.Token

	// Verify on replica B that every credential and token of the retired identity fails.
	st, _, raw = rawReq(t, b, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials", "Authorization", basicHeader(reg.ClientID, rot.ClientSecret))
	if st != http.StatusUnauthorized || safeErrCode(raw) != "invalid_client" {
		t.Fatalf("retired secret on replica B = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}
	st, _, raw = rawReq(t, b, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tok.AccessToken)
	if st != http.StatusUnauthorized || safeErrCode(raw) != "unauthenticated" {
		t.Fatalf("retired server token on replica B = %d (%s), want 401 unauthenticated", st, safeErrCode(raw))
	}
	st, _, raw = rawReq(t, b, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
		fmt.Sprintf(`{"client_id":%q}`, reg.ClientID), "Authorization", "Bearer "+rot.RegistrationAccessToken)
	if st != http.StatusUnauthorized || safeErrCode(raw) != "invalid_client" {
		t.Fatalf("retired current reg token on replica B = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}
	// Pre-retirement name-bound token was revoked -> 401.
	st, _, raw = rawReq(t, b, http.MethodPost, "/oauth/register", "application/json",
		fmt.Sprintf(`{"client_name":%q,"token_endpoint_auth_method":"client_secret_basic"}`, reg.ClientID),
		"Authorization", "Bearer "+nameBoundTok)
	if st != http.StatusUnauthorized || safeErrCode(raw) != "invalid_client" {
		t.Fatalf("pre-retire name-bound enroll token on replica B = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}
	// Post-retirement name-bound token issued after commit fails closed with exact
	// 409 invalid_client_metadata (#9156, Security #9233 condition 2).
	st, _, raw = rawReq(t, b, http.MethodPost, "/oauth/register", "application/json",
		fmt.Sprintf(`{"client_name":%q,"token_endpoint_auth_method":"client_secret_basic"}`, reg.ClientID),
		"Authorization", "Bearer "+postRetireNameTok)
	var oauthErrBody struct {
		Error string `json:"error"`
	}
	decodeJSON(t, raw, &oauthErrBody, "post-retire register oauth error")
	if st != http.StatusConflict || oauthErrBody.Error != "invalid_client_metadata" {
		t.Fatalf("post-retire name-bound enroll token on replica B = %d (%q), want 409 invalid_client_metadata", st, oauthErrBody.Error)
	}

	// The unbound enrollment token was NOT revoked and still registers a new agent (Decision 61).
	freshName := a.Env.Unique("unbound-ok")
	st, _, raw = rawReq(t, b, http.MethodPost, "/oauth/register", "application/json",
		fmt.Sprintf(`{"client_name":%q,"token_endpoint_auth_method":"client_secret_basic"}`, freshName),
		"Authorization", "Bearer "+unboundTok)
	if st != http.StatusCreated {
		t.Fatalf("unbound enroll token after retire = %d (%s), want 201", st, safeErrCode(raw))
	}
}

// TestRetire_LateAppearingTargetRefused_API is the API regression test for
// #9234/#9235/#9242: a target committed while Retire is paused after
// LockForRetire returned found=false is refused with a 404 byte-identical to a
// plain missing-target 404, leaving the identity, its credentials, and its
// preexisting bound enrollment token untouched.
func TestRetire_LateAppearingTargetRefused_API(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	const fixedRID = "da000099-0000-4000-8000-000000009234"

	// Capture byte-identical 404 reference for a plain missing ID.
	stRef, _, rawRef := rawReq(t, in, http.MethodPost, retireURL(999_999_991), "", "",
		"Authorization", "Bearer "+adm.Token, "X-Request-Id", fixedRID)
	if stRef != http.StatusNotFound || safeErrCode(rawRef) != "not_found" {
		t.Fatalf("plain missing retire = %d (%s), want 404 not_found", stRef, safeErrCode(rawRef))
	}

	other := in.Env.SecondPool(t)
	sOther := identities.NewStore(other, identities.Seams{Inbox: &portstest.Inbox{}})
	lateName := in.Env.Unique("apilate")

	// Pre-create a name-bound enrollment token for lateName before creation.
	st, _, raw := rawReq(t, in, http.MethodPost, "/v1/enrollment-tokens", "application/json",
		fmt.Sprintf(`{"uses":1,"identity_name":%q}`, lateName), "Authorization", "Bearer "+adm.Token)
	if st != http.StatusCreated {
		t.Fatalf("create bound enroll token = %d (%s)", st, safeErrCode(raw))
	}
	var tokResp api.CreatedEnrollmentToken
	decodeJSON(t, raw, &tokResp, "bound enroll token")

	// Insert lateName in an uncommitted transaction on pool 2 so its allocated ID is known.
	createTx, err := other.SQL().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = createTx.Rollback() }()
	created, err := sOther.CreateAgent(t.Context(), createTx, identities.NewAgent{
		Name:     lateName,
		Method:   "client_secret_basic",
		RegToken: true,
	})
	if err != nil {
		t.Fatalf("uncommitted CreateAgent: %v", err)
	}
	allocatedID := created.View.ID()

	// Start retire on allocatedID; LockForRetire misses (found=false) and pauses.
	release, resCh := pauseClientReq(t, "identities.retire.after_lock_for_retire",
		in, http.MethodPost, retireURL(allocatedID), "", "",
		"Authorization", "Bearer "+adm.Token, "X-Request-Id", fixedRID)
	if err := createTx.Commit(); err != nil {
		release()
		t.Fatalf("commit late agent: %v", err)
	}
	release()

	res := awaitPausedReq(t, resCh)
	if res.status != http.StatusNotFound || !bytes.Equal(res.raw, rawRef) {
		t.Fatalf("late-appearing retire = %d (bytes equal=%v), want byte-identical 404", res.status, bytes.Equal(res.raw, rawRef))
	}
	// Verify late identity, credential, and preexisting bound token are unchanged.
	ids := newIdentitiesStore(in)
	rec, err := ids.RecordByID(t.Context(), in.Store.SQL(), allocatedID)
	if err != nil || rec.View.Retired() {
		t.Fatalf("late identity retired despite refusal: rec=%+v err=%v", rec, err)
	}
	if _, err := ids.ValidCredential(t.Context(), in.Store.SQL(), allocatedID); err != nil {
		t.Fatalf("late identity credential revoked: %v", err)
	}
	p := in.Store.Dialect().Placeholder
	if got := countInt(t, in, "SELECT count(*) FROM enroll_tokens WHERE id = "+p(1)+" AND revoked_at IS NULL", tokResp.EnrollmentToken.Id); got != 1 {
		t.Fatalf("preexisting bound token revoked on refused retire: unrevoked=%d, want 1", got)
	}
}

func TestRule_identity_70_RetireTwice(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	target := fixture.NewAgent(t, in.Env)
	_ = fixture.OpenSession(t, in.Env, target)

	idemKey := "retire-idem-" + in.Env.Unique("k")
	st, _, raw1 := rawReq(t, in, http.MethodPost, retireURL(target.ID), "", "",
		"Authorization", "Bearer "+adm.Token, "Idempotency-Key", idemKey)
	if st != http.StatusOK {
		t.Fatalf("first retire = %d (%s), want 200", st, safeErrCode(raw1))
	}
	var first api.Identity
	decodeJSON(t, raw1, &first, "first retire")

	// Replay with the same Idempotency-Key returns the same body and skips audit.
	st, _, rawReplay := rawReq(t, in, http.MethodPost, retireURL(target.ID), "", "",
		"Authorization", "Bearer "+adm.Token, "Idempotency-Key", idemKey)
	if st != http.StatusOK {
		t.Fatalf("idempotent replay = %d (%s), want 200", st, safeErrCode(rawReplay))
	}
	var replay api.Identity
	decodeJSON(t, rawReplay, &replay, "replay retire")
	if first.RetiredAt == nil || replay.RetiredAt == nil || !time.Time(*first.RetiredAt).Equal(time.Time(*replay.RetiredAt)) {
		t.Fatalf("replay retired_at mismatch: %v vs %v", first.RetiredAt, replay.RetiredAt)
	}
	audits := auditLines(t, in, "retire_identity")
	if len(audits) != 1 || audits[0]["changed"] != true {
		t.Fatalf("after replay: audits = %v, want 1 line with changed=true", audits)
	}

	// Second distinct call (no Idempotency-Key) returns same body, bumps watch 0 times,
	// and writes a second audit line with outcome="ok", changed=false.
	_, watchBefore, err := counters.Read(t.Context(), in.Store.SQL(), in.Store.Dialect())
	if err != nil {
		t.Fatal(err)
	}
	st, _, raw2 := rawReq(t, in, http.MethodPost, retireURL(target.ID), "", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusOK {
		t.Fatalf("second retire = %d (%s), want 200", st, safeErrCode(raw2))
	}
	var second api.Identity
	decodeJSON(t, raw2, &second, "second retire")
	if second.RetiredAt == nil || !time.Time(*first.RetiredAt).Equal(time.Time(*second.RetiredAt)) || second.Admin {
		t.Fatalf("second retire changed record: %+v vs %+v", second, first)
	}
	_, watchAfter, err := counters.Read(t.Context(), in.Store.SQL(), in.Store.Dialect())
	if err != nil {
		t.Fatal(err)
	}
	if watchAfter != watchBefore {
		t.Fatalf("second retire bumped watch counter: %d -> %d", watchBefore, watchAfter)
	}
	audits = auditLines(t, in, "retire_identity")
	if len(audits) != 2 || audits[1]["outcome"] != "ok" || audits[1]["changed"] != false {
		t.Fatalf("after second retire: audits = %v, want 2 lines with second changed=false", audits)
	}
}

func TestRule_api_50_51_52_RetireIdempotency(t *testing.T) {
	in := apitest.StartReal(t)
	_ = fixture.NewAgent(t, in.Env, fixture.WithAdmin()) // keep another live admin
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	target := fixture.NewAgent(t, in.Env)

	idemKey := "retire-auth-replay-" + in.Env.Unique("k")
	st, _, raw := rawReq(t, in, http.MethodPost, retireURL(target.ID), "", "",
		"Authorization", "Bearer "+adm.Token, "Idempotency-Key", idemKey)
	if st != http.StatusOK {
		t.Fatalf("initial retire = %d (%s), want 200", st, safeErrCode(raw))
	}

	// Same-key replay after caller is demoted must answer 403 (never replay 200).
	ids := newIdentitiesStore(in)
	if err := in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		if err := locks.Acquire(t.Context(), tx, in.Store.Dialect(), "admins", store.LockWait); err != nil {
			return err
		}
		return ids.RemoveAdmin(t.Context(), tx, adm.ID, false)
	}); err != nil {
		t.Fatal(err)
	}
	st, _, raw = rawReq(t, in, http.MethodPost, retireURL(target.ID), "", "",
		"Authorization", "Bearer "+adm.Token, "Idempotency-Key", idemKey)
	if st != http.StatusForbidden || safeErrCode(raw) != "forbidden" {
		t.Fatalf("same-key replay after demotion = %d (%s), want 403 forbidden", st, safeErrCode(raw))
	}

	// Retire caller: same-key replay after caller retirement must answer 401.
	otherAdm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	st, _, raw = rawReq(t, in, http.MethodPost, retireURL(adm.ID), "", "", "Authorization", "Bearer "+otherAdm.Token)
	if st != http.StatusOK {
		t.Fatalf("retire caller = %d (%s), want 200", st, safeErrCode(raw))
	}
	st, _, raw = rawReq(t, in, http.MethodPost, retireURL(target.ID), "", "",
		"Authorization", "Bearer "+adm.Token, "Idempotency-Key", idemKey)
	if st != http.StatusUnauthorized || safeErrCode(raw) != "unauthenticated" {
		t.Fatalf("same-key replay after retirement = %d (%s), want 401 unauthenticated", st, safeErrCode(raw))
	}
}

func TestRule_identity_43_RetireLastAdmin(t *testing.T) {
	in := apitest.StartReal(t)
	adm1 := fixture.NewAgent(t, in.Env, fixture.WithAdmin())

	// Clear any other bootstrap admins so adm1 is the sole live administrator.
	d := in.Store.Dialect()
	p := d.Placeholder
	if _, err := in.Store.SQL().ExecContext(t.Context(),
		"UPDATE identities SET admin = "+p(1)+" WHERE id <> "+p(2)+" AND admin = "+p(3), //nolint:gosec // dialect placeholders only
		d.Bool(false), adm1.ID, d.Bool(true)); err != nil {
		t.Fatal(err)
	}

	// Retiring the sole live admin is refused with 409 conflict (not retryable).
	st, _, raw := rawReq(t, in, http.MethodPost, retireURL(adm1.ID), "", "", "Authorization", "Bearer "+adm1.Token)
	if st != http.StatusConflict || safeErrCode(raw) != "conflict" {
		t.Fatalf("retire last admin = %d (%s), want 409 conflict", st, safeErrCode(raw))
	}
	if problemRetryable(t, raw, "last admin problem") {
		t.Fatalf("last admin conflict must not be retryable")
	}
	// adm1 is still live and working.
	st, _, _ = rawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+adm1.Token)
	if st != http.StatusOK {
		t.Fatalf("whoami after refused last-admin retire = %d, want 200", st)
	}

	// Add a second admin: self-retirement now succeeds, leaving adm2 as sole live admin.
	adm2 := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	st, _, raw = rawReq(t, in, http.MethodPost, retireURL(adm1.ID), "", "", "Authorization", "Bearer "+adm1.Token)
	if st != http.StatusOK {
		t.Fatalf("self-retire with second admin = %d (%s), want 200", st, safeErrCode(raw))
	}
	// Now retiring adm2 fails as last live admin (retired adm1 does not count).
	st, _, raw = rawReq(t, in, http.MethodPost, retireURL(adm2.ID), "", "", "Authorization", "Bearer "+adm2.Token)
	if st != http.StatusConflict || safeErrCode(raw) != "conflict" {
		t.Fatalf("retire remaining admin = %d (%s), want 409 conflict", st, safeErrCode(raw))
	}
}

// TestRule_api_72_LastAdminRace exercises two-replica administrator retirement
// races:
//  1. Mutual retirement (A retires B, B retires A): pins exact 401 loser status
//     (caller retired after auth) in both hold orders and 20 unsynchronized rounds.
//  2. Self-retirement last-admin count race (#9242 note 1): the sole two admins
//     each retire THEMSELVES concurrently across replicas A and B (locking
//     distinct identity rows, serialized strictly by lock_rows("admins") +
//     LiveAdminCount < 2), pinning exact 200 + 409 conflict (retryable=false)
//     in both hold orders and 20 unsynchronized rounds.
func TestRule_api_72_LastAdminRace(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.RateAuthPerMinute = 200
		c.RateRequestsPerMinute = 10000
	})
	d := a.Store.Dialect()
	p := d.Placeholder

	resetTwoAdmins := func() (fixture.Agent, fixture.Agent) {
		t.Helper()
		if _, err := a.Store.SQL().ExecContext(t.Context(),
			"UPDATE identities SET admin = "+p(1)+" WHERE admin = "+p(2), //nolint:gosec // dialect placeholders only
			d.Bool(false), d.Bool(true)); err != nil {
			t.Fatal(err)
		}
		return fixture.NewAgent(t, a.Env, fixture.WithAdmin()), fixture.NewAgent(t, a.Env, fixture.WithAdmin())
	}
	ids := newIdentitiesStore(a)
	liveAdminCount := func() int {
		t.Helper()
		n, err := ids.LiveAdminCount(t.Context(), a.Store.SQL())
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	type reqOut struct {
		status int
		raw    []byte
		err    error
	}

	// 1. Mutual retirement: both deterministic hold orders + 20 unsynchronized rounds.
	for _, holdFirst := range []string{"mutual_hold_a", "mutual_hold_b"} {
		t.Run(holdFirst, func(t *testing.T) {
			admA, admB := resetTwoAdmins()
			var (
				pauseSrv, winSrv *apitest.Instance
				pauseAdm, winAdm fixture.Agent
			)
			if holdFirst == "mutual_hold_a" {
				pauseSrv, pauseAdm = a, admA
				winSrv, winAdm = b, admB
			} else {
				pauseSrv, pauseAdm = b, admB
				winSrv, winAdm = a, admA
			}
			release, resCh := pauseClientReq(t, "identity.retire.before_lock",
				pauseSrv, http.MethodPost, retireURL(winAdm.ID), "", "", "Authorization", "Bearer "+pauseAdm.Token)
			st, _, raw := rawReq(t, winSrv, http.MethodPost, retireURL(pauseAdm.ID), "", "", "Authorization", "Bearer "+winAdm.Token)
			if st != http.StatusOK {
				release()
				t.Fatalf("winner retire = %d (%s), want 200", st, safeErrCode(raw))
			}
			release()
			loser := awaitPausedReq(t, resCh)
			// Forced caller-retired-after-auth path must answer exact 401 unauthenticated (#9240/#9248).
			if loser.status != http.StatusUnauthorized || safeErrCode(loser.raw) != "unauthenticated" {
				t.Fatalf("loser = %d (%s), want exact 401 unauthenticated", loser.status, safeErrCode(loser.raw))
			}
			if got := liveAdminCount(); got != 1 {
				t.Fatalf("live admins after %s = %d, want 1", holdFirst, got)
			}
		})
	}

	t.Run("mutual_20_unsynchronized_rounds", func(t *testing.T) {
		for round := range 20 {
			admA, admB := resetTwoAdmins()
			var wg sync.WaitGroup
			start := make(chan struct{})
			var outA, outB reqOut
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				outA.status, _, outA.raw, outA.err = tryRawReq(ctx, a, http.MethodPost, retireURL(admB.ID), "", "", "Authorization", "Bearer "+admA.Token)
			}()
			go func() {
				defer wg.Done()
				<-start
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				outB.status, _, outB.raw, outB.err = tryRawReq(ctx, b, http.MethodPost, retireURL(admA.ID), "", "", "Authorization", "Bearer "+admB.Token)
			}()
			close(start)
			wg.Wait()

			if outA.err != nil || outB.err != nil {
				t.Fatalf("round %d transport error: A=%v B=%v", round, outA.err, outB.err)
			}
			// Exactly one 200 and one 401 unauthenticated (never 500 or anything else; #9240/#9248).
			var loser reqOut
			switch {
			case outA.status == http.StatusOK && outB.status != http.StatusOK:
				loser = outB
			case outB.status == http.StatusOK && outA.status != http.StatusOK:
				loser = outA
			default:
				t.Fatalf("round %d: stA=%d stB=%d, want exactly one 200 and one 401", round, outA.status, outB.status)
			}
			if loser.status != http.StatusUnauthorized || safeErrCode(loser.raw) != "unauthenticated" {
				t.Fatalf("round %d: loser=%d (%s), want exact 401 unauthenticated", round, loser.status, safeErrCode(loser.raw))
			}
			if got := liveAdminCount(); got != 1 {
				t.Fatalf("round %d: live admins = %d, want 1", round, got)
			}
		}
	})

	// 2. Self-retirement last-admin count race (#9242 note 1, #9278): each of the
	// two sole admins retires ITSELF, locking different identity rows so only
	// lock_rows("admins") + LiveAdminCount < 2 serializes them -> exact 200 + 409
	// conflict (retryable=false). The hold orders pause A inside the transaction
	// right after LiveAdminCount passes (identities.retire.after_admin_count),
	// wait for B to block on lock_rows("admins"), then release A.
	for _, holdFirst := range []string{"self_hold_a", "self_hold_b"} {
		t.Run(holdFirst, func(t *testing.T) {
			admA, admB := resetTwoAdmins()
			var (
				pauseSrv, waiterSrv *apitest.Instance
				pauseAdm, waiterAdm fixture.Agent
			)
			if holdFirst == "self_hold_a" {
				pauseSrv, pauseAdm = a, admA
				waiterSrv, waiterAdm = b, admB
			} else {
				pauseSrv, pauseAdm = b, admB
				waiterSrv, waiterAdm = a, admA
			}
			release, resWinCh := pauseClientReq(t, "identities.retire.after_admin_count",
				pauseSrv, http.MethodPost, retireURL(pauseAdm.ID), "", "", "Authorization", "Bearer "+pauseAdm.Token)

			waiterCh := make(chan reqOut, 1)
			waiterErrCh := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				st, _, raw, err := tryRawReq(ctx, waiterSrv, http.MethodPost, retireURL(waiterAdm.ID), "", "", "Authorization", "Bearer "+waiterAdm.Token)
				waiterCh <- reqOut{st, raw, err}
				waiterErrCh <- err
			}()
			// Wait until the concurrent self-retire is blocked on lock_rows("admins").
			pauseSrv.Env.WaitForLockWaiter(t, waiterErrCh)
			release()

			winner := awaitPausedReq(t, resWinCh)
			if winner.status != http.StatusOK {
				t.Fatalf("winner self-retire = %d (%s), want 200", winner.status, safeErrCode(winner.raw))
			}
			loser := <-waiterCh
			if loser.err != nil {
				t.Fatalf("self-retire loser transport error: %v", loser.err)
			}
			if loser.status != http.StatusConflict || safeErrCode(loser.raw) != "conflict" || problemRetryable(t, loser.raw, "self-retire loser") {
				t.Fatalf("self-retire loser = %d (%s), want non-retryable 409 conflict", loser.status, safeErrCode(loser.raw))
			}
			if got := liveAdminCount(); got != 1 {
				t.Fatalf("live admins after %s = %d, want 1", holdFirst, got)
			}
		})
	}

	t.Run("self_20_unsynchronized_rounds", func(t *testing.T) {
		for round := range 20 {
			admA, admB := resetTwoAdmins()
			var wg sync.WaitGroup
			start := make(chan struct{})
			var outA, outB reqOut
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				outA.status, _, outA.raw, outA.err = tryRawReq(ctx, a, http.MethodPost, retireURL(admA.ID), "", "", "Authorization", "Bearer "+admA.Token)
			}()
			go func() {
				defer wg.Done()
				<-start
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				outB.status, _, outB.raw, outB.err = tryRawReq(ctx, b, http.MethodPost, retireURL(admB.ID), "", "", "Authorization", "Bearer "+admB.Token)
			}()
			close(start)
			wg.Wait()

			if outA.err != nil || outB.err != nil {
				t.Fatalf("self round %d transport error: A=%v B=%v", round, outA.err, outB.err)
			}
			var loser reqOut
			switch {
			case outA.status == http.StatusOK && outB.status != http.StatusOK:
				loser = outB
			case outB.status == http.StatusOK && outA.status != http.StatusOK:
				loser = outA
			default:
				t.Fatalf("self round %d: stA=%d stB=%d, want exactly one 200 and one 409", round, outA.status, outB.status)
			}
			if loser.status != http.StatusConflict || safeErrCode(loser.raw) != "conflict" || problemRetryable(t, loser.raw, "self-retire loser") {
				t.Fatalf("self round %d: loser=%d (%s), want non-retryable 409 conflict", round, loser.status, safeErrCode(loser.raw))
			}
			if got := liveAdminCount(); got != 1 {
				t.Fatalf("self round %d: live admins = %d, want 1", round, got)
			}
		}
	})
}

func TestRule_identity_07_ServerNotRetired(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	non := fixture.NewAgent(t, in.Env)
	sid := apiIdentityID(t, in, "server")

	// Non-admin gets 403 forbidden before touching server row.
	st, _, raw := rawReq(t, in, http.MethodPost, retireURL(sid), "", "", "Authorization", "Bearer "+non.Token)
	if st != http.StatusForbidden || safeErrCode(raw) != "forbidden" {
		t.Fatalf("non-admin retire server = %d (%s), want 403 forbidden", st, safeErrCode(raw))
	}

	// Admin gets 409 conflict with retryable=false; server stays live.
	st, _, raw = rawReq(t, in, http.MethodPost, retireURL(sid), "", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusConflict || safeErrCode(raw) != "conflict" {
		t.Fatalf("retire server = %d (%s), want 409 conflict", st, safeErrCode(raw))
	}
	if problemRetryable(t, raw, "server retire problem") {
		t.Fatalf("server retire conflict must not be retryable")
	}
	v, err := idrow.View(t.Context(), in.Store.SQL(), in.Store.Dialect(), sid)
	if err != nil || v.Retired() {
		t.Fatalf("server view after refused retire: %+v err=%v", v, err)
	}
}

func TestRetire_NonAdminForbiddenBeforeLock(t *testing.T) {
	in := apitest.StartReal(t)
	non := fixture.NewAgent(t, in.Env)
	target := fixture.NewAgent(t, in.Env)
	sid := apiIdentityID(t, in, "server")

	// Hold lock_rows("admins") FOR UPDATE so any lock attempt would block for LockWait.
	tx, err := in.Store.SQL().BeginTx(context.WithoutCancel(t.Context()), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := locks.Acquire(t.Context(), tx, in.Store.Dialect(), "admins", store.LockWait); err != nil {
		t.Fatal(err)
	}

	var bodies []string
	start := time.Now()
	for _, id := range []int64{target.ID, sid, 999_999_999} {
		st, _, raw := rawReq(t, in, http.MethodPost, retireURL(id), "", "", "Authorization", "Bearer "+non.Token)
		if st != http.StatusForbidden || safeErrCode(raw) != "forbidden" {
			t.Fatalf("non-admin retire(%d) = %d (%s), want 403 forbidden", id, st, safeErrCode(raw))
		}
		var p struct {
			Code   string `json:"code"`
			Detail string `json:"detail"`
		}
		decodeJSON(t, raw, &p, "non-admin 403")
		bodies = append(bodies, p.Code+"|"+p.Detail)
	}
	if elapsed := time.Since(start); elapsed >= store.LockWait/2 {
		t.Fatalf("non-admin 403 waited on admins lock (%v)", elapsed)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if bodies[0] != bodies[1] || bodies[1] != bodies[2] {
		t.Fatalf("non-admin 403 bodies differ across live/server/missing: %v", bodies)
	}
	if audits := auditLines(t, in, "retire_identity"); len(audits) != 0 {
		t.Fatalf("non-admin 403 wrote %d audit lines, want 0", len(audits))
	}
}

func TestRetire_LockTimeoutAndDemotedNoLeak(t *testing.T) {
	a, b := apitest.StartRealPair(t)
	_ = fixture.NewAgent(t, a.Env, fixture.WithAdmin()) // keep another live admin
	adm := fixture.NewAgent(t, a.Env, fixture.WithAdmin())
	target := fixture.NewAgent(t, a.Env)

	// 1. Holding admins lock causes retire to fail with retryable 503 unavailable,
	// roll back completely, release admins (verified with WAIT 5), and audit outcome="unavailable".
	tx, err := a.Store.SQL().BeginTx(context.WithoutCancel(t.Context()), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := locks.Acquire(t.Context(), tx, a.Store.Dialect(), "admins", store.LockWait); err != nil {
		t.Fatal(err)
	}
	st, _, raw := rawReq(t, a, http.MethodPost, retireURL(target.ID), "", "", "Authorization", "Bearer "+adm.Token)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if st != http.StatusServiceUnavailable || safeErrCode(raw) != "unavailable" {
		t.Fatalf("retire under held admins lock = %d (%s), want 503 unavailable", st, safeErrCode(raw))
	}
	if !problemRetryable(t, raw, "lock timeout problem") {
		t.Fatalf("lock timeout unavailable must be retryable")
	}
	// Verify admins lock is released using WAIT 5 (never NOWAIT, DBA Note 6).
	if err := b.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		return locks.Acquire(t.Context(), tx, b.Store.Dialect(), "admins", store.LockWait)
	}); err != nil {
		t.Fatalf("admins lock not released after timeout: %v", err)
	}
	v, err := idrow.View(t.Context(), a.Store.SQL(), a.Store.Dialect(), target.ID)
	if err != nil || v.Retired() {
		t.Fatalf("target changed after lock timeout: %+v err=%v", v, err)
	}
	wantAudit(t, a, "lock timeout", "retire_identity", 1, "unavailable", adm.Name, strconv.FormatInt(target.ID, 10))

	// 2. Admin demoted before lock calling retire on a NONEXISTENT id gets 403
	// (never 404) and writes no idempotency receipt.
	missingID := int64(999_999_998)
	idemKey := "demoted-missing-" + a.Env.Unique("k")
	release, resCh := pauseClientReq(t, "identity.retire.before_lock",
		a, http.MethodPost, retireURL(missingID), "", "",
		"Authorization", "Bearer "+adm.Token, "Idempotency-Key", idemKey)

	ids := newIdentitiesStore(b)
	if err := b.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		if err := locks.Acquire(t.Context(), tx, b.Store.Dialect(), "admins", store.LockWait); err != nil {
			return err
		}
		return ids.RemoveAdmin(t.Context(), tx, adm.ID, false)
	}); err != nil {
		release()
		t.Fatal(err)
	}
	release()

	res := awaitPausedReq(t, resCh)
	if res.status != http.StatusForbidden || safeErrCode(res.raw) != "forbidden" {
		t.Fatalf("demoted admin retire(missing) = %d (%s), want 403 forbidden", res.status, safeErrCode(res.raw))
	}
	p := a.Store.Dialect().Placeholder
	if receipts := countInt(t, a, "SELECT count(*) FROM idem_receipts WHERE identity_id = "+p(1)+" AND idem_key = "+p(2), adm.ID, idemKey); receipts != 0 {
		t.Fatalf("demoted refusal stored %d idempotency receipts, want 0", receipts)
	}
}

func TestRule_log_05_Retire(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	target := fixture.NewAgent(t, in.Env)
	sid := apiIdentityID(t, in, "server")

	// Verify create_enrollment_token audit line carries actor and numeric token ID
	// in target including for unbound tokens (Decision 61 / Security #9135 condition 1).
	st, _, raw := rawReq(t, in, http.MethodPost, "/v1/enrollment-tokens", "application/json", `{"uses":2}`,
		"Authorization", "Bearer "+adm.Token)
	if st != http.StatusCreated {
		t.Fatalf("createEnrollmentToken(unbound) = %d (%s), want 201", st, safeErrCode(raw))
	}
	var etResp api.CreatedEnrollmentToken
	decodeJSON(t, raw, &etResp, "unbound enrollment token")
	wantAudit(t, in, "create unbound enroll token", "create_enrollment_token", 1, "ok", adm.Name, strconv.FormatInt(etResp.EnrollmentToken.Id, 10))

	// 1. Not found -> outcome="not_found".
	st, _, _ = rawReq(t, in, http.MethodPost, retireURL(999_999_997), "", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusNotFound {
		t.Fatalf("missing retire = %d, want 404", st)
	}
	wantAudit(t, in, "not_found", "retire_identity", 1, "not_found", adm.Name, "999999997")

	// 2. Server conflict -> outcome="conflict".
	st, _, _ = rawReq(t, in, http.MethodPost, retireURL(sid), "", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusConflict {
		t.Fatalf("server retire = %d, want 409", st)
	}
	wantAudit(t, in, "conflict", "retire_identity", 2, "conflict", adm.Name, strconv.FormatInt(sid, 10))

	// 3. Successful retire -> outcome="ok", target_name=target.Name, changed=true.
	st, _, _ = rawReq(t, in, http.MethodPost, retireURL(target.ID), "", "", "Authorization", "Bearer "+adm.Token)
	if st != http.StatusOK {
		t.Fatalf("ok retire = %d, want 200", st)
	}
	wantAudit(t, in, "ok", "retire_identity", 3, "ok", adm.Name, strconv.FormatInt(target.ID, 10))
	lines := auditLines(t, in, "retire_identity")
	if lines[2]["target_name"] != target.Name || lines[2]["changed"] != true {
		t.Fatalf("ok audit line missing target_name/changed: %v", lines[2])
	}
	// log-05: no secret token text ever appears in logs.
	logText := in.LogText()
	for label, sec := range map[string]string{
		"admin bearer":  adm.Token,
		"target bearer": target.Token,
		"enroll secret": etResp.Token,
	} {
		if strings.Contains(logText, sec) {
			t.Fatalf("log leaked %s secret", label)
		}
	}
}

// TestRetire_AtCapUnderLoad proves POST /v1/identities/{id}/retire succeeds
// under active concurrent pressure (2 touchSession workers + 1 continuous inbox
// sender) with the target at the 200 unclosed-session cap (3 subscriptions,
// 600 cursors) and cleans up completely within 15s. Decision 60 worst-case
// 100-subscription sizing is owned by #170's dedicated store measurement (#9248).
func TestRetire_AtCapUnderLoad(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 200
		c.RateRequestsPerMinute = 10000
	})
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	target := fixture.NewAgent(t, in.Env)
	sender := fixture.NewAgent(t, in.Env)

	// 1. Seed 1 live session FIRST, then grow to the cap of 200 unclosed sessions.
	liveSess := fixture.OpenSession(t, in.Env, target)
	fixture.FillLapsed(t, in.Env, target.ID, 200)

	// 2. Subscribe target to 2 channels (+1 implicit inbox = 3) and populate all 600 cursors.
	ch1 := fixture.NewChannel(t, in.Env, target)
	ch2 := fixture.NewChannel(t, in.Env, target)
	for _, ch := range []int64{ch1, ch2} {
		st, _, raw := rawReq(t, in, http.MethodPut, fmt.Sprintf("/v1/channels/%d/subscription", ch),
			"", "", "Authorization", "Bearer "+target.Token, "Agentmesh-Session", liveSess)
		if st != http.StatusOK && st != http.StatusNoContent && st != http.StatusCreated {
			t.Fatalf("subscribe ch %d = %d (%s)", ch, st, safeErrCode(raw))
		}
	}
	p := in.Store.Dialect().Placeholder
	//nolint:gosec // Fixed test SQL with dialect placeholder only.
	seedCursors := "INSERT INTO cursors (session_id,subscription_id,seq) SELECT s.id,b.id,0 FROM sessions s JOIN subscriptions b ON b.identity_id=s.identity_id WHERE s.identity_id=" + p(1) + " AND NOT EXISTS (SELECT 1 FROM cursors c WHERE c.session_id=s.id AND c.subscription_id=b.id)"
	if _, err := in.Env.Owner.ExecContext(t.Context(), seedCursors, target.ID); err != nil {
		t.Fatalf("seed cursors: %v", err)
	}

	// Assert exact pre-load counts before starting load (#9248).
	preSessions, preSubs, preCursors, preInboxes := retireCounts(t, in, target.ID)
	if preSessions != 200 || preSubs != 3 || preCursors != 600 || preInboxes != 1 {
		t.Fatalf("pre-load counts: sessions=%d subs=%d cursors=%d inboxes=%d, want exact 200 / 3 / 600 / 1",
			preSessions, preSubs, preCursors, preInboxes)
	}

	// 3. Start 2 concurrent in-flight target workers (touchSession) + 1 continuous inbox sender.
	// Require each worker's first request to succeed (200 touch / 201 send) before
	// signaling ready, and propagate any error to the parent (#9237/#9239).
	workerCtx, workerCancel := context.WithCancel(t.Context())
	var stop atomic.Bool
	var wg sync.WaitGroup
	defer func() {
		stop.Store(true)
		workerCancel()
		wg.Wait()
	}()
	workersReady := make(chan error, 3)

	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			reported := false
			for !stop.Load() {
				reqCtx, cancel := context.WithTimeout(workerCtx, 10*time.Second)
				st, _, _, err := tryRawReq(reqCtx, in, http.MethodPost, "/v1/sessions/"+liveSess+"/touch", "", "",
					"Authorization", "Bearer "+target.Token)
				cancel()
				if !reported {
					reported = true
					if err != nil {
						workersReady <- fmt.Errorf("touch worker %d: %w", idx, err)
						return
					}
					if st != http.StatusOK {
						workersReady <- fmt.Errorf("touch worker %d first status = %d, want 200", idx, st)
						return
					}
					workersReady <- nil
				}
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		reported := false
		for !stop.Load() {
			reqCtx, cancel := context.WithTimeout(workerCtx, 10*time.Second)
			st, _, _, err := tryRawReq(reqCtx, in, http.MethodPost, fmt.Sprintf("/v1/channels/%d/messages", target.InboxID),
				"application/json", `{"content":"ping"}`, "Authorization", "Bearer "+sender.Token)
			cancel()
			if !reported {
				reported = true
				if err != nil {
					workersReady <- fmt.Errorf("inbox sender: %w", err)
					return
				}
				if st != http.StatusCreated {
					workersReady <- fmt.Errorf("inbox sender first status = %d, want 201", st)
					return
				}
				workersReady <- nil
			}
		}
	}()
	for range 3 {
		select {
		case err := <-workersReady:
			if err != nil {
				t.Fatalf("load worker failed before retire: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("timed out waiting for load workers to confirm first request")
		}
	}

	// 4. Retire target under proven active load; must answer 200 OK.
	st, _, raw := rawReq(t, in, http.MethodPost, retireURL(target.ID), "", "", "Authorization", "Bearer "+adm.Token)
	stop.Store(true)
	workerCancel()
	wg.Wait()

	if st != http.StatusOK {
		t.Fatalf("retire at cap under load = %d (%s), want 200", st, safeErrCode(raw))
	}
	t.Logf("TestRetire_AtCapUnderLoad: engine=%s pre=(sessions=%d subs=%d cursors=%d)",
		in.Env.Engine, preSessions, preSubs, preCursors)

	// 5. Verify complete cleanup: 0 unclosed sessions, 0 subscriptions, 0 cursors, 0 live inboxes.
	postSessions, postSubs, postCursors, postInboxes := retireCounts(t, in, target.ID)
	if postSessions != 0 || postSubs != 0 || postCursors != 0 || postInboxes != 0 {
		t.Fatalf("post-retire leftovers: sessions=%d subs=%d cursors=%d inboxes=%d, want all 0",
			postSessions, postSubs, postCursors, postInboxes)
	}
}
