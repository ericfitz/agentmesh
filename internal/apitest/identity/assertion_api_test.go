//go:build apitest

package identity_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/oauth"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/identities"
)

type apiEdKey struct {
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
	jwk  credential.JWK
}

type apiECKey struct {
	pub  *ecdsa.PublicKey
	priv *ecdsa.PrivateKey
	jwk  credential.JWK
}

func genAPIEdKey(t *testing.T, kid string) apiEdKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return apiEdKey{
		pub:  pub,
		priv: priv,
		jwk: credential.JWK{
			Kty: "OKP",
			Crv: "Ed25519",
			Alg: "EdDSA",
			Kid: kid,
			X:   base64.RawURLEncoding.EncodeToString(pub),
		},
	}
}

func genAPIECKey(t *testing.T, kid string) apiECKey {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	xBuf := make([]byte, 32)
	yBuf := make([]byte, 32)
	priv.X.FillBytes(xBuf)
	priv.Y.FillBytes(yBuf)
	return apiECKey{
		pub:  &priv.PublicKey,
		priv: priv,
		jwk: credential.JWK{
			Kty: "EC",
			Crv: "P-256",
			Alg: "ES256",
			Kid: kid,
			X:   base64.RawURLEncoding.EncodeToString(xBuf),
			Y:   base64.RawURLEncoding.EncodeToString(yBuf),
		},
	}
}

func signAPIEd(hdrJSON, payJSON string, priv ed25519.PrivateKey) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(hdrJSON))
	p := base64.RawURLEncoding.EncodeToString([]byte(payJSON))
	in := h + "." + p
	sig := ed25519.Sign(priv, []byte(in))
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func signAPIEC(t *testing.T, hdrJSON, payJSON string, priv *ecdsa.PrivateKey) string {
	t.Helper()
	h := base64.RawURLEncoding.EncodeToString([]byte(hdrJSON))
	p := base64.RawURLEncoding.EncodeToString([]byte(payJSON))
	in := h + "." + p
	sum := sha256.Sum256([]byte(in))
	r, s, err := ecdsa.Sign(rand.Reader, priv, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func seedJWTAgentWithKeys(t *testing.T, in *apitest.Instance, name string, keys []credential.JWK) int64 {
	t.Helper()
	ch := channels.NewStore(in.Store)
	del := storedelivery.NewStore(in.Store, ch, storedelivery.Options{Inboxes: true})
	ids := identities.NewStore(in.Store, identities.Seams{Inbox: del})
	var id int64
	if err := in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		created, err := ids.CreateAgent(t.Context(), tx, identities.NewAgent{
			Name:     name,
			Method:   "private_key_jwt",
			Keys:     keys,
			RegToken: true,
		})
		if err != nil {
			return err
		}
		id = created.View.ID()
		return nil
	}); err != nil {
		t.Fatalf("seedJWTAgentWithKeys(%s): %v", name, err)
	}
	return id
}

func assertionForm(clientID, assertType, assertion string) string {
	v := url.Values{}
	v.Set("grant_type", "client_credentials")
	if clientID != "" {
		v.Set("client_id", clientID)
	}
	if assertType != "" {
		v.Set("client_assertion_type", assertType)
	}
	if assertion != "" {
		v.Set("client_assertion", assertion)
	}
	return v.Encode()
}

