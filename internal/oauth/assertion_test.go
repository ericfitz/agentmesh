package oauth

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
)

type testEdKey struct {
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
	jwk  credential.JWK
}

type testECKey struct {
	pub  *ecdsa.PublicKey
	priv *ecdsa.PrivateKey
	jwk  credential.JWK
}

func genTestEdKey(t testing.TB, kid string) testEdKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return testEdKey{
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

func genTestECKey(t testing.TB, kid string) testECKey {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	xBuf := make([]byte, 32)
	yBuf := make([]byte, 32)
	priv.X.FillBytes(xBuf)
	priv.Y.FillBytes(yBuf)
	return testECKey{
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

func signEdRaw(hdrJSON, payJSON string, priv ed25519.PrivateKey) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(hdrJSON))
	p := base64.RawURLEncoding.EncodeToString([]byte(payJSON))
	input := h + "." + p
	sig := ed25519.Sign(priv, []byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func signECRaw(t testing.TB, hdrJSON, payJSON string, priv *ecdsa.PrivateKey) string {
	t.Helper()
	h := base64.RawURLEncoding.EncodeToString([]byte(hdrJSON))
	p := base64.RawURLEncoding.EncodeToString([]byte(payJSON))
	input := h + "." + p
	sum := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, priv, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func mustJSON(t testing.TB, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestVerifyAssertion_Accepts(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	issuer := "https://mesh.example"
	tokenEP := issuer + "/oauth/token"
	edK := genTestEdKey(t, "ed-1")
	ecK := genTestECKey(t, "ec-1")
	keys := []credential.JWK{edK.jwk, ecK.jwk}

	baseClaims := func() map[string]any {
		return map[string]any{
			"iss": "agent-a",
			"sub": "agent-a",
			"aud": issuer,
			"iat": now.Unix(),
			"exp": now.Add(2 * time.Minute).Unix(),
			"jti": "jti-1",
		}
	}

	cases := []struct {
		name    string
		raw     string
		wantAud string
		wantNbf bool
	}{
		{
			name:    "ed25519 with kid and issuer aud",
			raw:     signEdRaw(`{"alg":"EdDSA","kid":"ed-1","typ":"JWT"}`, mustJSON(t, baseClaims()), edK.priv),
			wantAud: issuer,
		},
		{
			name:    "ed25519 without kid tries matching alg key",
			raw:     signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, baseClaims()), edK.priv),
			wantAud: issuer,
		},
		{
			name: "p256 with token endpoint aud",
			raw: func() string {
				c := baseClaims()
				c["aud"] = tokenEP
				return signECRaw(t, `{"alg":"ES256","kid":"ec-1"}`, mustJSON(t, c), ecK.priv)
			}(),
			wantAud: tokenEP,
		},
		{
			name: "single-element aud array and nbf 59s ahead",
			raw: func() string {
				c := baseClaims()
				c["aud"] = []string{issuer}
				c["nbf"] = now.Add(59 * time.Second).Unix()
				return signEdRaw(`{"alg":"EdDSA","kid":"ed-1"}`, mustJSON(t, c), edK.priv)
			}(),
			wantAud: issuer,
			wantNbf: true,
		},
		{
			name: "exp exactly 5 minutes after iat",
			raw: func() string {
				c := baseClaims()
				c["iat"] = now.Unix()
				c["exp"] = now.Add(5 * time.Minute).Unix()
				return signEdRaw(`{"alg":"EdDSA","kid":"ed-1"}`, mustJSON(t, c), edK.priv)
			}(),
			wantAud: issuer,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := VerifyAssertion(secret.New(tc.raw), "agent-a", keys, now, issuer, tokenEP)
			if err != nil {
				t.Fatalf("VerifyAssertion: %v", err)
			}
			if got.Iss != "agent-a" || got.Sub != "agent-a" || got.Aud != tc.wantAud || got.Jti != "jti-1" {
				t.Fatalf("claims = %+v", got)
			}
			if tc.wantNbf && got.Nbf == nil {
				t.Fatal("Nbf = nil, want non-nil")
			}
			if !tc.wantNbf && got.Nbf != nil {
				t.Fatalf("Nbf = %v, want nil", got.Nbf)
			}
		})
	}
}

func TestRule_identity_28_IatSkew(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	issuer := "https://mesh.example"
	tokenEP := issuer + "/oauth/token"
	edK := genTestEdKey(t, "k1")

	makeTok := func(iatOffset time.Duration) string {
		iat := now.Add(iatOffset)
		c := map[string]any{
			"iss": "agent-a",
			"sub": "agent-a",
			"aud": issuer,
			"iat": iat.Unix(),
			"exp": iat.Add(2 * time.Minute).Unix(),
			"jti": "skew-jti",
		}
		return signEdRaw(`{"alg":"EdDSA","kid":"k1"}`, mustJSON(t, c), edK.priv)
	}

	if _, err := VerifyAssertion(secret.New(makeTok(59*time.Second)), "agent-a", []credential.JWK{edK.jwk}, now, issuer, tokenEP); err != nil {
		t.Fatalf("iat +59s refused: %v", err)
	}
	if _, err := VerifyAssertion(secret.New(makeTok(61*time.Second)), "agent-a", []credential.JWK{edK.jwk}, now, issuer, tokenEP); !errors.Is(err, ErrClient) {
		t.Fatalf("iat +61s err = %v, want ErrClient", err)
	}
}

func TestRule_identity_28_Refusals_Unit(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	issuer := "https://mesh.example"
	tokenEP := issuer + "/oauth/token"
	edK := genTestEdKey(t, "ed-1")
	ecK := genTestECKey(t, "ec-1")
	otherEd := genTestEdKey(t, "ed-1")
	keys := []credential.JWK{edK.jwk, ecK.jwk}

	validClaims := func() map[string]any {
		return map[string]any{
			"iss": "agent-a",
			"sub": "agent-a",
			"aud": issuer,
			"iat": now.Unix(),
			"exp": now.Add(2 * time.Minute).Unix(),
			"jti": "jti-1",
		}
	}
	validPay := mustJSON(t, validClaims())

	// Build HS256 token signed with the Ed25519 public key's bytes (algorithm confusion).
	hs256Tok := func() string {
		h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","kid":"ed-1"}`))
		p := base64.RawURLEncoding.EncodeToString([]byte(validPay))
		mac := hmac.New(sha256.New, edK.pub)
		_, _ = mac.Write([]byte(h + "." + p))
		return h + "." + p + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	}()

	// Build tampered payload token (signed for validPay, payload replaced).
	tamperedTok := func() string {
		tok := signEdRaw(`{"alg":"EdDSA","kid":"ed-1"}`, validPay, edK.priv)
		parts := strings.Split(tok, ".")
		c := validClaims()
		c["jti"] = "tampered"
		parts[1] = base64.RawURLEncoding.EncodeToString([]byte(mustJSON(t, c)))
		return strings.Join(parts, ".")
	}()

	// Build ES256 token with non-64-byte signature (63 bytes).
	shortECSig := func() string {
		h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES256","kid":"ec-1"}`))
		p := base64.RawURLEncoding.EncodeToString([]byte(validPay))
		return h + "." + p + "." + base64.RawURLEncoding.EncodeToString(make([]byte, 63))
	}()

	// Build header with embedded jwk holding the very key that signed.
	embeddedJWK := signEdRaw(mustJSON(t, map[string]any{
		"alg": "EdDSA",
		"jwk": map[string]any{"kty": "OKP", "crv": "Ed25519", "x": edK.jwk.X},
	}), validPay, edK.priv)

	cases := map[string]string{
		"alg none":                base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." + base64.RawURLEncoding.EncodeToString([]byte(validPay)) + ".",
		"alg HS256 with pubkey":   hs256Tok,
		"alg RS256":               signEdRaw(`{"alg":"RS256","kid":"ed-1"}`, validPay, edK.priv),
		"alg mismatch with key":   signEdRaw(`{"alg":"ES256","kid":"ed-1"}`, validPay, edK.priv),
		"unknown kid":             signEdRaw(`{"alg":"EdDSA","kid":"no-such"}`, validPay, edK.priv),
		"empty kid":               signEdRaw(`{"alg":"EdDSA","kid":""}`, validPay, edK.priv),
		"crit header":             signEdRaw(`{"alg":"EdDSA","crit":[]}`, validPay, edK.priv),
		"b64 false header":        signEdRaw(`{"alg":"EdDSA","b64":false}`, validPay, edK.priv),
		"escaped b64 header":      signEdRaw(`{"alg":"EdDSA","\u006264":false}`, validPay, edK.priv),
		"case-variant ALG header": signEdRaw(`{"alg":"EdDSA","ALG":"none"}`, validPay, edK.priv),
		"embedded jwk header":     embeddedJWK,
		"jku header":              signEdRaw(`{"alg":"EdDSA","jku":"https://evil.example/jwks"}`, validPay, edK.priv),
		"x5c header":              signEdRaw(`{"alg":"EdDSA","x5c":[]}`, validPay, edK.priv),
		"x5u header":              signEdRaw(`{"alg":"EdDSA","x5u":"https://evil.example/cert"}`, validPay, edK.priv),
		"duplicate header member": signEdRaw(`{"alg":"EdDSA","alg":"EdDSA"}`, validPay, edK.priv),
		"duplicate claims member": signEdRaw(`{"alg":"EdDSA"}`, `{"iss":"agent-a","iss":"agent-a","sub":"agent-a","aud":"https://mesh.example","iat":`+mustJSON(t, now.Unix())+`,"exp":`+mustJSON(t, now.Add(time.Minute).Unix())+`,"jti":"j1"}`, edK.priv),
		"es256 sig not 64 bytes":  shortECSig,
		"signed by other key":     signEdRaw(`{"alg":"EdDSA","kid":"ed-1"}`, validPay, otherEd.priv),
		"tampered payload":        tamperedTok,
		"wrong iss":               signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{"iss": "other", "sub": "agent-a", "aud": issuer, "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(), "jti": "j1"}), edK.priv),
		"wrong sub":               signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{"iss": "agent-a", "sub": "other", "aud": issuer, "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(), "jti": "j1"}), edK.priv),
		"aud array of two":        signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{"iss": "agent-a", "sub": "agent-a", "aud": []string{issuer, "https://other.example"}, "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(), "jti": "j1"}), edK.priv),
		"aud empty array":         signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{"iss": "agent-a", "sub": "agent-a", "aud": []string{}, "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(), "jti": "j1"}), edK.priv),
		"aud wrong string":        signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{"iss": "agent-a", "sub": "agent-a", "aud": "https://other.example", "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(), "jti": "j1"}), edK.priv),
		"missing exp":             signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{"iss": "agent-a", "sub": "agent-a", "aud": issuer, "iat": now.Unix(), "jti": "j1"}), edK.priv),
		"missing iat":             signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{"iss": "agent-a", "sub": "agent-a", "aud": issuer, "exp": now.Add(time.Minute).Unix(), "jti": "j1"}), edK.priv),
		"missing jti":             signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{"iss": "agent-a", "sub": "agent-a", "aud": issuer, "iat": now.Unix(), "exp": now.Add(time.Minute).Unix()}), edK.priv),
		"string exp":              signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{"iss": "agent-a", "sub": "agent-a", "aud": issuer, "iat": now.Unix(), "exp": "9999999999", "jti": "j1"}), edK.priv),
		"float exp":               signEdRaw(`{"alg":"EdDSA"}`, `{"iss":"agent-a","sub":"agent-a","aud":"https://mesh.example","iat":`+mustJSON(t, now.Unix())+`,"exp":`+mustJSON(t, now.Add(time.Minute).Unix())+`.5,"jti":"j1"}`, edK.priv),
		"exp 1e30":                signEdRaw(`{"alg":"EdDSA"}`, `{"iss":"agent-a","sub":"agent-a","aud":"https://mesh.example","iat":`+mustJSON(t, now.Unix())+`,"exp":1e30,"jti":"j1"}`, edK.priv),
		"exp equals now":          signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{"iss": "agent-a", "sub": "agent-a", "aud": issuer, "iat": now.Add(-time.Minute).Unix(), "exp": now.Unix(), "jti": "j1"}), edK.priv),
		"exp over 5m after iat":   signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{"iss": "agent-a", "sub": "agent-a", "aud": issuer, "iat": now.Unix(), "exp": now.Add(5*time.Minute + time.Second).Unix(), "jti": "j1"}), edK.priv),
		"nbf 61s ahead":           signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{"iss": "agent-a", "sub": "agent-a", "aud": issuer, "iat": now.Unix(), "nbf": now.Add(61 * time.Second).Unix(), "exp": now.Add(2 * time.Minute).Unix(), "jti": "j1"}), edK.priv),
		"empty jti":               signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{"iss": "agent-a", "sub": "agent-a", "aud": issuer, "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(), "jti": ""}), edK.priv),
		"jti 257 bytes":           signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{"iss": "agent-a", "sub": "agent-a", "aud": issuer, "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(), "jti": strings.Repeat("x", 257)}), edK.priv),
		"jti with NUL byte":       signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{"iss": "agent-a", "sub": "agent-a", "aud": issuer, "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(), "jti": "a\x00b"}), edK.priv),
		"over 8192 bytes":         strings.Repeat("a", 8193),
		"newline inside segment":  strings.Replace(signEdRaw(`{"alg":"EdDSA"}`, validPay, edK.priv), ".", "\n.", 1),
		"trailing CRLF":           signEdRaw(`{"alg":"EdDSA"}`, validPay, edK.priv) + "\r\n",
	}

	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := VerifyAssertion(secret.New(raw), "agent-a", keys, now, issuer, tokenEP); !errors.Is(err, ErrClient) {
				t.Fatalf("%s: err = %v, want ErrClient", name, err)
			}
		})
	}
}

