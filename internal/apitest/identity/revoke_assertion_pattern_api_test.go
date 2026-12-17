//go:build apitest

package identity_test

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/oauth"
)

// TestRule_identity_28_RevokeAssertionPattern pins ADR 0005 Decision 36 on the
// real POST /oauth/revoke chain: a client_assertion containing a character
// outside [A-Za-z0-9._-] is refused with 400 invalid_request and
// Cache-Control: no-store before any client lookup (for both registered and
// unknown clients), without revoking the presented server token; an empty
// client_assertion and a wrong client_assertion_type keep 401 invalid_client.
func TestRule_identity_28_RevokeAssertionPattern(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 200
	})
	edK := genAPIEdKey(t, "ed-1")
	seedJWTAgentWithKeys(t, in, "rev-pat-jwt", []credential.JWK{edK.jwk})
	tokOwner := registerSecretAgent(t, in, "rev-pat-tok")
	liveTok := issueBasicToken(t, in, tokOwner.ClientID, tokOwner.ClientSecret)

	dbNow, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	validTok := signAPIEd(`{"alg":"EdDSA","kid":"ed-1"}`, mustMarshalAPI(t, map[string]any{
		"iss": "rev-pat-jwt", "sub": "rev-pat-jwt", "aud": in.URL,
		"iat": dbNow.Unix(), "exp": dbNow.Add(2 * time.Minute).Unix(), "jti": "rev-pat-jti",
	}), edK.priv)

	post := func(clientID, assertType, assertionEncoded string) (int, http.Header, []byte) {
		body := "token=" + url.QueryEscape(liveTok) +
			"&client_id=" + url.QueryEscape(clientID) +
			"&client_assertion_type=" + url.QueryEscape(assertType) +
			"&client_assertion=" + assertionEncoded
		return clientRawReq(t, in, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded", body)
	}

	// Out-of-pattern characters (including percent-encoded '+') must answer
	// 400 invalid_request with Cache-Control: no-store for both registered and
	// unknown clients before any client lookup.
	for name, enc := range map[string]string{
		"percent plus":   "%2B",
		"percent equals": "%3D",
		"percent tilde":  "%7E",
		"percent space":  "%20",
		"raw plus":       "+",
	} {
		for _, clientID := range []string{"rev-pat-jwt", "no-such-client"} {
			t.Run(name+"/"+clientID, func(t *testing.T) {
				st, hdr, raw := post(clientID, oauth.AssertionTypeJWTBearer, validTok+enc)
				if st != http.StatusBadRequest || hdr.Get("Cache-Control") != "no-store" || safeErrCode(raw) != "invalid_request" {
					t.Fatalf("status=%d cc=%q code=%q, want 400 no-store invalid_request",
						st, hdr.Get("Cache-Control"), safeErrCode(raw))
				}
			})
		}
	}

	// Unchanged by Decision 36: an empty client_assertion and a wrong
	// client_assertion_type stay 401 invalid_client with Cache-Control: no-store.
	for name, tc := range map[string]struct{ assertType, assertion string }{
		"empty assertion":      {oauth.AssertionTypeJWTBearer, ""},
		"wrong type in form":   {"urn:example:wrong", validTok},
		"empty and wrong type": {"urn:example:wrong", ""},
	} {
		t.Run(name, func(t *testing.T) {
			st, hdr, raw := post("rev-pat-jwt", tc.assertType, tc.assertion)
			if st != http.StatusUnauthorized || hdr.Get("Cache-Control") != "no-store" || safeErrCode(raw) != "invalid_client" {
				t.Fatalf("status=%d cc=%q code=%q, want 401 no-store invalid_client",
					st, hdr.Get("Cache-Control"), safeErrCode(raw))
			}
		})
	}

	// None of the refused revocations revoked the live server token.
	if st, _, _ := clientRawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+liveTok); st != http.StatusOK {
		t.Fatalf("whoami after refused revocations = %d, want 200", st)
	}
}