func mustMarshalAPI(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRule_identity_28_Accepts(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	issuer := in.URL
	tokenEP := issuer + "/oauth/token"

	edK := genAPIEdKey(t, "ed-1")
	ecK := genAPIECKey(t, "ec-1")
	seedJWTAgentWithKeys(t, in, "jwt-ed", []credential.JWK{edK.jwk})
	seedJWTAgentWithKeys(t, in, "jwt-ec", []credential.JWK{ecK.jwk})

	dbNow, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		clientID string
		wantName string
		tok      string
	}{
		{
			name:     "ed25519 issuer aud",
			clientID: "jwt-ed",
			wantName: "jwt-ed",
			tok: signAPIEd(`{"alg":"EdDSA","kid":"ed-1"}`, mustMarshalAPI(t, map[string]any{
				"iss": "jwt-ed", "sub": "jwt-ed", "aud": issuer,
				"iat": dbNow.Unix(), "exp": dbNow.Add(2 * time.Minute).Unix(), "jti": "acc-1",
			}), edK.priv),
		},
		{
			name:     "p256 token endpoint aud",
			clientID: "jwt-ec",
			wantName: "jwt-ec",
			tok: signAPIEC(t, `{"alg":"ES256","kid":"ec-1"}`, mustMarshalAPI(t, map[string]any{
				"iss": "jwt-ec", "sub": "jwt-ec", "aud": tokenEP,
				"iat": dbNow.Unix(), "exp": dbNow.Add(2 * time.Minute).Unix(), "jti": "acc-2",
			}), ecK.priv),
		},
		{
			name:     "single-element aud array and nbf 59s ahead",
			clientID: "jwt-ed",
			wantName: "jwt-ed",
			tok: signAPIEd(`{"alg":"EdDSA"}`, mustMarshalAPI(t, map[string]any{
				"iss": "jwt-ed", "sub": "jwt-ed", "aud": []string{tokenEP},
				"iat": dbNow.Unix(), "nbf": dbNow.Add(59 * time.Second).Unix(),
				"exp": dbNow.Add(2 * time.Minute).Unix(), "jti": "acc-3",
			}), edK.priv),
		},
		{
			name:     "iat 59s ahead",
			clientID: "jwt-ed",
			wantName: "jwt-ed",
			tok: signAPIEd(`{"alg":"EdDSA","kid":"ed-1"}`, mustMarshalAPI(t, map[string]any{
				"iss": "jwt-ed", "sub": "jwt-ed", "aud": issuer,
				"iat": dbNow.Add(59 * time.Second).Unix(),
				"exp": dbNow.Add(3 * time.Minute).Unix(), "jti": "acc-4",
			}), edK.priv),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := assertionForm(tc.clientID, oauth.AssertionTypeJWTBearer, tc.tok)
			st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", body)
			if st != http.StatusOK {
				t.Fatalf("status = %d (%s), want 200", st, safeErrCode(raw))
			}
			if hdr.Get("Cache-Control") != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", hdr.Get("Cache-Control"))
			}
			var tok tokenResp
			decodeJSON(t, raw, &tok, "token")
			if !strings.HasPrefix(tok.AccessToken, "amtok_") {
				t.Fatalf("access_token missing amtok_ prefix (len=%d)", len(tok.AccessToken))
			}
			// Verify whoami accepts the issued token.
			st, _, raw = rawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tok.AccessToken)
			if st != http.StatusOK || !strings.Contains(string(raw), `"`+tc.wantName+`"`) {
				t.Fatalf("whoami: %d (%s)", st, safeErrCode(raw))
			}
		})
	}
}

