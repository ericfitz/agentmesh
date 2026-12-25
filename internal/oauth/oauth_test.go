package oauth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sijms/go-ora/v3/network"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

func TestOAuth_ParseForm(t *testing.T) {
	allowed := map[string]int{
		"grant_type":       128,
		"client_id":        63,
		"client_assertion": 8192,
		"token":            512,
	}

	got, oerr := ParseForm([]byte("grant_type=client_credentials&client_id=agent-1"), allowed)
	if oerr != nil {
		t.Fatalf("valid form: %v", oerr)
	}
	if got["grant_type"] != "client_credentials" || got["client_id"] != "agent-1" {
		t.Fatalf("valid form = %v", got)
	}

	// Empty body produces empty map (handler checks required fields).
	empty, oerr := ParseForm(nil, allowed)
	if oerr != nil || len(empty) != 0 {
		t.Fatalf("empty body = (%v, %v)", empty, oerr)
	}

	// Byte bounds exact at limit succeed, +1 fail (api-08).
	if _, oerr := ParseForm([]byte("client_assertion="+strings.Repeat("a", 8192)), allowed); oerr != nil {
		t.Fatalf("8192-byte client_assertion refused: %v", oerr)
	}
	if _, oerr := ParseForm([]byte("token="+strings.Repeat("t", 512)), allowed); oerr != nil {
		t.Fatalf("512-byte token refused: %v", oerr)
	}

	refusals := map[string][]byte{
		"unknown param":         []byte("grant_type=client_credentials&bogus=1"),
		"duplicate param":       []byte("grant_type=client_credentials&grant_type=client_credentials"),
		"missing equals":        []byte("grant_type"),
		"empty pair trailing":   []byte("grant_type=client_credentials&"),
		"empty pair double":     []byte("grant_type=client_credentials&&client_id=a"),
		"bad percent escape":    []byte("grant_type=%ZZ"),
		"client_assertion 8193": []byte("client_assertion=" + strings.Repeat("a", 8193)),
		"token 513":             []byte("token=" + strings.Repeat("t", 513)),
		"invalid utf8":          []byte("grant_type=%ff"),
		"nul byte":              []byte("grant_type=a%00b"),
		"c0 control newline":    []byte("grant_type=a%0Ab"),
		"c1 control":            []byte("grant_type=a%C2%85b"),
		"bidi override":         []byte("grant_type=a%E2%80%AEb"),
		"line separator":        []byte("grant_type=a%E2%80%A8b"),
	}
	for name, body := range refusals {
		t.Run(name, func(t *testing.T) {
			_, err := ParseForm(body, allowed)
			if err == nil || err.Status != http.StatusBadRequest || err.Code != "invalid_request" {
				t.Fatalf("ParseForm(%s) = %+v, want 400 invalid_request", name, err)
			}
		})
	}
}