func FuzzVerifyAssertion(f *testing.F) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	issuer := "https://mesh.example"
	tokenEP := issuer + "/oauth/token"
	edK := genTestEdKey(f, "ed-1")
	keys := []credential.JWK{edK.jwk}

	refused := []string{
		"",
		"not-a-jwt",
		"a.b.c",
		base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"agent-a"}`)) + ".",
		signEdRaw(`{"alg":"EdDSA","crit":[]}`, `{"iss":"agent-a","sub":"agent-a","aud":"https://mesh.example","iat":1797163200,"exp":1797163300,"jti":"j1"}`, edK.priv),
		signEdRaw(`{"alg":"EdDSA"}`, `{"iss":"wrong","sub":"agent-a","aud":"https://mesh.example","iat":1797163200,"exp":1797163300,"jti":"j1"}`, edK.priv),
	}
	refusedSet := make(map[string]bool, len(refused))
	for _, s := range refused {
		refusedSet[s] = true
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		_, err := VerifyAssertion(secret.New(raw), "agent-a", keys, now, issuer, tokenEP)
		if err == nil && refusedSet[raw] {
			t.Fatalf("refused seed was accepted: %q", raw)
		}
	})
}

// TestVerifyAssertion_AlwaysVerifiesOnce: an alg or kid that matches no key
// still costs one signature verification (#240).
func TestVerifyAssertion_AlwaysVerifiesOnce(t *testing.T) {
	calls := 0
	orig := verifyJWS
	verifyJWS = func(jws *jose.JSONWebSignature, key any) ([]byte, error) {
		calls++
		return orig(jws, key)
	}
	t.Cleanup(func() { verifyJWS = orig })

	ed := genTestEdKey(t, "k1")
	other := genTestECKey(t, "k2")
	for name, tc := range map[string]struct {
		header string
		keys   []credential.JWK
	}{
		"wrong signature":           {`{"alg":"EdDSA","kid":"k1"}`, []credential.JWK{genTestEdKey(t, "k1").jwk}},
		"unknown kid":               {`{"alg":"EdDSA","kid":"nope"}`, []credential.JWK{ed.jwk}},
		"no key of the alg":         {`{"alg":"EdDSA"}`, []credential.JWK{other.jwk}},
		"unknown client with a kid": {`{"alg":"EdDSA","kid":"k1"}`, dummyKeys},
	} {
		calls = 0
		raw := secret.New(signEdRaw(tc.header, `{}`, ed.priv))
		if _, err := VerifyAssertion(raw, "c", tc.keys, time.Now(), "https://i", "https://i/oauth/token"); !errors.Is(err, ErrClient) {
			t.Errorf("%s: err = %v, want ErrClient", name, err)
		}
		if calls != 1 {
			t.Errorf("%s: %d verifications, want 1", name, calls)
		}
	}
}