func TestRule_identity_28_Refusals(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 200
	})
	issuer := in.URL
	edK := genAPIEdKey(t, "ed-1")
	ecK := genAPIECKey(t, "ec-1")
	otherEd := genAPIEdKey(t, "ed-1")
	seedJWTAgentWithKeys(t, in, "ref-jwt", []credential.JWK{edK.jwk, ecK.jwk})
	// ref-jwt-b also holds ref-jwt's ed-1 key, so only the iss rule can
	// refuse ref-jwt's assertion under its client_id; bK is b's alone.
	bK := genAPIEdKey(t, "ed-b")
	seedJWTAgentWithKeys(t, in, "ref-jwt-b", []credential.JWK{edK.jwk, bK.jwk})
	_, sec := seedSecretAgent(t, in, "ref-sec")

	// Baseline: wrong Basic secret answer (status, Content-Type, Cache-Control, body bytes).
	baseSt, baseHdr, baseBody := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials", "Authorization", basicHeader("ref-sec", "amsec_wrong"))
	if baseSt != http.StatusUnauthorized || safeErrCode(baseBody) != "invalid_client" {
		t.Fatalf("baseline wrong secret: %d (%s)", baseSt, safeErrCode(baseBody))
	}

	dbNow, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	validPay := mustMarshalAPI(t, map[string]any{
		"iss": "ref-jwt", "sub": "ref-jwt", "aud": issuer,
		"iat": dbNow.Unix(), "exp": dbNow.Add(2 * time.Minute).Unix(), "jti": "ref-jti",
	})
	validTok := signAPIEd(`{"alg":"EdDSA","kid":"ed-1"}`, validPay, edK.priv)

	hs256Tok := func() string {
		h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","kid":"ed-1"}`))
		p := base64.RawURLEncoding.EncodeToString([]byte(validPay))
		mac := hmac.New(sha256.New, edK.pub)
		_, _ = mac.Write([]byte(h + "." + p))
		return h + "." + p + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	}()

	tampered := func() string {
		parts := strings.Split(validTok, ".")
		parts[1] = base64.RawURLEncoding.EncodeToString([]byte(mustMarshalAPI(t, map[string]any{
			"iss": "ref-jwt", "sub": "ref-jwt", "aud": issuer,
			"iat": dbNow.Unix(), "exp": dbNow.Add(2 * time.Minute).Unix(), "jti": "tampered",
		})))
		return strings.Join(parts, ".")
	}()

	ecShortSig := func() string {
		h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES256","kid":"ec-1"}`))
		p := base64.RawURLEncoding.EncodeToString([]byte(validPay))
		return h + "." + p + "." + base64.RawURLEncoding.EncodeToString(make([]byte, 63))
	}()

	cases := map[string]string{
		"wrong assertion type":   assertionForm("ref-jwt", "urn:example:wrong", validTok),
		"alg none":               assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))+"."+base64.RawURLEncoding.EncodeToString([]byte(validPay))+"."),
		"alg HS256 pubkey":       assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, hs256Tok),
		"alg mismatch with key":  assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEC(t, `{"alg":"ES256","kid":"ed-1"}`, validPay, ecK.priv)),
		"unknown kid":            assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA","kid":"missing"}`, validPay, edK.priv)),
		"crit header":            assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA","crit":[]}`, validPay, edK.priv)),
		"embedded jwk":           assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(mustMarshalAPI(t, map[string]any{"alg": "EdDSA", "jwk": map[string]any{"kty": "OKP", "crv": "Ed25519", "x": edK.jwk.X}}), validPay, edK.priv)),
		"header jku":             assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA","jku":"https://evil.example/jwks"}`, validPay, edK.priv)),
		"header x5c":             assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA","x5c":["AAAA"]}`, validPay, edK.priv)),
		"header x5u":             assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA","x5u":"https://evil.example/cert"}`, validPay, edK.priv)),
		"dup header member":      assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA","alg":"EdDSA"}`, validPay, edK.priv)),
		"dup claims member":      assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA"}`, fmt.Sprintf(`{"iss":"ref-jwt","iss":"ref-jwt","sub":"ref-jwt","aud":%q,"iat":%d,"exp":%d,"jti":"dup"}`, issuer, dbNow.Unix(), dbNow.Add(time.Minute).Unix()), edK.priv)),
		"es256 sig not 64 bytes": assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, ecShortSig),
		"other key signature":    assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA","kid":"ed-1"}`, validPay, otherEd.priv)),
		"tampered payload":       assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, tampered),
		"sub differs":            assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA"}`, mustMarshalAPI(t, map[string]any{"iss": "ref-jwt", "sub": "other", "aud": issuer, "iat": dbNow.Unix(), "exp": dbNow.Add(time.Minute).Unix(), "jti": "j1"}), edK.priv)),
		"aud array of two":       assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA"}`, mustMarshalAPI(t, map[string]any{"iss": "ref-jwt", "sub": "ref-jwt", "aud": []string{issuer, "https://other.example"}, "iat": dbNow.Unix(), "exp": dbNow.Add(time.Minute).Unix(), "jti": "j1"}), edK.priv)),
		"missing exp":            assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA"}`, mustMarshalAPI(t, map[string]any{"iss": "ref-jwt", "sub": "ref-jwt", "aud": issuer, "iat": dbNow.Unix(), "jti": "j1"}), edK.priv)),
		"missing iat":            assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA"}`, mustMarshalAPI(t, map[string]any{"iss": "ref-jwt", "sub": "ref-jwt", "aud": issuer, "exp": dbNow.Add(time.Minute).Unix(), "jti": "j1"}), edK.priv)),
		"missing jti":            assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA"}`, mustMarshalAPI(t, map[string]any{"iss": "ref-jwt", "sub": "ref-jwt", "aud": issuer, "iat": dbNow.Unix(), "exp": dbNow.Add(time.Minute).Unix()}), edK.priv)),
		"string exp":             assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA"}`, mustMarshalAPI(t, map[string]any{"iss": "ref-jwt", "sub": "ref-jwt", "aud": issuer, "iat": dbNow.Unix(), "exp": "9999999999", "jti": "j1"}), edK.priv)),
		"exp 1e30":               assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA"}`, fmt.Sprintf(`{"iss":"ref-jwt","sub":"ref-jwt","aud":%q,"iat":%d,"exp":1e30,"jti":"j1"}`, issuer, dbNow.Unix()), edK.priv)),
		"exp past":               assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA"}`, mustMarshalAPI(t, map[string]any{"iss": "ref-jwt", "sub": "ref-jwt", "aud": issuer, "iat": dbNow.Add(-2 * time.Minute).Unix(), "exp": dbNow.Add(-time.Second).Unix(), "jti": "j1"}), edK.priv)),
		"exp > 5m after iat":     assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA"}`, mustMarshalAPI(t, map[string]any{"iss": "ref-jwt", "sub": "ref-jwt", "aud": issuer, "iat": dbNow.Unix(), "exp": dbNow.Add(5*time.Minute + time.Second).Unix(), "jti": "j1"}), edK.priv)),
		// Use 90s ahead (past AssertionSkew 60s + remote ADB RTT across the table);
		// exact 59s/61s boundaries are pinned deterministically in assertion_test.go.
		"iat past skew":          assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA"}`, mustMarshalAPI(t, map[string]any{"iss": "ref-jwt", "sub": "ref-jwt", "aud": issuer, "iat": dbNow.Add(90 * time.Second).Unix(), "exp": dbNow.Add(3 * time.Minute).Unix(), "jti": "j1"}), edK.priv)),
		"nbf past skew":          assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA"}`, mustMarshalAPI(t, map[string]any{"iss": "ref-jwt", "sub": "ref-jwt", "aud": issuer, "iat": dbNow.Unix(), "nbf": dbNow.Add(90 * time.Second).Unix(), "exp": dbNow.Add(3 * time.Minute).Unix(), "jti": "j1"}), edK.priv)),
		"empty jti":              assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA"}`, mustMarshalAPI(t, map[string]any{"iss": "ref-jwt", "sub": "ref-jwt", "aud": issuer, "iat": dbNow.Unix(), "exp": dbNow.Add(time.Minute).Unix(), "jti": ""}), edK.priv)),
		"jti > 256 bytes":        assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA"}`, mustMarshalAPI(t, map[string]any{"iss": "ref-jwt", "sub": "ref-jwt", "aud": issuer, "iat": dbNow.Unix(), "exp": dbNow.Add(time.Minute).Unix(), "jti": strings.Repeat("j", 257)}), edK.priv)),
		"form client_id!=iss":    assertionForm("ref-jwt-b", oauth.AssertionTypeJWTBearer, validTok),
		"another client's key":   assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, signAPIEd(`{"alg":"EdDSA"}`, validPay, bK.priv)),
		"omitted form client_id": assertionForm("", oauth.AssertionTypeJWTBearer, validTok),
	}

	normHeaders := func(h http.Header) http.Header {
		c := h.Clone()
		c.Del("Date")
		c.Del("X-Request-Id")
		return c
	}
	wantHdr := normHeaders(baseHdr)

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", body)
			gotHdr := normHeaders(hdr)
			if st != baseSt || !bytes.Equal(raw, baseBody) || fmt.Sprint(gotHdr) != fmt.Sprint(wantHdr) {
				t.Fatalf("%s differs from wrong-secret baseline: got (%d, %v, %s, len=%d), want (%d, %v, %s, len=%d) bodyEqual=%v",
					name, st, gotHdr, safeErrCode(raw), len(raw), baseSt, wantHdr, safeErrCode(baseBody), len(baseBody), bytes.Equal(raw, baseBody))
			}
		})
	}

	// Over 8192 bytes is rejected at oauth.Decode's OpenAPI maxLength bound as
	// 400 invalid_request (VerifyAssertion independently enforces <= 8192 as
	// ErrClient in unit tests). A character outside the pattern [A-Za-z0-9._-]
	// is refused the same way (ADR 0005 Decision 36;
	// TestRule_identity_28_AssertionPattern).
	st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		assertionForm("ref-jwt", oauth.AssertionTypeJWTBearer, strings.Repeat("a", 8193)))
	if st != http.StatusBadRequest || hdr.Get("Cache-Control") != "no-store" || safeErrCode(raw) != "invalid_request" {
		t.Fatalf("over 8192 bytes: %d (%s), want 400 invalid_request", st, safeErrCode(raw))
	}

	// Basic credentials combined with an assertion -> 400 invalid_request.
	st, hdr, raw = rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		assertionForm("", oauth.AssertionTypeJWTBearer, validTok),
		"Authorization", basicHeader("ref-sec", sec))
	if st != http.StatusBadRequest || hdr.Get("Cache-Control") != "no-store" || safeErrCode(raw) != "invalid_request" {
		t.Fatalf("basic + assertion: %d (%s), want 400 invalid_request", st, safeErrCode(raw))
	}
}

