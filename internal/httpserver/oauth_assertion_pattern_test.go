package httpserver

import (
	"net/http"
	"strings"
	"testing"
)

// TestRule_identity_28_AssertionPatternDecode pins ADR 0005 Decision 36 at the
// form decoder, on both OAuth forms that carry a client_assertion: a character
// outside [A-Za-z0-9._-] is 400 invalid_request before the handler runs, and an
// empty value keeps the behavior it had before the pattern check.
func TestRule_identity_28_AssertionPatternDecode(t *testing.T) {
	const valid = "eyJhbGciOiJFZERTQSJ9.eyJpc3MiOiJvIn0.c2ln_-"
	forms := []struct {
		id, path, prefix string
	}{
		{"issueToken", "/oauth/token", "grant_type=client_credentials&client_id=orchestrator&client_assertion="},
		{"revokeToken", "/oauth/revoke", "token=amtok_x&client_id=orchestrator&client_assertion="},
	}
	bad := []struct{ name, enc string }{
		{"percent plus", "%2B"},
		{"percent equals", "%3D"},
		{"percent tilde", "%7E"},
		{"percent space", "%20"},
		{"raw plus decodes to space", "+"},
		{"slash", "%2F"},
		{"colon", "%3A"},
		{"multibyte letter", "%C3%A9"},
		{"percent encoded dot-dash is fine", "%2E%2D"},
	}
	for _, f := range forms {
		for _, b := range bad {
			t.Run(f.id+"/"+b.name, func(t *testing.T) {
				ts := newTestServer(t, withOAuth)
				rec := ts.ServeDirect(oauthReq(t, http.MethodPost, f.path, "application/x-www-form-urlencoded", f.prefix+valid+b.enc+"abc"))
				if strings.HasPrefix(b.name, "percent encoded dot-dash") {
					if rec.Code != http.StatusOK || len(ts.Stub.CallsOf(f.id)) != 1 {
						t.Fatalf("in-pattern escapes refused: %d %s", rec.Code, rec.Body.String())
					}
					return
				}
				checkOAuthError(t, rec, http.StatusBadRequest, "invalid_request")
				if n := len(ts.Stub.CallsOf(f.id)); n != 0 {
					t.Fatalf("stub %s was called %d times on an out-of-pattern client_assertion", f.id, n)
				}
			})
		}
		t.Run(f.id+"/every in-pattern byte passes", func(t *testing.T) {
			ts := newTestServer(t, withOAuth)
			all := "abcxyzABCXYZ0189._-"
			rec := ts.ServeDirect(oauthReq(t, http.MethodPost, f.path, "application/x-www-form-urlencoded", f.prefix+all))
			if rec.Code != http.StatusOK || len(ts.Stub.CallsOf(f.id)) != 1 {
				t.Fatalf("in-pattern value refused: %d %s", rec.Code, rec.Body.String())
			}
		})
		// Eric's ruling (issue #122) names only out-of-pattern characters: an
		// empty client_assertion is not changed by it and still reaches the
		// handler, which answers invalid_client for the token form.
		t.Run(f.id+"/empty value is not refused by the decoder", func(t *testing.T) {
			ts := newTestServer(t, withOAuth)
			rec := ts.ServeDirect(oauthReq(t, http.MethodPost, f.path, "application/x-www-form-urlencoded", f.prefix))
			if rec.Code != http.StatusOK || len(ts.Stub.CallsOf(f.id)) != 1 {
				t.Fatalf("empty client_assertion: %d %s (stub calls %d), want it to reach the handler", rec.Code, rec.Body.String(), len(ts.Stub.CallsOf(f.id)))
			}
		})
	}
}