func TestOAuth_JSONBody(t *testing.T) {
	type jwk struct {
		Kty string `json:"kty"`
		Crv string `json:"crv"`
		X   string `json:"x"`
	}
	type jwks struct {
		Keys []jwk `json:"keys"`
	}
	type reg struct {
		ClientName string `json:"client_name"`
		Method     string `json:"token_endpoint_auth_method"`
		JWKS       *jwks  `json:"jwks,omitempty"`
	}

	var ok reg
	if err := DecodeBody(context.WithValue(t.Context(), bodyKey{}, []byte(`{"client_name":"agent-1","token_endpoint_auth_method":"client_secret_basic","jwks":{"keys":[{"kty":"OKP","crv":"Ed25519","x":"abc"}]}}`)), &ok); err != nil {
		t.Fatalf("valid JSON: %v", err)
	}
	if ok.ClientName != "agent-1" || ok.Method != "client_secret_basic" || ok.JWKS == nil || len(ok.JWKS.Keys) != 1 || ok.JWKS.Keys[0].Kty != "OKP" {
		t.Fatalf("decoded = %+v", ok)
	}

	if err := DecodeBody(t.Context(), &ok); err == nil {
		t.Error("a request without a checked body was decoded")
	}

	refusals := map[string][]byte{
		"empty":                 nil,
		"null":                  []byte(`null`),
		"array":                 []byte(`[]`),
		"unknown member":        []byte(`{"client_name":"a","redirect_uris":[]}`),
		"duplicate key":         []byte(`{"client_name":"a","client_name":"b"}`),
		"folded duplicate key":  []byte(`{"client_name":"a","Client_Name":"b"}`),
		"uppercase oversized":   []byte(`{"CLIENT_NAME":"` + strings.Repeat("a", 200) + `"}`),
		"unicode folded method": []byte("{\"client_name\":\"a\",\"to\u212aen_endpoint_auth_method\":\"private_key_jwt\"}"),
		"ascii folded method":   []byte(`{"client_name":"a","Token_Endpoint_Auth_Method":"private_key_jwt"}`),
		"jwks uppercase keys":   []byte(`{"client_name":"a","jwks":{"KEYS":[{"kty":"OKP","crv":"Ed25519","x":"abc"}]}}`),
		"jwk uppercase kty":     []byte(`{"client_name":"a","jwks":{"keys":[{"KTY":"OKP","crv":"Ed25519","x":"abc"}]}}`),
		"jwk folded dup kty":    []byte(`{"client_name":"a","jwks":{"keys":[{"kty":"OKP","Kty":"EC","crv":"Ed25519","x":"abc"}]}}`),
		"jwk unknown private d": []byte(`{"client_name":"a","jwks":{"keys":[{"kty":"OKP","crv":"Ed25519","x":"abc","d":"secret"}]}}`),
		"trailing value":        []byte(`{"client_name":"a"}{"client_name":"b"}`),
		"trailing scalar":       []byte(`{"client_name":"a"} 123`),
		"invalid utf8":          []byte("{\"client_name\":\"\xff\"}"),
		"nul char":              []byte(`{"client_name":"a\u0000b"}`),
		"c0 control":            []byte(`{"client_name":"a\nb"}`),
		"bidi override":         []byte(`{"client_name":"a\u202eb"}`),
	}
	for name, body := range refusals {
		t.Run(name, func(t *testing.T) {
			err := checkJSONObject(body, registerJSONSchema)
			if err == nil || err.Status != http.StatusBadRequest || err.Code != "invalid_client_metadata" {
				t.Fatalf("checkJSONObject(%s) = %+v, want 400 invalid_client_metadata", name, err)
			}
		})
	}
}

func TestOAuth_BasicDecoding(t *testing.T) {
	basic := func(userPass string) []string {
		return []string{"Basic " + base64.StdEncoding.EncodeToString([]byte(userPass))}
	}

	// Plain client_id and secret containing ':' and '%3A' (RFC 6749 section 2.3.1).
	p, err := parseAuthorization(basic("agent-1:sec:ret%253Amore%3Aend"))
	if err != nil {
		t.Fatalf("valid Basic with ':' and '%%3A': %v", err)
	}
	if !p.Basic || p.ClientID != "agent-1" || p.Secret.Reveal() != "sec:ret%3Amore:end" {
		t.Fatalf("parsed = (basic=%v, id=%q, secret=%q)", p.Basic, p.ClientID, p.Secret.Reveal())
	}

	// Bearer token.
	pb, err := parseAuthorization([]string{"Bearer amenr_abc123"})
	if err != nil || pb.Basic || pb.Bearer.Reveal() != "amenr_abc123" {
		t.Fatalf("valid Bearer = (%+v, %v)", pb, err)
	}

	// No Authorization header -> zero Presented, nil error.
	p0, err := parseAuthorization(nil)
	if err != nil || p0.Basic || p0.ClientID != "" || p0.Secret.Reveal() != "" || p0.Bearer.Reveal() != "" {
		t.Fatalf("empty Authorization = (%+v, %v)", p0, err)
	}

	refusals := map[string][]string{
		"duplicate headers":  {"Bearer a", "Bearer b"},
		"unknown scheme":     {"Digest foo"},
		"missing space":      {"Basic"},
		"empty token":        {"Basic "},
		"bad base64":         {"Basic !!!"},
		"missing colon":      basic("agent-1"),
		"empty client_id":    basic(":secret"),
		"empty secret":       basic("agent-1:"),
		"client_id with +":   basic("a+b:secret"),
		"client_id 64 bytes": basic(strings.Repeat("a", 64) + ":secret"),
		"client_id control":  basic("agent%0A1:secret"),
		"client_id upper":    basic("Agent1:secret"),
		"bad escape in id":   basic("agent%ZZ:secret"),
		"bad escape in sec":  basic("agent-1:sec%ZZ"),
		"control in secret":  basic("agent-1:sec%0Aret"),
		"oversize secret":    basic("agent-1:" + strings.Repeat("x", 513)),
		"bearer whitespace":  {"Bearer tok en"},
		"bearer control":     {"Bearer tok\x00en"},
	}
	for name, vals := range refusals {
		t.Run(name, func(t *testing.T) {
			_, err := parseAuthorization(vals)
			if err == nil || err.Status != http.StatusUnauthorized || err.Code != "invalid_client" {
				t.Fatalf("parseAuthorization(%s) = %+v, want 401 invalid_client", name, err)
			}
		})
	}
}