func TestRule_identity_21_PrivateKeyJWT(t *testing.T) {
	in := apitest.StartReal(t)
	edK := genAPIEdKey(t, "ed-21")
	agentID := seedJWTAgentWithKeys(t, in, "jwt-21", []credential.JWK{edK.jwk})
	dbNow, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	tok := signAPIEd(`{"alg":"EdDSA","kid":"ed-21"}`, mustMarshalAPI(t, map[string]any{
		"iss": "jwt-21", "sub": "jwt-21", "aud": in.URL,
		"iat": dbNow.Unix(), "exp": dbNow.Add(2 * time.Minute).Unix(), "jti": "jti-21",
	}), edK.priv)
	st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		assertionForm("jwt-21", oauth.AssertionTypeJWTBearer, tok))
	if st != http.StatusOK {
		t.Fatalf("issueToken: %d (%s), want 200", st, safeErrCode(raw))
	}
	var res tokenResp
	decodeJSON(t, raw, &res, "token")
	st, _, raw = rawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+res.AccessToken)
	var me struct {
		ID int64 `json:"id"`
	}
	decodeJSON(t, raw, &me, "whoami")
	if st != http.StatusOK || me.ID != agentID {
		t.Fatalf("whoami: %d id=%d, want 200 id=%d", st, me.ID, agentID)
	}
}

