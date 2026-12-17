//go:build apitest

package identity_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/oauth"
)

// TestRule_identity_28_AssertionPattern pins ADR 0005 Decision 36 through the
// real chain: a client_assertion with a character outside [A-Za-z0-9._-] is
// 400 invalid_request with Cache-Control: no-store before any client lookup,
// whether or not the client exists; an empty client_assertion and a wrong
// client_assertion_type stay invalid_client. The revoke form is covered at the
// decoder (internal/httpserver) because revokeToken is not implemented yet.
func TestRule_identity_28_AssertionPattern(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 200
	})
	edK := genAPIEdKey(t, "ed-1")
	seedJWTAgentWithKeys(t, in, "pat-jwt", []credential.JWK{edK.jwk})
	dbNow, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	validTok := signAPIEd(`{"alg":"EdDSA","kid":"ed-1"}`, mustMarshalAPI(t, map[string]any{
		"iss": "pat-jwt", "sub": "pat-jwt", "aud": in.URL,
		"iat": dbNow.Unix(), "exp": dbNow.Add(2 * time.Minute).Unix(), "jti": "pat-jti",
	}), edK.priv)

	post := func(clientID, assertType, assertionEncoded string) (int, http.Header, string) {
		body := "grant_type=client_credentials&client_id=" + url.QueryEscape(clientID) +
			"&client_assertion_type=" + url.QueryEscape(assertType) + "&client_assertion=" + assertionEncoded
		st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", body)
		return st, hdr, string(raw)
	}

	// An otherwise valid signed assertion with one extra out-of-pattern
	// character, percent-encoded (a raw '+' decodes to a space).
	for name, enc := range map[string]string{
		"percent plus": "%2B", "percent equals": "%3D", "percent tilde": "%7E",
		"percent space": "%20", "raw plus": "+",
	} {
		for _, clientID := range []string{"pat-jwt", "no-such-client"} {
			t.Run(name+"/"+clientID, func(t *testing.T) {
				st, hdr, raw := post(clientID, oauth.AssertionTypeJWTBearer, validTok+enc)
				if st != http.StatusBadRequest || hdr.Get("Cache-Control") != "no-store" || !strings.Contains(raw, `"invalid_request"`) {
					// Never print the body: an unexpected success would carry a token.
					t.Fatalf("status %d, body names invalid_request: %t, Cache-Control %q; want 400 invalid_request with no-store",
						st, strings.Contains(raw, `"invalid_request"`), hdr.Get("Cache-Control"))
				}
			})
		}
	}

	// Unchanged by Decision 36: an empty client_assertion and a wrong
	// client_assertion_type are invalid_client.
	for name, tc := range map[string]struct{ assertType, assertion string }{
		"empty assertion":      {oauth.AssertionTypeJWTBearer, ""},
		"wrong type in form":   {"urn:example:wrong", validTok},
		"empty and wrong type": {"urn:example:wrong", ""},
	} {
		t.Run(name, func(t *testing.T) {
			st, _, raw := post("pat-jwt", tc.assertType, tc.assertion)
			if st != http.StatusUnauthorized || !strings.Contains(raw, `"invalid_client"`) {
				t.Fatalf("status %d, body names invalid_client: %t; want 401 invalid_client", st, strings.Contains(raw, `"invalid_client"`))
			}
		})
	}
}
