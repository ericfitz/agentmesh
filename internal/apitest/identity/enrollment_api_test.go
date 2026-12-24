//go:build apitest

package identity_test

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

type enrollTokenBody struct {
	ID           int64   `json:"id"`
	Label        *string `json:"label"`
	IdentityName *string `json:"identity_name"`
	Scope        *int64  `json:"scope"`
	UsesLeft     int     `json:"uses_left"`
	ExpiresAt    string  `json:"expires_at"`
	CreatedAt    string  `json:"created_at"`
	Replaces     *bool   `json:"replaces"`
	RevokedAt    *string `json:"revoked_at"`
}

type createdEnrollBody struct {
	EnrollmentToken enrollTokenBody `json:"enrollment_token"`
	Token           string          `json:"token"`
}

type enrollPageBody struct {
	Items      []enrollTokenBody `json:"items"`
	NextCursor *string           `json:"next_cursor"`
}

func parseRFC3339(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("parse timestamp %q: %v", s, err)
	}
	return ts
}

func TestRule_identity_15_SecretOnce(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())

	var created createdEnrollBody
	status := in.JSON(t, "POST", "/v1/enrollment-tokens", &adm, map[string]any{
		"label":      in.Env.Unique("sec"),
		"uses":       5,
		"expires_in": 300,
	}, &created)
	if status != 201 {
		t.Fatalf("POST /v1/enrollment-tokens: status %d, want 201", status)
	}
	if !strings.HasPrefix(created.Token, "amenr_") || !credential.WellFormed(credential.EnrollmentToken, created.Token) {
		t.Fatalf("returned token does not match amenr_ form (len=%d)", len(created.Token))
	}

	// List never returns the token secret.
	status, raw := in.Do(t, "GET", "/v1/enrollment-tokens", &adm, nil)
	if status != 200 {
		t.Fatalf("GET /v1/enrollment-tokens: status %d (%s)", status, safeErrCode(raw))
	}
	if strings.Contains(string(raw), created.Token) || strings.Contains(string(raw), "amenr_") {
		t.Fatal("GET /v1/enrollment-tokens leaked token secret")
	}

	// Table holds only the SHA-256 hash, never the raw token.
	p := in.Env.DB.Dialect().Placeholder
	var storedHash string
	if err := in.Env.DB.SQL().QueryRowContext(t.Context(),
		"SELECT token_hash FROM enroll_tokens WHERE id = "+p(1), created.EnrollmentToken.ID).Scan(&storedHash); err != nil {
		t.Fatalf("query token_hash: %v", in.Env.DB.Describe("query token_hash", err))
	}
	if storedHash != credential.Hash(created.Token) || storedHash == created.Token {
		t.Fatal("enroll_tokens did not store SHA-256 hash only")
	}
}