func TestRule_api_33_ReplaySharedByReplicas(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.PublicBaseURL = "https://mesh.example"
		c.RateAuthPerMinute = 200
	})
	edK := genAPIEdKey(t, "ed-pair")
	agentID := seedJWTAgentWithKeys(t, a, "pair-jwt", []credential.JWK{edK.jwk})

	dbNow, err := a.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	makeForm := func(jti string) string {
		tok := signAPIEd(`{"alg":"EdDSA","kid":"ed-pair"}`, mustMarshalAPI(t, map[string]any{
			"iss": "pair-jwt", "sub": "pair-jwt", "aud": "https://mesh.example",
			"iat": dbNow.Unix(), "exp": dbNow.Add(3 * time.Minute).Unix(), "jti": jti,
		}), edK.priv)
		return assertionForm("pair-jwt", oauth.AssertionTypeJWTBearer, tok)
	}

	countTokens := func() int {
		p := a.Store.Dialect().Placeholder
		var n int
		if err := a.Store.SQL().QueryRowContext(t.Context(),
			"SELECT count(*) FROM server_tokens WHERE identity_id = "+p(1), agentID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// 1. Forced race via hook.Pause at identity.assertion.before_record.
	forcedForm := makeForm("forced-replay")
	release, resA := pauseClientReq(t, "identity.assertion.before_record",
		a, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", forcedForm)
	stB, _, rawB := rawReq(t, b, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", forcedForm)
	release()
	stA := awaitPausedReq(t, resA).status
	if stB != http.StatusOK || stA != http.StatusUnauthorized {
		t.Fatalf("forced replay: stB=%d (%s) stA=%d, want 200 and 401", stB, safeErrCode(rawB), stA)
	}
	if n := countTokens(); n != 1 {
		t.Fatalf("tokens after forced replay = %d, want 1", n)
	}

	// 2. 20 unsynchronized concurrent rounds across replicas A and B.
	for round := range 20 {
		form := makeForm(fmt.Sprintf("unsync-%02d", round))
		before := countTokens()
		ctx := t.Context()
		var wg sync.WaitGroup
		statuses := make([]int, 2)
		errs := make([]error, 2)
		wg.Go(func() {
			st, _, _, err := tryRawReq(ctx, a, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", form)
			statuses[0], errs[0] = st, err
		})
		wg.Go(func() {
			st, _, _, err := tryRawReq(ctx, b, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", form)
			statuses[1], errs[1] = st, err
		})
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d replica %d: %v", round, i, err)
			}
		}

		okCount, failCount := 0, 0
		for _, st := range statuses {
			switch st {
			case http.StatusOK:
				okCount++
			case http.StatusUnauthorized:
				failCount++
			default:
				t.Fatalf("round %d: unexpected status %d (pair=%v)", round, st, statuses)
			}
		}
		if okCount != 1 || failCount != 1 {
			t.Fatalf("round %d: statuses=%v, want one 200 and one 401", round, statuses)
		}
		if after := countTokens(); after-before != 1 {
			t.Fatalf("round %d: token delta = %d, want 1", round, after-before)
		}
	}
}

func TestAssertion_SpentWhenAccepted(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	edK := genAPIEdKey(t, "spent-k1")
	agentID := seedJWTAgentWithKeys(t, in, "spent-jwt", []credential.JWK{edK.jwk})

	dbNow, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	tok := signAPIEd(`{"alg":"EdDSA","kid":"spent-k1"}`, mustMarshalAPI(t, map[string]any{
		"iss": "spent-jwt", "sub": "spent-jwt", "aud": in.URL,
		"iat": dbNow.Unix(), "exp": dbNow.Add(2 * time.Minute).Unix(), "jti": "spent-jti",
	}), edK.priv)
	form := assertionForm("spent-jwt", oauth.AssertionTypeJWTBearer, tok)

	release, ch := pauseClientReq(t, "identity.token.before_lock",
		in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", form)

	// Rotate the key (keeping the same key material so a replay would still verify if unspent).
	chStore := channels.NewStore(in.Store)
	del := storedelivery.NewStore(in.Store, chStore, storedelivery.Options{Inboxes: true})
	ids := identities.NewStore(in.Store, identities.Seams{Inbox: del})
	if err := in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		return ids.SetKeys(t.Context(), tx, agentID, []credential.JWK{edK.jwk})
	}); err != nil {
		release()
		t.Fatal(err)
	}

	release()
	if st1 := awaitPausedReq(t, ch).status; st1 != http.StatusUnauthorized {
		t.Fatalf("first request after rotation = %d, want 401", st1)
	}

	// Replay of the same assertion must be refused as invalid_client because its jti was spent.
	st2, _, raw2 := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", form)
	if st2 != http.StatusUnauthorized || safeErrCode(raw2) != "invalid_client" {
		t.Fatalf("replay of spent assertion = %d (%s), want 401 invalid_client", st2, safeErrCode(raw2))
	}
}

func TestRule_identity_28_ExpiryEdge_API(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	edK := genAPIEdKey(t, "edge-k1")
	agentID := seedJWTAgentWithKeys(t, in, "edge-jwt", []credential.JWK{edK.jwk})

	dbNow, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	expTime := dbNow.Add(10 * time.Second).Truncate(time.Second)
	tok := signAPIEd(`{"alg":"EdDSA","kid":"edge-k1"}`, mustMarshalAPI(t, map[string]any{
		"iss": "edge-jwt", "sub": "edge-jwt", "aud": in.URL,
		"iat": dbNow.Add(-5 * time.Second).Unix(), "exp": expTime.Unix(), "jti": "edge-jti",
	}), edK.priv)
	form := assertionForm("edge-jwt", oauth.AssertionTypeJWTBearer, tok)

	// 1. Original request succeeds and records edge-jti.
	st1, _, raw1 := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", form)
	if st1 != http.StatusOK {
		t.Fatalf("first request = %d (%s), want 200", st1, safeErrCode(raw1))
	}

	// 2. Replay sent immediately is verified before exp, then paused at before_record.
	release, res2 := pauseClientReq(t, "identity.assertion.before_record",
		in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", form)

	// Wait until the database clock is strictly past exp, then purge the original row.
	deadline := time.Now().Add(20 * time.Second)
	for {
		now, err := in.Store.Now(t.Context())
		if err != nil {
			release()
			t.Fatal(err)
		}
		// PurgeJTIs leaves rows for 5 s past exp (jtiPurgeMargin).
		if now.After(expTime.Add(5 * time.Second)) {
			break
		}
		if time.Now().After(deadline) {
			release()
			t.Fatal("timed out waiting for DB clock to pass exp")
		}
		time.Sleep(250 * time.Millisecond)
	}

	chStore := channels.NewStore(in.Store)
	del := storedelivery.NewStore(in.Store, chStore, storedelivery.Options{Inboxes: true})
	ids := identities.NewStore(in.Store, identities.Seams{Inbox: del})
	if _, err := ids.PurgeJTIs(t.Context()); err != nil {
		release()
		t.Fatalf("PurgeJTIs: %v", err)
	}

	// Release replay: RecordJTI's post-insert clock check returns ErrAssertionExpired -> 401.
	release()
	if st2 := awaitPausedReq(t, res2).status; st2 != http.StatusUnauthorized {
		t.Fatalf("expiry-edge replay status = %d, want 401", st2)
	}

	p := in.Store.Dialect().Placeholder
	var jtiCount, tokCount int
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM assertion_jtis WHERE identity_id = "+p(1)+" AND jti = "+p(2),
		agentID, "edge-jti").Scan(&jtiCount); err != nil {
		t.Fatal(err)
	}
	if jtiCount != 0 {
		t.Fatalf("edge-jti row count = %d, want 0", jtiCount)
	}
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM server_tokens WHERE identity_id = "+p(1), agentID).Scan(&tokCount); err != nil {
		t.Fatal(err)
	}
	if tokCount != 1 {
		t.Fatalf("token count = %d, want 1", tokCount)
	}
}

func TestJTI_PurgeOnlyAfterSignature(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	edK := genAPIEdKey(t, "psig-k1")
	otherK := genAPIEdKey(t, "psig-k1")
	agentID := seedJWTAgentWithKeys(t, in, "psig-jwt", []credential.JWK{edK.jwk})

	dbNow, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p := in.Store.Dialect().Placeholder
	if _, err := in.Store.SQL().ExecContext(t.Context(),
		"INSERT INTO assertion_jtis (identity_id, jti, expires_at) VALUES ("+p(1)+", "+p(2)+", "+p(3)+")", //nolint:gosec // dialect placeholders only; values are bound
		agentID, "old-expired-jti", dbNow.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	pay := mustMarshalAPI(t, map[string]any{
		"iss": "psig-jwt", "sub": "psig-jwt", "aud": in.URL,
		"iat": dbNow.Unix(), "exp": dbNow.Add(2 * time.Minute).Unix(), "jti": "psig-fresh",
	})

	// Bad signature must NOT trigger PurgeJTIs.
	badTok := signAPIEd(`{"alg":"EdDSA","kid":"psig-k1"}`, pay, otherK.priv)
	st, _, _ := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		assertionForm("psig-jwt", oauth.AssertionTypeJWTBearer, badTok))
	if st != http.StatusUnauthorized {
		t.Fatalf("bad sig status = %d, want 401", st)
	}
	var count int
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM assertion_jtis WHERE identity_id = "+p(1)+" AND jti = "+p(2),
		agentID, "old-expired-jti").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expired row purged on bad signature: count=%d, want 1", count)
	}

	// Valid signature succeeds and purges the expired row.
	goodTok := signAPIEd(`{"alg":"EdDSA","kid":"psig-k1"}`, pay, edK.priv)
	st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		assertionForm("psig-jwt", oauth.AssertionTypeJWTBearer, goodTok))
	if st != http.StatusOK {
		t.Fatalf("good sig status = %d (%s), want 200", st, safeErrCode(raw))
	}
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM assertion_jtis WHERE identity_id = "+p(1)+" AND jti = "+p(2),
		agentID, "old-expired-jti").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("expired row not purged after valid assertion: count=%d, want 0", count)
	}
}

