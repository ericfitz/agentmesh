package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func checkOAuthError(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d %s, want %d", rec.Code, rec.Body.String(), wantStatus)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json (never problem+json)", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("body not JSON: %v (%q)", err, rec.Body.String())
	}
	if m["error"] != wantCode {
		t.Errorf("error = %v, want %q (body=%s)", m["error"], wantCode, rec.Body.String())
	}
	if _, hasProblemCode := m["code"]; hasProblemCode {
		t.Errorf("body looks like a problem document: %s", rec.Body.String())
	}
}

func oauthReq(t *testing.T, method, target, contentType, body string) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	r.Host = "127.0.0.1:8420"
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	return r
}

// TestOAuth_Decode exercises oauth.Decode in the real HTTP chain over the stub
// for all four OAuth endpoints (Task A.4).
func TestOAuth_Decode(t *testing.T) {
	// 1. Cross-media-type refusals: registerClient/updateClient refuse text/plain
	// and form; issueToken/revokeToken refuse application/json and text/plain;
	// stub is never called.
	for _, tc := range []struct {
		id, method, path, ct, body string
	}{
		{"registerClient", http.MethodPost, "/oauth/register", "text/plain", `{"client_name":"a"}`},
		{"registerClient", http.MethodPost, "/oauth/register", "application/x-www-form-urlencoded", "client_name=a"},
		{"updateClient", http.MethodPut, "/oauth/register/pai", "text/plain", `{}`},
		{"updateClient", http.MethodPut, "/oauth/register/pai", "application/x-www-form-urlencoded", "client_name=pai"},
		{"issueToken", http.MethodPost, "/oauth/token", "application/json", `{"grant_type":"client_credentials"}`},
		{"issueToken", http.MethodPost, "/oauth/token", "text/plain", "grant_type=client_credentials"},
		{"revokeToken", http.MethodPost, "/oauth/revoke", "application/json", `{"token":"amtok_x"}`},
		{"revokeToken", http.MethodPost, "/oauth/revoke", "text/plain", "token=amtok_x"},
	} {
		t.Run("media/"+tc.id+"/"+tc.ct, func(t *testing.T) {
			ts := newTestServer(t, withOAuth)
			rec := ts.ServeDirect(oauthReq(t, tc.method, tc.path, tc.ct, tc.body))
			checkOAuthError(t, rec, http.StatusBadRequest, "invalid_request")
			if n := len(ts.Stub.CallsOf(tc.id)); n != 0 {
				t.Fatalf("stub %s was called %d times on bad Content-Type", tc.id, n)
			}
		})
	}

	// 1b. Duplicate Content-Type headers are refused even when the first value matches.
	for _, tc := range []struct {
		name, id, method, path, body string
		cts                          []string
	}{
		{"register duplicate json", "registerClient", http.MethodPost, "/oauth/register", `{"client_name":"a"}`, []string{"application/json", "application/json"}},
		{"register json plus plain", "registerClient", http.MethodPost, "/oauth/register", `{"client_name":"a"}`, []string{"application/json", "text/plain"}},
		{"token duplicate form", "issueToken", http.MethodPost, "/oauth/token", "grant_type=client_credentials", []string{"application/x-www-form-urlencoded", "application/x-www-form-urlencoded"}},
		{"token form plus json", "issueToken", http.MethodPost, "/oauth/token", "grant_type=client_credentials", []string{"application/x-www-form-urlencoded", "application/json"}},
	} {
		t.Run("dup_ct/"+tc.name, func(t *testing.T) {
			ts := newTestServer(t, withOAuth)
			r := oauthReq(t, tc.method, tc.path, "", tc.body)
			for _, ct := range tc.cts {
				r.Header.Add("Content-Type", ct)
			}
			rec := ts.ServeDirect(r)
			checkOAuthError(t, rec, http.StatusBadRequest, "invalid_request")
			if n := len(ts.Stub.CallsOf(tc.id)); n != 0 {
				t.Fatalf("stub %s was called %d times on duplicate Content-Type", tc.id, n)
			}
		})
	}

	// 2. Form strictness: duplicate param, unknown param, and grant_type in query string refused.
	for _, tc := range []struct {
		name, id, path, body string
	}{
		{"duplicate grant_type", "issueToken", "/oauth/token", "grant_type=client_credentials&grant_type=client_credentials"},
		{"unknown param on token", "issueToken", "/oauth/token", "grant_type=client_credentials&extra=1"},
		{"grant_type in query only", "issueToken", "/oauth/token?grant_type=client_credentials", ""},
		{"duplicate token on revoke", "revokeToken", "/oauth/revoke", "token=a&token=b"},
		{"unknown param on revoke", "revokeToken", "/oauth/revoke", "token=a&bogus=1"},
		{"query on revoke", "revokeToken", "/oauth/revoke?token=a", ""},
	} {
		t.Run("form/"+tc.name, func(t *testing.T) {
			ts := newTestServer(t, withOAuth)
			rec := ts.ServeDirect(oauthReq(t, http.MethodPost, tc.path, "application/x-www-form-urlencoded", tc.body))
			checkOAuthError(t, rec, http.StatusBadRequest, "invalid_request")
			if n := len(ts.Stub.CallsOf(tc.id)); n != 0 {
				t.Fatalf("stub %s was called %d times", tc.id, n)
			}
		})
	}

	// 3. JSON strictness: duplicate/folded-duplicate members, case variants, unknown members
	// (including nested jwks/keys), and trailing values are invalid_client_metadata.
	for _, tc := range []struct {
		name, id, method, path, body string
	}{
		{"register duplicate member", "registerClient", http.MethodPost, "/oauth/register", `{"client_name":"a","client_name":"b"}`},
		{"register folded duplicate client_name", "registerClient", http.MethodPost, "/oauth/register", `{"client_name":"a","Client_Name":"b"}`},
		{"register uppercase CLIENT_NAME 200B", "registerClient", http.MethodPost, "/oauth/register", `{"CLIENT_NAME":"` + strings.Repeat("a", 200) + `"}`},
		{"register unicode folded auth method", "registerClient", http.MethodPost, "/oauth/register", "{\"client_name\":\"a\",\"to\u212aen_endpoint_auth_method\":\"private_key_jwt\"}"},
		{"register ascii folded auth method", "registerClient", http.MethodPost, "/oauth/register", `{"client_name":"a","Token_Endpoint_Auth_Method":"private_key_jwt"}`},
		{"register unknown member", "registerClient", http.MethodPost, "/oauth/register", `{"client_name":"a","bogus":1}`},
		{"register unknown client_id", "registerClient", http.MethodPost, "/oauth/register", `{"client_name":"a","client_id":"a"}`},
		{"register jwks uppercase KEYS", "registerClient", http.MethodPost, "/oauth/register", `{"client_name":"a","jwks":{"KEYS":[{"kty":"OKP","crv":"Ed25519","x":"abc"}]}}`},
		{"register jwk uppercase KTY", "registerClient", http.MethodPost, "/oauth/register", `{"client_name":"a","jwks":{"keys":[{"KTY":"OKP","crv":"Ed25519","x":"abc"}]}}`},
		{"register jwk folded dup kty", "registerClient", http.MethodPost, "/oauth/register", `{"client_name":"a","jwks":{"keys":[{"kty":"OKP","Kty":"EC","crv":"Ed25519","x":"abc"}]}}`},
		{"register jwk unknown private d", "registerClient", http.MethodPost, "/oauth/register", `{"client_name":"a","jwks":{"keys":[{"kty":"OKP","crv":"Ed25519","x":"abc","d":"secret"}]}}`},
		{"register trailing value", "registerClient", http.MethodPost, "/oauth/register", `{"client_name":"a"}{}`},
		{"update duplicate member", "updateClient", http.MethodPut, "/oauth/register/pai", `{"client_name":"a","client_name":"b"}`},
		{"update folded duplicate client_id", "updateClient", http.MethodPut, "/oauth/register/pai", `{"client_id":"pai","Client_Id":"other"}`},
		{"update uppercase CLIENT_ID 200B", "updateClient", http.MethodPut, "/oauth/register/pai", `{"CLIENT_ID":"` + strings.Repeat("a", 200) + `"}`},
		{"update unicode folded auth method", "updateClient", http.MethodPut, "/oauth/register/pai", "{\"client_id\":\"pai\",\"to\u212aen_endpoint_auth_method\":\"private_key_jwt\"}"},
		{"update jwk uppercase ALG", "updateClient", http.MethodPut, "/oauth/register/pai", `{"client_id":"pai","jwks":{"keys":[{"kty":"OKP","crv":"Ed25519","ALG":"EdDSA","x":"abc"}]}}`},
		{"update trailing value", "updateClient", http.MethodPut, "/oauth/register/pai", `{} 123`},
	} {
		t.Run("json/"+tc.name, func(t *testing.T) {
			ts := newTestServer(t, withOAuth)
			rec := ts.ServeDirect(oauthReq(t, tc.method, tc.path, "application/json", tc.body))
			checkOAuthError(t, rec, http.StatusBadRequest, "invalid_client_metadata")
			if n := len(ts.Stub.CallsOf(tc.id)); n != 0 {
				t.Fatalf("stub %s was called %d times", tc.id, n)
			}
		})
	}

	// 4. Bind failure forced in the generated strict layer (valid JSON object, wrong field type
	// for generated struct) is answered as OAuth JSON invalid_request, never problem+json.
	t.Run("generated_bind_failure_is_oauth_json", func(t *testing.T) {
		ts := newTestServer(t, withOAuth)
		rec := ts.ServeDirect(oauthReq(t, http.MethodPost, "/oauth/register", "application/json", `{"client_name":123}`))
		checkOAuthError(t, rec, http.StatusBadRequest, "invalid_request")
		if n := len(ts.Stub.CallsOf("registerClient")); n != 0 {
			t.Fatalf("stub registerClient called %d times on bind error", n)
		}
	})

	// 5. Valid requests reach the stub with readable bodies and Cache-Control: no-store on 200/201.
	for _, tc := range []struct {
		name, id, method, path, ct, body string
		wantStatus                       int
	}{
		{"registerClient", "registerClient", http.MethodPost, "/oauth/register", "application/json", `{"client_name":"pai"}`, http.StatusCreated},
		{"registerClient_jwks", "registerClient", http.MethodPost, "/oauth/register", "application/json", `{"client_name":"pai","token_endpoint_auth_method":"private_key_jwt","jwks":{"keys":[{"kty":"OKP","crv":"Ed25519","alg":"EdDSA","kid":"k1","x":"11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo"}]}}`, http.StatusCreated},
		{"updateClient", "updateClient", http.MethodPut, "/oauth/register/pai", "application/json", `{"client_id":"pai","client_name":"pai"}`, http.StatusOK},
		{"issueToken", "issueToken", http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", "grant_type=client_credentials", http.StatusOK},
		{"revokeToken", "revokeToken", http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded", "token=amtok_abc", http.StatusOK},
	} {
		t.Run("ok/"+tc.name, func(t *testing.T) {
			ts := newTestServer(t, withOAuth)
			rec := ts.ServeDirect(oauthReq(t, tc.method, tc.path, tc.ct, tc.body))
			if rec.Code != tc.wantStatus {
				t.Fatalf("%s: status = %d %s, want %d", tc.id, rec.Code, rec.Body.String(), tc.wantStatus)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Errorf("%s: Cache-Control = %q, want no-store", tc.id, cc)
			}
			if n := len(ts.Stub.CallsOf(tc.id)); n != 1 {
				t.Fatalf("%s: stub calls = %d, want 1", tc.id, n)
			}
		})
	}
}

// TestRule_api_08_OAuthByteBounds verifies per-field byte bounds on OAuth forms
// and registration JSON (client_assertion 8193B, token 513B, multibyte UTF-8
// client_name <= 63 runes but > 63 bytes).
func TestRule_api_08_OAuthByteBounds(t *testing.T) {
	ts := newTestServer(t, withOAuth)

	t.Run("client_assertion_8193_bytes", func(t *testing.T) {
		body := "grant_type=client_credentials&client_assertion=" + strings.Repeat("a", 8193)
		rec := ts.ServeDirect(oauthReq(t, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", body))
		checkOAuthError(t, rec, http.StatusBadRequest, "invalid_request")
		if len(ts.Stub.CallsOf("issueToken")) != 0 {
			t.Fatal("oversized client_assertion reached stub")
		}
	})

	t.Run("token_513_bytes", func(t *testing.T) {
		body := "token=" + strings.Repeat("t", 513)
		rec := ts.ServeDirect(oauthReq(t, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded", body))
		checkOAuthError(t, rec, http.StatusBadRequest, "invalid_request")
		if len(ts.Stub.CallsOf("revokeToken")) != 0 {
			t.Fatal("oversized token reached stub")
		}
	})

	t.Run("client_name_multibyte_over_63_bytes", func(t *testing.T) {
		// 32 runes of 'é' (2 UTF-8 bytes each) = 32 chars (<= 63) but 64 bytes (> 63).
		cn := strings.Repeat("é", 32)
		if len(cn) != 64 {
			t.Fatalf("len(cn) = %d, want 64", len(cn))
		}
		raw, _ := json.Marshal(map[string]string{"client_name": cn})
		rec := ts.ServeDirect(oauthReq(t, http.MethodPost, "/oauth/register", "application/json", string(raw)))
		checkOAuthError(t, rec, http.StatusBadRequest, "invalid_client_metadata")
		if len(ts.Stub.CallsOf("registerClient")) != 0 {
			t.Fatal("multibyte >63B client_name reached stub")
		}
	})
}

// TestRule_api_50_OAuth verifies all four OAuth endpoints refuse Idempotency-Key
// with 400 invalid_request without invoking the handler.
func TestRule_api_50_OAuth(t *testing.T) {
	ts := newTestServer(t, withOAuth)
	for _, e := range oauthEndpoints {
		t.Run(e.id, func(t *testing.T) {
			var body string
			if e.isForm {
				body = "grant_type=client_credentials"
				if e.id == "revokeToken" {
					body = "token=amtok_abc"
				}
			} else {
				body = `{"client_name":"pai"}`
			}
			r := oauthReq(t, e.method, e.path, e.contentType, body)
			r.Header.Set("Idempotency-Key", "7d2c1f8e-0b1a-4f6c-9a64-2f5e9c1d3b77")
			rec := ts.ServeDirect(r)
			checkOAuthError(t, rec, http.StatusBadRequest, "invalid_request")
			if n := len(ts.Stub.CallsOf(e.id)); n != 0 {
				t.Fatalf("%s: stub called %d times with Idempotency-Key", e.id, n)
			}
		})
	}
}