func TestRule_api_01_OAuthForms(t *testing.T) {
	// Write produces {"error": "..."} with application/json (Cache-Control: no-store
	// comes from middleware.NoStore in the HTTP chain per api-74).
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/oauth/token", bytes.NewReader([]byte(`{"grant_type":"client_credentials"}`)))
	req.Header.Set("Content-Type", "application/json")
	Write(rec, req, InvalidRequest())
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body["error"] != "invalid_request" || len(body) != 1 {
		t.Fatalf("body = %v, want only error=invalid_request", body)
	}
	if hasExactMediaType("application/json", mediaTypeForm) {
		t.Fatal("application/json accepted as form media type")
	}
	if !hasExactMediaType("application/x-www-form-urlencoded; charset=utf-8", mediaTypeForm) {
		t.Fatal("form with utf-8 charset rejected")
	}
	if hasExactMediaType("application/x-www-form-urlencoded; charset=latin1", mediaTypeForm) {
		t.Fatal("form with non-utf8 charset accepted")
	}
}

func TestOAuth_Unavailable(t *testing.T) {
	for _, cls := range []dialect.Class{dialect.LostConnection, dialect.LockTimeout, dialect.Serialization, dialect.Deadlock, dialect.SessionLimit} {
		err := Unavailable(cls)
		if err == nil || err.Status != http.StatusServiceUnavailable || err.Code != "temporarily_unavailable" {
			t.Fatalf("Unavailable(%v) = %+v, want 503 temporarily_unavailable", cls, err)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/oauth/token", nil)
		Write(rec, req, err)
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("Write(Unavailable(%v)): status=%d ct=%q", cls, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	for _, cls := range []dialect.Class{dialect.Constraint, dialect.UniqueViolation, dialect.Other} {
		if err := Unavailable(cls); err != nil {
			t.Errorf("Unavailable(%v) = %+v, want nil", cls, err)
		}
	}
}

// blockedFor is what Check answers for (clientID, addr).
func blockedFor(a *Attempts, clientID, addr string) (retryAfter time.Duration, blocked bool) {
	if e, ok := errors.AsType[*Error](a.Check(clientID, addr)); ok {
		return e.RetryAfter, true
	}
	return 0, false
}

func TestOAuth_BasicClientIDBound(t *testing.T) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	att := NewAttempts(2, func() time.Time { return now })

	// 64-byte and control-char client_ids are rejected by Basic parsing and
	// collapse to the address-only bucket in Attempts (never creating distinct keys).
	longID := strings.Repeat("a", 64)
	ctrlID := "bad\x00id"
	if k := attemptKey(longID, "192.0.2.1"); k != "a:192.0.2.1" {
		t.Fatalf("attemptKey(64-byte) = %q, want address-only", k)
	}
	if k := attemptKey(ctrlID, "192.0.2.1"); k != "a:192.0.2.1" {
		t.Fatalf("attemptKey(control) = %q, want address-only", k)
	}
	att.Fail(longID, "192.0.2.1")
	att.Fail(ctrlID, "192.0.2.1")
	if _, blocked := blockedFor(att, longID, "192.0.2.1"); !blocked {
		t.Fatal("expected address-only bucket to block after 2 invalid-id failures")
	}
}

func TestRule_api_32_FailedAttempts(t *testing.T) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	att := NewAttempts(3, func() time.Time { return now })

	// Repeated checks without failures never block.
	for range 10 {
		if _, blocked := blockedFor(att, "agent-1", "192.0.2.10"); blocked {
			t.Fatal("Blocked returned true without any failure")
		}
	}

	// 3 failures exhaust the bucket for (agent-1, 192.0.2.10).
	for range 3 {
		att.Fail("agent-1", "192.0.2.10")
	}
	retryAfter, blocked := blockedFor(att, "agent-1", "192.0.2.10")
	if !blocked || retryAfter < time.Second {
		t.Fatalf("after 3 failures: blocked=%v retryAfter=%v, want true >=1s", blocked, retryAfter)
	}
	// Another source address for the same client_id is NOT blocked (no bucket per client_id alone).
	if _, b := blockedFor(att, "agent-1", "192.0.2.11"); b {
		t.Fatal("different source address blocked for same client_id")
	}
	// Another client_id from the same address has its own key.
	if _, b := blockedFor(att, "agent-2", "192.0.2.10"); b {
		t.Fatal("different client_id blocked from same address")
	}
	// Refill after 21s restores >= 1 token (rate = 3/60 = 0.05/s -> 20s per token).
	now = now.Add(21 * time.Second)
	if _, b := blockedFor(att, "agent-1", "192.0.2.10"); b {
		t.Fatal("still blocked after refill window")
	}
}

func TestOAuth_CredentialsNeverLogged(t *testing.T) {
	const basicSentinel = "BASIC_SECRET_SENTINEL_999"  //nolint:gosec // test sentinel value, not a real secret
	const bearerSentinel = "BEARER_TOKEN_SENTINEL_888" //nolint:gosec // test sentinel value, not a real secret

	p1, err := parseAuthorization([]string{"Basic " + base64.StdEncoding.EncodeToString([]byte("agent-1:"+basicSentinel))})
	if err != nil {
		t.Fatalf("parse Basic: %v", err)
	}
	p2, err := parseAuthorization([]string{"Bearer " + bearerSentinel})
	if err != nil {
		t.Fatalf("parse Bearer: %v", err)
	}
	for name, formatted := range map[string]string{
		"basic %v":   fmt.Sprintf("%v", p1),
		"basic %+v":  fmt.Sprintf("%+v", p1),
		"bearer %v":  fmt.Sprintf("%v", p2),
		"bearer %+v": fmt.Sprintf("%+v", p2),
	} {
		if strings.Contains(formatted, basicSentinel) || strings.Contains(formatted, bearerSentinel) {
			t.Fatalf("%s leaked secret: %s", name, formatted)
		}
	}
}

func TestRevokeNoopAndStoreError(t *testing.T) {
	if !IsRevokeNoop(RevokeNoop()) {
		t.Fatal("IsRevokeNoop(RevokeNoop()) = false, want true")
	}
	if IsRevokeNoop(errors.New("other")) || IsRevokeNoop(nil) {
		t.Fatal("IsRevokeNoop matched non-noop error")
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	if got := StoreError(t.Context(), nil, log, "revoke_token", nil); got != nil {
		t.Fatalf("StoreError(nil) = %v, want nil", got)
	}
	for _, err := range []error{context.Canceled, context.DeadlineExceeded} {
		oerr := StoreError(t.Context(), nil, log, "revoke_token", err)
		if oerr == nil || oerr.Status != http.StatusServiceUnavailable || oerr.Code != "temporarily_unavailable" {
			t.Fatalf("StoreError(%v) = %+v, want 503 temporarily_unavailable", err, oerr)
		}
		if !strings.Contains(buf.String(), `"operation":"revoke_token","error_class":"LostConnection"`) {
			t.Fatalf("the 503 logged no class: %s", buf.String())
		}
		buf.Reset()
	}
	plain := errors.New("plain non-retryable error")
	if got := StoreError(t.Context(), nil, log, "revoke_token", plain); got != nil {
		t.Fatalf("StoreError(plain) = %+v, want nil", got)
	}
	// The client left: its call failed because of that, on either engine.
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for _, err := range []error{context.Canceled, &network.OracleError{ErrCode: 1013}} {
		if got := StoreError(gone, nil, log, "revoke_token", err); got == nil || got.Status != http.StatusServiceUnavailable {
			t.Fatalf("client gone: StoreError(%v) = %+v, want 503", err, got)
		}
	}
	if buf.Len() != 0 {
		t.Fatalf("unexpected logs: %s", buf.String())
	}
	rec := httptest.NewRecorder()
	Write(rec, httptest.NewRequestWithContext(gone, http.MethodPost, "/oauth/revoke", nil), Unavailable(dialect.LostConnection))
	if rec.Code != 499 || rec.Body.Len() != 0 {
		t.Fatalf("client gone: %d %s, want 499 and no body", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	Write(rec, httptest.NewRequestWithContext(gone, http.MethodPost, "/oauth/revoke", nil),
		StoreError(gone, nil, nil, "revoke_token", store.ErrCommitUnknown))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("client gone, commit unknown: %d, want 503", rec.Code)
	}
}