func TestJTI_PurgeFailureKeepsReplayCheck(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	edK := genAPIEdKey(t, "pfail-k1")
	agentID := seedJWTAgentWithKeys(t, in, "pfail-jwt", []credential.JWK{edK.jwk})

	dbNow, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p := in.Store.Dialect().Placeholder
	if _, err := in.Store.SQL().ExecContext(t.Context(),
		"INSERT INTO assertion_jtis (identity_id, jti, expires_at) VALUES ("+p(1)+", "+p(2)+", "+p(3)+")", //nolint:gosec // dialect placeholders only; values are bound
		agentID, "api-locked-expired", dbNow.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Hold a row lock on the expired row so PurgeJTIs hits JTIPurgeBound.
	lockTx, err := in.Store.SQL().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lockTx.Rollback() }()
	var locked string
	if err := lockTx.QueryRowContext(t.Context(),
		"SELECT jti FROM assertion_jtis WHERE identity_id = "+p(1)+" AND jti = "+p(2)+" FOR UPDATE",
		agentID, "api-locked-expired").Scan(&locked); err != nil {
		t.Fatal(err)
	}

	tok := signAPIEd(`{"alg":"EdDSA","kid":"pfail-k1"}`, mustMarshalAPI(t, map[string]any{
		"iss": "pfail-jwt", "sub": "pfail-jwt", "aud": in.URL,
		"iat": dbNow.Unix(), "exp": dbNow.Add(2 * time.Minute).Unix(), "jti": "pfail-good",
	}), edK.priv)
	form := assertionForm("pfail-jwt", oauth.AssertionTypeJWTBearer, tok)

	start := time.Now()
	st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", form)
	elapsed := time.Since(start)
	limit := identities.JTIPurgeBound + store.AbortGrace + 2*time.Second
	if st != http.StatusOK {
		t.Fatalf("status = %d (%s), want 200 despite purge failure", st, safeErrCode(raw))
	}
	if elapsed > limit {
		t.Fatalf("token request took %v, exceeded bound %v", elapsed, limit)
	}

	// Replay must be refused (jti was recorded despite purge failure).
	st2, _, raw2 := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", form)
	if st2 != http.StatusUnauthorized || safeErrCode(raw2) != "invalid_client" {
		t.Fatalf("replay after purge failure = %d (%s), want 401 invalid_client", st2, safeErrCode(raw2))
	}

	_ = lockTx.Rollback()
	var count int
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM assertion_jtis WHERE identity_id = "+p(1)+" AND jti = "+p(2),
		agentID, "api-locked-expired").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("locked expired row count = %d, want 1", count)
	}
}