func TestRule_identity_54_CreateListRevoke(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	nonAdm := fixture.NewAgent(t, in.Env)

	// uses 0 and 1001 are validation.
	for _, badUses := range []int{0, 1001} {
		status, raw := in.Do(t, "POST", "/v1/enrollment-tokens", &adm, map[string]any{
			"uses": badUses,
		})
		if status != 400 {
			t.Fatalf("uses=%d: status %d (%s), want 400", badUses, status, safeErrCode(raw))
		}
		if code, _, _ := in.Problem(t, raw); code != "validation" {
			t.Errorf("uses=%d: code %q, want validation", badUses, code)
		}
	}

	// uses 1 and 1000 succeed.
	var c1, c2, c3 createdEnrollBody
	for _, tc := range []struct {
		uses int
		out  *createdEnrollBody
	}{
		{1, &c1},
		{1000, &c2},
		{5, &c3},
	} {
		status := in.JSON(t, "POST", "/v1/enrollment-tokens", &adm, map[string]any{
			"uses": tc.uses,
		}, tc.out)
		if status != 201 {
			t.Fatalf("create uses=%d: status %d, want 201", tc.uses, status)
		}
		if tc.out.EnrollmentToken.UsesLeft != tc.uses {
			t.Errorf("uses_left = %d, want %d", tc.out.EnrollmentToken.UsesLeft, tc.uses)
		}
	}

	// List ordered strictly by id ascending across pages of limit=1.
	var seenIDs []int64
	cursorParam := ""
	for range 100 {
		target := "/v1/enrollment-tokens?limit=1"
		if cursorParam != "" {
			target += "&cursor=" + url.QueryEscape(cursorParam)
		}
		var page enrollPageBody
		status := in.JSON(t, "GET", target, &adm, nil, &page)
		if status != 200 {
			t.Fatalf("GET %s: status %d, want 200", target, status)
		}
		if len(page.Items) > 1 {
			t.Fatalf("limit=1 returned %d items", len(page.Items))
		}
		for _, it := range page.Items {
			if len(seenIDs) > 0 && it.ID <= seenIDs[len(seenIDs)-1] {
				t.Fatalf("ids not strictly ascending: %d after %d", it.ID, seenIDs[len(seenIDs)-1])
			}
			seenIDs = append(seenIDs, it.ID)
		}
		if page.NextCursor == nil {
			break
		}
		cursorParam = *page.NextCursor
	}
	wantSet := map[int64]bool{c1.EnrollmentToken.ID: false, c2.EnrollmentToken.ID: false, c3.EnrollmentToken.ID: false}
	for _, id := range seenIDs {
		if _, ok := wantSet[id]; ok {
			wantSet[id] = true
		}
	}
	for id, found := range wantSet {
		if !found {
			t.Errorf("created token id %d missing from paged list walk", id)
		}
	}

	// Revoke is final; second revoke answers the exact same body.
	revokePath := fmt.Sprintf("/v1/enrollment-tokens/%d/revoke", c1.EnrollmentToken.ID)
	status1, raw1 := in.Do(t, "POST", revokePath, &adm, nil)
	if status1 != 200 {
		t.Fatalf("first revoke: status %d (%s)", status1, safeErrCode(raw1))
	}
	var rev1 enrollTokenBody
	decodeJSON(t, raw1, &rev1, "rev1")
	if rev1.RevokedAt == nil || *rev1.RevokedAt == "" {
		t.Fatalf("first revoke missing revoked_at (len=%d)", len(raw1))
	}

	status2, raw2 := in.Do(t, "POST", revokePath, &adm, nil)
	if status2 != 200 {
		t.Fatalf("second revoke: status %d (%s)", status2, safeErrCode(raw2))
	}
	if string(raw2) != string(raw1) {
		t.Fatalf("second revoke body differed (len1=%d len2=%d)", len(raw1), len(raw2))
	}

	// Non-administrator gets forbidden on all three, including a token id that does not exist.
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/v1/enrollment-tokens", map[string]any{"uses": 1}},
		{"GET", "/v1/enrollment-tokens", nil},
		{"POST", revokePath, nil},
		{"POST", "/v1/enrollment-tokens/999999999/revoke", nil},
	} {
		st, raw := in.Do(t, tc.method, tc.path, &nonAdm, tc.body)
		if st != 403 {
			t.Errorf("non-admin %s %s: status %d (%s), want 403", tc.method, tc.path, st, safeErrCode(raw))
			continue
		}
		if code, _, _ := in.Problem(t, raw); code != "forbidden" {
			t.Errorf("non-admin %s %s: code %q, want forbidden", tc.method, tc.path, code)
		}
	}
}