func TestAssertion_FailedAttemptsRateLimited(t *testing.T) {
	in := apitest.StartRealWithAddressLimit(t, 100, func(c *config.Config) {
		c.RateAuthPerMinute = 5
	})
	edSig := genAPIEdKey(t, "rlsig-k1")
	edWrong := genAPIEdKey(t, "rlsig-k1")
	edReplay := genAPIEdKey(t, "rlrep-k1")
	edOther := genAPIEdKey(t, "rloth-k1")
	seedJWTAgentWithKeys(t, in, "rl-sig", []credential.JWK{edSig.jwk})
	seedJWTAgentWithKeys(t, in, "rl-replay", []credential.JWK{edReplay.jwk})
	seedJWTAgentWithKeys(t, in, "rl-other", []credential.JWK{edOther.jwk})

	dbNow, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	makeTok := func(clientID, kid, jti string, k apiEdKey) string {
		return signAPIEd(`{"alg":"EdDSA","kid":"`+kid+`"}`, mustMarshalAPI(t, map[string]any{
			"iss": clientID, "sub": clientID, "aud": in.URL,
			"iat": dbNow.Unix(), "exp": dbNow.Add(2 * time.Minute).Unix(), "jti": jti,
		}), k.priv)
	}

	t.Run("bad_signature", func(t *testing.T) {
		for i := range 5 {
			bad := makeTok("rl-sig", "rlsig-k1", fmt.Sprintf("badsig-%d", i), edWrong)
			st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
				assertionForm("rl-sig", oauth.AssertionTypeJWTBearer, bad))
			if st != http.StatusUnauthorized || safeErrCode(raw) != "invalid_client" {
				t.Fatalf("bad sig attempt %d = %d (%s), want 401 invalid_client", i+1, st, safeErrCode(raw))
			}
		}
		// 6th request with a valid fresh assertion is blocked by per-(client_id, addr) Attempts.
		good := makeTok("rl-sig", "rlsig-k1", "good-after-badsig", edSig)
		st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			assertionForm("rl-sig", oauth.AssertionTypeJWTBearer, good))
		if st != http.StatusTooManyRequests || hdr.Get("Retry-After") == "" || hdr.Get("Cache-Control") != "no-store" || safeErrCode(raw) != "temporarily_unavailable" {
			t.Fatalf("6th request after 5 bad sigs = %d hdr=%v (%s), want 429 temporarily_unavailable with Retry-After", st, hdr, safeErrCode(raw))
		}
		// Another client_id from the same source address is unaffected.
		other := makeTok("rl-other", "rloth-k1", "other-ok", edOther)
		st, _, raw = rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			assertionForm("rl-other", oauth.AssertionTypeJWTBearer, other))
		if st != http.StatusOK {
			t.Fatalf("other client_id from same address = %d (%s), want 200", st, safeErrCode(raw))
		}
	})

	t.Run("replay", func(t *testing.T) {
		spent := makeTok("rl-replay", "rlrep-k1", "spent-once", edReplay)
		st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			assertionForm("rl-replay", oauth.AssertionTypeJWTBearer, spent))
		if st != http.StatusOK {
			t.Fatalf("initial valid assertion = %d (%s), want 200", st, safeErrCode(raw))
		}
		for i := range 5 {
			st, _, raw = rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
				assertionForm("rl-replay", oauth.AssertionTypeJWTBearer, spent))
			if st != http.StatusUnauthorized || safeErrCode(raw) != "invalid_client" {
				t.Fatalf("replay attempt %d = %d (%s), want 401 invalid_client", i+1, st, safeErrCode(raw))
			}
		}
		fresh := makeTok("rl-replay", "rlrep-k1", "fresh-after-replays", edReplay)
		st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			assertionForm("rl-replay", oauth.AssertionTypeJWTBearer, fresh))
		if st != http.StatusTooManyRequests || hdr.Get("Retry-After") == "" || hdr.Get("Cache-Control") != "no-store" || safeErrCode(raw) != "temporarily_unavailable" {
			t.Fatalf("6th request after 5 replays = %d hdr=%v (%s), want 429 temporarily_unavailable with Retry-After", st, hdr, safeErrCode(raw))
		}
	})
}

// TestBootstrap_PrivateKeyJWTAssertion verifies the A.12 + A.7 interaction:
// an agent created by the bootstrap file with jwks obtains a token via a
// private_key_jwt assertion, while a bootstrap-created client_secret_basic
// agent is refused with 401 invalid_client when presenting an assertion.
func TestBootstrap_PrivateKeyJWTAssertion(t *testing.T) {
	seed := apitest.StartReal(t)
	jwtName := seed.Env.Unique("boot-jwt")
	secName := seed.Env.Unique("boot-sec")

	edK := genAPIEdKey(t, "boot-k1")
	dir := t.TempDir()
	const rawSecret = "amsec_bootstrap_secret_for_assertion_refusal_0001" //nolint:gosec // test fixture secret
	secFile := filepath.Join(dir, "agent.secret")
	if err := os.WriteFile(secFile, []byte(rawSecret+"\n"), 0o600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}
	bootPath := filepath.Join(dir, "bootstrap.yaml")
	yamlBody := fmt.Sprintf(`version: 1
identities:
  - name: %s
    kind: agent
    jwks:
      keys:
        - kty: OKP
          crv: Ed25519
          alg: EdDSA
          kid: %s
          x: %s
  - name: %s
    kind: agent
    secret_file: %s
`, jwtName, edK.jwk.Kid, edK.jwk.X, secName, secFile)
	if err := os.WriteFile(bootPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatalf("write bootstrap file: %v", err)
	}

	in := apitest.StartReal(t, func(c *config.Config) {
		c.BootstrapFile = bootPath
		c.RateAuthPerMinute = 100
	})

	dbNow, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	// 1. Bootstrap-created private_key_jwt identity obtains a working server token.
	jwtTok := signAPIEd(`{"alg":"EdDSA","kid":"boot-k1"}`, mustMarshalAPI(t, map[string]any{
		"iss": jwtName,
		"sub": jwtName,
		"aud": in.URL,
		"iat": dbNow.Unix(),
		"exp": dbNow.Add(2 * time.Minute).Unix(),
		"jti": seed.Env.Unique("boot-jwt-jti"),
	}), edK.priv)
	st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		assertionForm(jwtName, oauth.AssertionTypeJWTBearer, jwtTok))
	if st != http.StatusOK || hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("bootstrap private_key_jwt token = %d cc=%q (%s), want 200 no-store", st, hdr.Get("Cache-Control"), safeErrCode(raw))
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	decodeJSON(t, raw, &tokResp, "bootstrap jwt token")
	if !strings.HasPrefix(tokResp.AccessToken, "amtok_") {
		t.Fatalf("bootstrap jwt token missing amtok_ prefix (len=%d)", len(tokResp.AccessToken))
	}
	st, _, raw = rawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tokResp.AccessToken)
	if st != http.StatusOK || !strings.Contains(string(raw), fmt.Sprintf(`"name":%q`, jwtName)) {
		t.Fatalf("whoami with bootstrap jwt token = %d (%s), want 200 for %s", st, safeErrCode(raw), jwtName)
	}

	// 2. Control: the bootstrap-created client_secret_basic identity works with
	// Basic auth, proving it exists before asserting that an assertion is refused.
	st, _, raw = rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials", "Authorization", basicHeader(secName, rawSecret))
	if st != http.StatusOK {
		t.Fatalf("bootstrap client_secret_basic control = %d (%s), want 200", st, safeErrCode(raw))
	}
	// Presenting a private_key_jwt assertion for that secret-based identity is refused.
	secTok := signAPIEd(`{"alg":"EdDSA","kid":"boot-k1"}`, mustMarshalAPI(t, map[string]any{
		"iss": secName,
		"sub": secName,
		"aud": in.URL,
		"iat": dbNow.Unix(),
		"exp": dbNow.Add(2 * time.Minute).Unix(),
		"jti": seed.Env.Unique("boot-sec-jti"),
	}), edK.priv)
	st, _, raw = rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		assertionForm(secName, oauth.AssertionTypeJWTBearer, secTok))
	if st != http.StatusUnauthorized || safeErrCode(raw) != "invalid_client" {
		t.Fatalf("bootstrap client_secret_basic assertion = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}
}