func TestRule_identity_54_ExpiresIn(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())

	// Refused (never clamped): 0, negative, 604801, non-integer, and unknown member expires_at.
	badBodies := map[string]string{
		"zero":               `{"uses":1,"expires_in":0}`,
		"negative":           `{"uses":1,"expires_in":-1}`,
		"over max":           `{"uses":1,"expires_in":604801}`,
		"float":              `{"uses":1,"expires_in":300.5}`,
		"string":             `{"uses":1,"expires_in":"300"}`,
		"unknown expires_at": `{"uses":1,"expires_at":"2027-01-01T00:00:00Z"}`,
	}
	for name, body := range badBodies {
		t.Run("refuse/"+name, func(t *testing.T) {
			status, raw := in.Do(t, "POST", "/v1/enrollment-tokens", &adm, body)
			if status != 400 {
				t.Fatalf("status %d (%s), want 400", status, safeErrCode(raw))
			}
			if code, _, _ := in.Problem(t, raw); code != "validation" {
				t.Fatalf("code %q, want validation", code)
			}
		})
	}

	// Accepted: omitted (default 300s), 1s, and 604800s (7d), computed on DB clock.
	goodCases := []struct {
		name string
		body map[string]any
		want time.Duration
	}{
		{"default 300s", map[string]any{"uses": 1}, 300 * time.Second},
		{"min 1s", map[string]any{"uses": 1, "expires_in": 1}, time.Second},
		{"max 7d", map[string]any{"uses": 1, "expires_in": 604800}, 7 * 24 * time.Hour},
	}
	for _, tc := range goodCases {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			var created createdEnrollBody
			status := in.JSON(t, "POST", "/v1/enrollment-tokens", &adm, tc.body, &created)
			if status != 201 {
				t.Fatalf("status %d, want 201", status)
			}
			createdAt := parseRFC3339(t, created.EnrollmentToken.CreatedAt)
			expiresAt := parseRFC3339(t, created.EnrollmentToken.ExpiresAt)
			diff := expiresAt.Sub(createdAt)
			if diff < tc.want-50*time.Millisecond || diff > tc.want+50*time.Millisecond {
				t.Fatalf("expires_at - created_at = %v, want ~%v", diff, tc.want)
			}
			// Millisecond precision (glossary-09).
			if expiresAt.Nanosecond()%int(time.Millisecond) != 0 {
				t.Fatalf("expires_at %q has sub-millisecond precision", created.EnrollmentToken.ExpiresAt)
			}
		})
	}
}

func TestEnroll_UnknownScope_API(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())

	var before int
	if err := in.Env.DB.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM enroll_tokens").Scan(&before); err != nil {
		t.Fatalf("count before: %v", err)
	}

	status, raw := in.Do(t, "POST", "/v1/enrollment-tokens", &adm, map[string]any{
		"scope": 999999999,
		"uses":  1,
	})
	if status != 404 {
		t.Fatalf("unknown scope: status %d (%s), want 404", status, safeErrCode(raw))
	}
	if code, _, _ := in.Problem(t, raw); code != "not_found" {
		t.Errorf("unknown scope: code %q, want not_found", code)
	}

	var after int
	if err := in.Env.DB.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM enroll_tokens").Scan(&after); err != nil {
		t.Fatalf("count after: %v", err)
	}
	if after != before {
		t.Fatalf("enroll_tokens count changed from %d to %d on unknown scope", before, after)
	}
}

func TestRule_log_05_EnrollmentTokens(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())

	var created createdEnrollBody
	if status := in.JSON(t, "POST", "/v1/enrollment-tokens", &adm, map[string]any{
		"uses": 2,
	}, &created); status != 201 {
		t.Fatalf("create: status %d, want 201", status)
	}
	if status, raw := in.Do(t, "POST", fmt.Sprintf("/v1/enrollment-tokens/%d/revoke", created.EnrollmentToken.ID), &adm, nil); status != 200 {
		t.Fatalf("revoke: status %d (%s)", status, safeErrCode(raw))
	}

	logs := in.LogText()
	if strings.Contains(logs, created.Token) || strings.Contains(logs, "amenr_") {
		t.Fatal("server logs leaked enrollment token secret")
	}

	wantID := strconv.FormatInt(created.EnrollmentToken.ID, 10)
	var sawCreate, sawRevoke int
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if rec["audit"] != true {
			continue
		}
		if rec["target"] != wantID || rec["actor"] != adm.Name || rec["outcome"] != "ok" {
			continue
		}
		switch rec["operation"] {
		case "create_enrollment_token":
			sawCreate++
		case "revoke_enrollment_token":
			sawRevoke++
		}
	}
	if sawCreate != 1 || sawRevoke != 1 {
		t.Fatalf("audit lines for token %s: create=%d revoke=%d, want 1 each\nlogs:\n%s", wantID, sawCreate, sawRevoke, logs)
	}
}

// TestRule_api_51_ReplayRevokeEnrollmentToken: a revoke with an Idempotency-Key
// answers a repeat of the same request with the first status and an equal
// body, and the revocation happens once (one audit line); the same key on
// another token's path is a conflict that is not retryable (api-51, api-73).
func TestRule_api_51_ReplayRevokeEnrollmentToken(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	create := func() createdEnrollBody {
		var c createdEnrollBody
		if status := in.JSON(t, "POST", "/v1/enrollment-tokens", &adm, map[string]any{"uses": 1}, &c); status != 201 {
			t.Fatalf("create: status %d", status)
		}
		return c
	}
	first, second := create(), create()
	path := func(c createdEnrollBody) string {
		return fmt.Sprintf("/v1/enrollment-tokens/%d/revoke", c.EnrollmentToken.ID)
	}
	const key = "revoke-replay-1"

	status1, raw1 := in.Do(t, "POST", path(first), &adm, nil, "Idempotency-Key", key)
	if status1 != 200 {
		t.Fatalf("first revoke: status %d (%s)", status1, safeErrCode(raw1))
	}
	status2, raw2 := in.Do(t, "POST", path(first), &adm, nil, "Idempotency-Key", key)
	if status2 != status1 || string(raw2) != string(raw1) {
		t.Fatalf("replay: status %d (%s, len=%d), want %d (len=%d)", status2, safeErrCode(raw2), len(raw2), status1, len(raw1))
	}

	// Another path with the same key is a mismatch: conflict, not retryable.
	status3, raw3 := in.Do(t, "POST", path(second), &adm, nil, "Idempotency-Key", key)
	if status3 != 409 {
		t.Fatalf("another token with the key: status %d (%s), want 409", status3, safeErrCode(raw3))
	}
	if code, retryable, _ := in.Problem(t, raw3); code != "conflict" || retryable {
		t.Fatalf("another token with the key: code %q retryable %v, want conflict and false", code, retryable)
	}

	// The revocation happened once.
	wantID := strconv.FormatInt(first.EnrollmentToken.ID, 10)
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(in.LogText()), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) == nil && rec["audit"] == true &&
			rec["operation"] == "revoke_enrollment_token" && rec["target"] == wantID {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d audit lines for the revoked token, want 1", n)
	}
}

// No enrollment token is issued for a scope that is done (access-34).
func TestEnroll_DoneScope_API(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	scope := fixture.NewScope(t, in.Env, in.Env.Unique("done"))
	p := in.Env.DB.Dialect().Placeholder
	if _, err := in.Env.DB.SQL().ExecContext(t.Context(), "UPDATE scopes SET state = 'done' WHERE id = "+p(1), scope); err != nil {
		t.Fatal(err)
	}
	status, raw := in.Do(t, "POST", "/v1/enrollment-tokens", &adm, map[string]any{"scope": scope, "uses": 1})
	if status != 409 {
		t.Fatalf("done scope: status %d (%s), want 409", status, safeErrCode(raw))
	}
	if code, _, _ := in.Problem(t, raw); code != "conflict" {
		t.Errorf("done scope: code %q, want conflict", code)
	}
}

// A cursor issued by the enrollment token list carries no name, so the identity
// list refuses it.
func TestListIdentities_RefusesEnrollmentTokenCursor(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	for range 2 {
		if st, raw := in.Do(t, "POST", "/v1/enrollment-tokens", &adm, map[string]any{"uses": 1}); st != 201 {
			t.Fatalf("create: %d (%s)", st, safeErrCode(raw))
		}
	}
	var page struct {
		NextCursor string `json:"next_cursor"`
	}
	if st := in.JSON(t, "GET", "/v1/enrollment-tokens?limit=1", &adm, nil, &page); st != 200 || page.NextCursor == "" {
		t.Fatalf("list: %d, has cursor %t", st, page.NextCursor != "")
	}
	st, raw := in.Do(t, "GET", "/v1/identities?cursor="+url.QueryEscape(page.NextCursor), &adm, nil)
	if st != 400 {
		t.Fatalf("status = %d (%s), want 400", st, safeErrCode(raw))
	}
	if code, _, _ := in.Problem(t, raw); code != "validation" {
		t.Fatalf("code = %q, want validation", code)
	}
}
