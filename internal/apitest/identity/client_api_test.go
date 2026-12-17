//go:build apitest

package identity_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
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
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

type updClientRegResp struct {
	ClientID                string `json:"client_id"`
	ClientName              string `json:"client_name"`
	TokenEndpointAuthMethod string `json:"token_endpoint_auth_method"`
	ClientSecret            string `json:"client_secret"`
	RegistrationAccessToken string `json:"registration_access_token"`
	RegistrationClientURI   string `json:"registration_client_uri"`
}

// safeErrCode extracts only non-secret OAuth/problem error codes from raw
// response bytes so test failure messages never print issued credentials.
func safeErrCode(raw []byte) string {
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(raw, &body); err == nil {
		if body.Error != "" {
			return body.Error
		}
		if body.Code != "" {
			return body.Code
		}
	}
	return fmt.Sprintf("len=%d", len(raw))
}

func clientRawReq(t *testing.T, in *apitest.Instance, method, path, contentType, body string, headers ...string) (int, http.Header, []byte) {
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

func genClientEdKey(t *testing.T, kid string) (credential.JWK, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return credential.JWK{
		Kty: "OKP",
		Crv: "Ed25519",
		Alg: "EdDSA",
		Kid: kid,
		X:   base64.RawURLEncoding.EncodeToString(pub),
	}, priv
}

func signClientEdAssertion(t *testing.T, priv ed25519.PrivateKey, kid, clientID, aud, jti string, now time.Time) string {
	t.Helper()
	hdrJSON, err := json.Marshal(map[string]any{"alg": "EdDSA", "kid": kid})
	if err != nil {
		t.Fatal(err)
	}
	payJSON, err := json.Marshal(map[string]any{
		"iss": clientID,
		"sub": clientID,
		"aud": aud,
		"iat": now.Unix(),
		"exp": now.Add(2 * time.Minute).Unix(),
		"jti": jti,
	})
	if err != nil {
		t.Fatal(err)
	}
	h := base64.RawURLEncoding.EncodeToString(hdrJSON)
	p := base64.RawURLEncoding.EncodeToString(payJSON)
	sig := ed25519.Sign(priv, []byte(h+"."+p))
	return h + "." + p + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func registerSecretAgent(t *testing.T, in *apitest.Instance, name string) updClientRegResp {
	t.Helper()
	name = in.Env.Unique(name)
	st, _, raw := clientRawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		fmt.Sprintf(`{"client_name":%q,"token_endpoint_auth_method":"client_secret_basic"}`, name))
	if st != http.StatusCreated {
		t.Fatalf("register secret %s = %d (%s), want 201", name, st, safeErrCode(raw))
	}
	var out updClientRegResp
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func jwkJSONMap(k credential.JWK) map[string]any {
	m := map[string]any{
		"kty": k.Kty,
		"crv": k.Crv,
		"alg": k.Alg,
		"x":   k.X,
	}
	if k.Kid != "" {
		m["kid"] = k.Kid
	}
	if k.Y != "" {
		m["y"] = k.Y
	}
	return m
}

func registerJWTAgent(t *testing.T, in *apitest.Instance, name string, k credential.JWK) updClientRegResp {
	t.Helper()
	name = in.Env.Unique(name)
	body, err := json.Marshal(map[string]any{ //nolint:gosec // OAuth 2.0 auth method name, not a credential
		"client_name":                name,
		"token_endpoint_auth_method": "private_key_jwt",
		"jwks":                       map[string]any{"keys": []map[string]any{jwkJSONMap(k)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	st, _, raw := clientRawReq(t, in, http.MethodPost, "/oauth/register", "application/json", string(body))
	if st != http.StatusCreated {
		t.Fatalf("register jwt %s = %d (%s), want 201", name, st, safeErrCode(raw))
	}
	var out updClientRegResp
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func issueBasicToken(t *testing.T, in *apitest.Instance, clientID, secret string) string {
	t.Helper()
	st, _, raw := clientRawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials", "Authorization", basicHeader(clientID, secret))
	if st != http.StatusOK {
		t.Fatalf("issueToken(%s) = %d (%s), want 200", clientID, st, safeErrCode(raw))
	}
	var tr struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(raw, &tr); err != nil {
		t.Fatal(err)
	}
	return tr.AccessToken
}

func TestRule_identity_25_Rotate(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})

	// 1. Secret client rotation.
	secReg := registerSecretAgent(t, in, "rot-api-sec")
	oldTok := issueBasicToken(t, in, secReg.ClientID, secReg.ClientSecret)

	// Naming the other method is 400 invalid_client_metadata and changes nothing.
	// Bind secReg in bootstrap_bindings as well so this covers both regular and
	// bootstrap-bound identities (ADR 0005 Decision 33).
	var secID int64
	d := in.Store.Dialect()
	p := d.Placeholder
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT id FROM identities WHERE name = "+p(1), secReg.ClientID).Scan(&secID); err != nil {
		t.Fatal(err)
	}
	if _, err := in.Store.SQL().ExecContext(t.Context(),
		"INSERT INTO bootstrap_bindings (entry_kind, entry_name, object_id, created_at) VALUES ('identity', "+p(1)+", "+p(2)+", "+d.Now()+")", //nolint:gosec // dialect text and placeholders only; values are bound
		secReg.ClientID, secID); err != nil {
		t.Fatal(err)
	}
	k1, priv1 := genClientEdKey(t, "k1")
	badMethodBody, _ := json.Marshal(map[string]any{ //nolint:gosec // OAuth 2.0 auth method name, not a credential
		"client_id":                  secReg.ClientID,
		"token_endpoint_auth_method": "private_key_jwt",
		"jwks":                       map[string]any{"keys": []map[string]any{jwkJSONMap(k1)}},
	})
	st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+secReg.ClientID, "application/json",
		string(badMethodBody), "Authorization", "Bearer "+secReg.RegistrationAccessToken)
	if st != http.StatusBadRequest || !strings.Contains(string(raw), `"invalid_client_metadata"`) {
		t.Fatalf("method change on secret client = %d (%s), want 400 invalid_client_metadata", st, safeErrCode(raw))
	}
	// Present but empty jwks object or empty keys array on a secret client must
	// also be refused as 400 invalid_client_metadata without rotating credentials.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"empty jwks object", fmt.Sprintf(`{"client_id":%q,"jwks":{}}`, secReg.ClientID)},
		{"empty jwks keys", fmt.Sprintf(`{"client_id":%q,"jwks":{"keys":[]}}`, secReg.ClientID)},
	} {
		st, _, raw = clientRawReq(t, in, http.MethodPut, "/oauth/register/"+secReg.ClientID, "application/json",
			tc.body, "Authorization", "Bearer "+secReg.RegistrationAccessToken)
		if st != http.StatusBadRequest || safeErrCode(raw) != "invalid_client_metadata" {
			t.Fatalf("%s on secret client = %d (%s), want 400 invalid_client_metadata", tc.name, st, safeErrCode(raw))
		}
	}
	// Old token and old secret still work after refused updates.
	if st, _, _ = clientRawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+oldTok); st != http.StatusOK {
		t.Fatalf("old token after refused update = %d, want 200", st)
	}
	_ = issueBasicToken(t, in, secReg.ClientID, secReg.ClientSecret)

	// Valid secret rotation.
	st, hdr, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+secReg.ClientID, "application/json",
		fmt.Sprintf(`{"client_id":%q,"client_name":%q,"token_endpoint_auth_method":"client_secret_basic"}`, secReg.ClientID, secReg.ClientID),
		"Authorization", "Bearer "+secReg.RegistrationAccessToken)
	if st != http.StatusOK || hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("rotate secret = %d cc=%q (%s), want 200 no-store", st, hdr.Get("Cache-Control"), safeErrCode(raw))
	}
	var rotSec updClientRegResp
	if err := json.Unmarshal(raw, &rotSec); err != nil {
		t.Fatal(err)
	}
	if rotSec.ClientSecret == "" || rotSec.ClientSecret == secReg.ClientSecret || rotSec.RegistrationAccessToken == secReg.RegistrationAccessToken {
		t.Fatalf("unexpected rotated secret response: client_id=%q method=%q hasSecret=%v secretChanged=%v regChanged=%v",
			rotSec.ClientID, rotSec.TokenEndpointAuthMethod, rotSec.ClientSecret != "",
			rotSec.ClientSecret != secReg.ClientSecret, rotSec.RegistrationAccessToken != secReg.RegistrationAccessToken)
	}

	// Old secret, old server token, and old registration access token all fail.
	if st, _, _ = clientRawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials", "Authorization", basicHeader(secReg.ClientID, secReg.ClientSecret)); st != http.StatusUnauthorized {
		t.Fatalf("old secret = %d, want 401", st)
	}
	if st, _, _ = clientRawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+oldTok); st != http.StatusUnauthorized {
		t.Fatalf("old server token = %d, want 401", st)
	}
	if st, _, _ = clientRawReq(t, in, http.MethodPut, "/oauth/register/"+secReg.ClientID, "application/json",
		fmt.Sprintf(`{"client_id":%q}`, secReg.ClientID), "Authorization", "Bearer "+secReg.RegistrationAccessToken); st != http.StatusUnauthorized {
		t.Fatalf("old reg token = %d, want 401", st)
	}
	// New secret obtains a working server token.
	newTok := issueBasicToken(t, in, secReg.ClientID, rotSec.ClientSecret)
	if st, _, _ = clientRawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+newTok); st != http.StatusOK {
		t.Fatalf("new token whoami = %d, want 200", st)
	}

	// 2. Key client rotation.
	jwtReg := registerJWTAgent(t, in, "rot-api-jwt", k1)
	// Missing jwks on key client -> 400 invalid_client_metadata and changes nothing.
	st, _, raw = clientRawReq(t, in, http.MethodPut, "/oauth/register/"+jwtReg.ClientID, "application/json",
		fmt.Sprintf(`{"client_id":%q,"token_endpoint_auth_method":"private_key_jwt"}`, jwtReg.ClientID),
		"Authorization", "Bearer "+jwtReg.RegistrationAccessToken)
	if st != http.StatusBadRequest || !strings.Contains(string(raw), `"invalid_client_metadata"`) {
		t.Fatalf("jwt update without jwks = %d (%s), want 400 invalid_client_metadata", st, safeErrCode(raw))
	}
	// Method change to client_secret_basic -> 400 invalid_client_metadata.
	st, _, raw = clientRawReq(t, in, http.MethodPut, "/oauth/register/"+jwtReg.ClientID, "application/json",
		fmt.Sprintf(`{"client_id":%q,"token_endpoint_auth_method":"client_secret_basic"}`, jwtReg.ClientID),
		"Authorization", "Bearer "+jwtReg.RegistrationAccessToken)
	if st != http.StatusBadRequest || !strings.Contains(string(raw), `"invalid_client_metadata"`) {
		t.Fatalf("jwt method change = %d (%s), want 400 invalid_client_metadata", st, safeErrCode(raw))
	}

	// Valid key rotation to k2.
	k2, priv2 := genClientEdKey(t, "k2")
	rotJWTBody, _ := json.Marshal(map[string]any{ //nolint:gosec // OAuth 2.0 auth method name, not a credential
		"client_id":                  jwtReg.ClientID,
		"token_endpoint_auth_method": "private_key_jwt",
		"jwks":                       map[string]any{"keys": []map[string]any{jwkJSONMap(k2)}},
	})
	st, _, raw = clientRawReq(t, in, http.MethodPut, "/oauth/register/"+jwtReg.ClientID, "application/json",
		string(rotJWTBody), "Authorization", "Bearer "+jwtReg.RegistrationAccessToken)
	if st != http.StatusOK {
		t.Fatalf("rotate jwt = %d (%s), want 200", st, safeErrCode(raw))
	}
	dbNow, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	oldAssertion := signClientEdAssertion(t, priv1, "k1", jwtReg.ClientID, in.URL, "j-old-key", dbNow)
	v := url.Values{
		"grant_type":            {"client_credentials"},
		"client_id":             {jwtReg.ClientID},
		"client_assertion_type": {oauth.AssertionTypeJWTBearer},
		"client_assertion":      {oldAssertion},
	}
	if st, _, _ = clientRawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", v.Encode()); st != http.StatusUnauthorized {
		t.Fatalf("old key assertion after rotate = %d, want 401", st)
	}
	newAssertion := signClientEdAssertion(t, priv2, "k2", jwtReg.ClientID, in.URL, "j-new-key", dbNow)
	v.Set("client_assertion", newAssertion)
	if st, _, raw = clientRawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", v.Encode()); st != http.StatusOK {
		t.Fatalf("new key assertion after rotate = %d (%s), want 200", st, safeErrCode(raw))
	}
}

func TestRule_identity_67_RotationReplacesRegToken(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	reg := registerSecretAgent(t, in, "rot-reg-67")
	body := fmt.Sprintf(`{"client_id":%q}`, reg.ClientID)

	st, _, raw1 := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
		body, "Authorization", "Bearer "+reg.RegistrationAccessToken)
	if st != http.StatusOK {
		t.Fatalf("first rotation = %d (%s), want 200", st, safeErrCode(raw1))
	}
	var rot1 updClientRegResp
	if err := json.Unmarshal(raw1, &rot1); err != nil {
		t.Fatal(err)
	}

	// First reg token no longer works.
	st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
		body, "Authorization", "Bearer "+reg.RegistrationAccessToken)
	if st != http.StatusUnauthorized || !strings.Contains(string(raw), `"invalid_client"`) {
		t.Fatalf("first reg token after rotation = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}

	// Returned reg token works for a second rotation.
	st, _, raw2 := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
		body, "Authorization", "Bearer "+rot1.RegistrationAccessToken)
	if st != http.StatusOK {
		t.Fatalf("second rotation = %d (%s), want 200", st, safeErrCode(raw2))
	}
}

func TestUpdateClient_TokenOfAnotherIdentity(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	a := registerSecretAgent(t, in, "upd-agent-a")
	b := registerSecretAgent(t, in, "upd-agent-b")

	st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+a.ClientID, "application/json",
		fmt.Sprintf(`{"client_id":%q}`, a.ClientID), "Authorization", "Bearer "+b.RegistrationAccessToken)
	if st != http.StatusUnauthorized || !strings.Contains(string(raw), `"invalid_client"`) {
		t.Fatalf("agent B token on agent A = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}
	// Neither agent changed: both original secrets still obtain tokens.
	_ = issueBasicToken(t, in, a.ClientID, a.ClientSecret)
	_ = issueBasicToken(t, in, b.ClientID, b.ClientSecret)
}

func TestUpdateClient_FailuresAreAlike(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	liveA := registerSecretAgent(t, in, "alike-upd-a")
	liveB := registerSecretAgent(t, in, "alike-upd-b")
	retired := registerSecretAgent(t, in, "alike-upd-ret")
	revoked := registerSecretAgent(t, in, "alike-upd-rev")

	p := in.Store.Dialect().Placeholder
	if _, err := in.Store.SQL().ExecContext(t.Context(),
		"UPDATE identities SET retired_at = "+in.Store.Dialect().Now()+" WHERE name = "+p(1), retired.ClientID); err != nil { //nolint:gosec // dialect text and placeholder only; name is bound
		t.Fatal(err)
	}
	// Rotate revoked once so its original reg token is revoked.
	st, _, _ := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+revoked.ClientID, "application/json",
		fmt.Sprintf(`{"client_id":%q}`, revoked.ClientID), "Authorization", "Bearer "+revoked.RegistrationAccessToken)
	if st != http.StatusOK {
		t.Fatalf("seed revoked reg token = %d, want 200", st)
	}

	normHdr := func(h http.Header) http.Header {
		c := h.Clone()
		c.Del("Date")
		c.Del("X-Request-Id")
		return c
	}

	cases := []struct {
		name     string
		clientID string
		bearer   string
	}{
		{"unknown client_id", "no-such-client-xyz", liveA.RegistrationAccessToken},
		{"invalid client_id with NUL", "pai%00", liveA.RegistrationAccessToken},
		{"retired identity", retired.ClientID, retired.RegistrationAccessToken},
		{"another agent token", liveA.ClientID, liveB.RegistrationAccessToken},
		{"revoked token", revoked.ClientID, revoked.RegistrationAccessToken},
	}

	var baseSt int
	var baseHdr http.Header
	var baseBody []byte
	for i, tc := range cases {
		st, hdr, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+tc.clientID, "application/json",
			fmt.Sprintf(`{"client_id":%q}`, tc.clientID), "Authorization", "Bearer "+tc.bearer)
		if st != http.StatusUnauthorized || !strings.Contains(string(raw), `"invalid_client"`) {
			t.Fatalf("%s: got %d (%s), want 401 invalid_client", tc.name, st, safeErrCode(raw))
		}
		nh := normHdr(hdr)
		if i == 0 {
			baseSt, baseHdr, baseBody = st, nh, raw
			continue
		}
		if st != baseSt || !bytes.Equal(raw, baseBody) || fmt.Sprint(nh) != fmt.Sprint(baseHdr) {
			t.Fatalf("%s differs from %s: got (%d, %v, %s), want (%d, %v, %s)",
				tc.name, cases[0].name, st, nh, safeErrCode(raw), baseSt, baseHdr, safeErrCode(baseBody))
		}
	}
}

func TestUpdateClient_NonJSONRefused(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	reg := registerSecretAgent(t, in, "nonjson-upd")
	for _, tc := range []struct {
		name string
		ct   string
		body string
	}{
		{"text/plain", "text/plain", fmt.Sprintf(`{"client_id":%q}`, reg.ClientID)},
		{"form", "application/x-www-form-urlencoded", "client_id=" + reg.ClientID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+reg.ClientID, tc.ct, tc.body,
				"Authorization", "Bearer "+reg.RegistrationAccessToken)
			if st != http.StatusBadRequest || !strings.Contains(string(raw), `"invalid_request"`) {
				t.Fatalf("%s = %d (%s), want 400 invalid_request", tc.name, st, safeErrCode(raw))
			}
		})
	}
	// Nothing changed: original secret and original reg token still work.
	_ = issueBasicToken(t, in, reg.ClientID, reg.ClientSecret)
}

func TestUpdateClient_ConcurrentRotations(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.RateAuthPerMinute = 200
	})

	// 1. Forced order via hook.Pause at identity.update_client.before_lock.
	forced := registerSecretAgent(t, a, "conc-rot-forced")
	body := fmt.Sprintf(`{"client_id":%q}`, forced.ClientID)

	reached, release := hook.Pause(t, "identity.update_client.before_lock")
	resA := make(chan int, 1)
	go func() {
		st, _, _ := clientRawReq(t, a, http.MethodPut, "/oauth/register/"+forced.ClientID, "application/json",
			body, "Authorization", "Bearer "+forced.RegistrationAccessToken)
		resA <- st
	}()
	select {
	case <-reached:
	case st := <-resA:
		t.Fatalf("replica A finished before hook: %d", st)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for identity.update_client.before_lock")
	}

	// Replica B completes rotation with 200 while A is paused.
	stB, _, rawB := clientRawReq(t, b, http.MethodPut, "/oauth/register/"+forced.ClientID, "application/json",
		body, "Authorization", "Bearer "+forced.RegistrationAccessToken)
	if stB != http.StatusOK {
		release()
		t.Fatalf("replica B rotation = %d (%s), want 200", stB, safeErrCode(rawB))
	}
	var rotB updClientRegResp
	if err := json.Unmarshal(rawB, &rotB); err != nil {
		release()
		t.Fatal(err)
	}

	release()
	if stA := <-resA; stA != http.StatusUnauthorized {
		t.Fatalf("replica A after release = %d, want 401 invalid_client", stA)
	}
	// Replica B's secret still works (A changed nothing).
	_ = issueBasicToken(t, a, forced.ClientID, rotB.ClientSecret)

	// 2. 20 unsynchronized rounds across both replicas.
	for round := range 20 {
		reg := registerSecretAgent(t, a, fmt.Sprintf("conc-rot-%02d", round))
		rbody := fmt.Sprintf(`{"client_id":%q}`, reg.ClientID)
		var wg sync.WaitGroup
		statuses := make([]int, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			statuses[0], _, _ = clientRawReq(t, a, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
				rbody, "Authorization", "Bearer "+reg.RegistrationAccessToken)
		}()
		go func() {
			defer wg.Done()
			statuses[1], _, _ = clientRawReq(t, b, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
				rbody, "Authorization", "Bearer "+reg.RegistrationAccessToken)
		}()
		wg.Wait()

		okCount, unauthCount := 0, 0
		for _, s := range statuses {
			switch s {
			case http.StatusOK:
				okCount++
			case http.StatusUnauthorized:
				unauthCount++
			default:
				t.Fatalf("round %d: unexpected status %d (statuses=%v)", round, s, statuses)
			}
		}
		if okCount != 1 || unauthCount != 1 {
			t.Fatalf("round %d: statuses = %v, want one 200 and one 401", round, statuses)
		}
		p := a.Store.Dialect().Placeholder
		var liveCreds, liveRegs int
		if err := a.Store.SQL().QueryRowContext(t.Context(),
			"SELECT count(*) FROM credentials c JOIN identities i ON i.id = c.live_identity_id WHERE i.name = "+p(1),
			reg.ClientID).Scan(&liveCreds); err != nil || liveCreds != 1 {
			t.Fatalf("round %d: live creds = %d (err=%v), want 1", round, liveCreds, err)
		}
		if err := a.Store.SQL().QueryRowContext(t.Context(),
			"SELECT count(*) FROM reg_tokens r JOIN identities i ON i.id = r.live_identity_id WHERE i.name = "+p(1),
			reg.ClientID).Scan(&liveRegs); err != nil || liveRegs != 1 {
			t.Fatalf("round %d: live reg_tokens = %d (err=%v), want 1", round, liveRegs, err)
		}
	}
}

func TestUpdateClient_FailedAttemptsRateLimited(t *testing.T) {
	in := apitest.StartRealWithAddressLimit(t, 100, func(c *config.Config) {
		c.RateAuthPerMinute = 5
	})
	agA := registerSecretAgent(t, in, "rl-upd-a")
	agB := registerSecretAgent(t, in, "rl-upd-b")
	bodyA := fmt.Sprintf(`{"client_id":%q}`, agA.ClientID)
	bodyB := fmt.Sprintf(`{"client_id":%q}`, agB.ClientID)

	for i := range 5 {
		st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+agA.ClientID, "application/json",
			bodyA, "Authorization", "Bearer "+agB.RegistrationAccessToken)
		if st != http.StatusUnauthorized || !strings.Contains(string(raw), `"invalid_client"`) {
			t.Fatalf("attempt %d = %d (%s), want 401 invalid_client", i+1, st, safeErrCode(raw))
		}
	}
	// 6th request with agA's valid reg token is blocked by per-(client_id, addr) Attempts -> 429.
	st, hdr, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+agA.ClientID, "application/json",
		bodyA, "Authorization", "Bearer "+agA.RegistrationAccessToken)
	if st != http.StatusTooManyRequests || hdr.Get("Retry-After") == "" || hdr.Get("Cache-Control") != "no-store" || !strings.Contains(string(raw), `"temporarily_unavailable"`) {
		t.Fatalf("6th updateClient = %d hdr=%v (%s), want 429 temporarily_unavailable with Retry-After", st, hdr, safeErrCode(raw))
	}
	// Different client_id from same source address still succeeds.
	st, _, raw = clientRawReq(t, in, http.MethodPut, "/oauth/register/"+agB.ClientID, "application/json",
		bodyB, "Authorization", "Bearer "+agB.RegistrationAccessToken)
	if st != http.StatusOK {
		t.Fatalf("other client_id from same address = %d (%s), want 200", st, safeErrCode(raw))
	}
}

func TestRule_identity_26_Revoke(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	agA := registerSecretAgent(t, in, "rev-ag-a")
	agB := registerSecretAgent(t, in, "rev-ag-b")
	tokA := issueBasicToken(t, in, agA.ClientID, agA.ClientSecret)

	// Revoke with NO client authentication: possession alone revokes the server token.
	foundSt, foundHdr, foundRaw := clientRawReq(t, in, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded",
		"token="+url.QueryEscape(tokA))
	if foundSt != http.StatusOK || len(foundRaw) != 0 || foundHdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("revoke server token = (%d, cc=%q, %s), want (200, no-store, empty)", foundSt, foundHdr.Get("Cache-Control"), safeErrCode(foundRaw))
	}
	normRevokeHdr := func(h http.Header) http.Header {
		c := h.Clone()
		c.Del("Date")
		c.Del("X-Request-Id")
		return c
	}
	wantFoundHdr := normRevokeHdr(foundHdr)
	if st, _, _ := clientRawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tokA); st != http.StatusUnauthorized {
		t.Fatalf("whoami after revoke = %d, want 401", st)
	}

	// Expired token, unknown token, own secret, own reg token, another agent's secret & reg token:
	// each answers identical 200 status, headers, and empty body and changes nothing.
	expTok := issueBasicToken(t, in, agA.ClientID, agA.ClientSecret)
	p := in.Store.Dialect().Placeholder
	if _, err := in.Store.SQL().ExecContext(t.Context(),
		"UPDATE server_tokens SET expires_at = "+in.Store.Dialect().NowPlusMillis(p(1))+" WHERE token_hash = "+p(2), //nolint:gosec // dialect text and placeholders only; values are bound
		int64(-5000), credential.Hash(expTok)); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		val  string
	}{
		{"unknown", "amtok_0000000000000000000000000000000000000000000"},
		{"non-server-form", "not-a-token"},
		{"expired", expTok},
		{"own secret", agA.ClientSecret},
		{"own reg token", agA.RegistrationAccessToken},
		{"other agent secret", agB.ClientSecret},
		{"other agent reg token", agB.RegistrationAccessToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, hdr, raw := clientRawReq(t, in, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded",
				"token="+url.QueryEscape(tc.val))
			if st != foundSt || !bytes.Equal(raw, foundRaw) || fmt.Sprint(normRevokeHdr(hdr)) != fmt.Sprint(wantFoundHdr) {
				t.Fatalf("revoke(%s) = (%d, %v, %s), want identical to found (%d, %v, %s)",
					tc.name, st, normRevokeHdr(hdr), safeErrCode(raw), foundSt, wantFoundHdr, safeErrCode(foundRaw))
			}
		})
	}
	// Secrets and reg tokens of both agents still work!
	_ = issueBasicToken(t, in, agA.ClientID, agA.ClientSecret)
	_ = issueBasicToken(t, in, agB.ClientID, agB.ClientSecret)
}

func TestRevokeToken_TokenTypeHint(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	ag := registerSecretAgent(t, in, "rev-hint")

	// RFC 7009 section 2.2 / ADR 0005 Decision 50: any token_type_hint within
	// the 64-byte bound (empty included) is ignored and revokes the token.
	for _, tc := range []struct {
		name string
		hint string
	}{
		{"refresh_token", "refresh_token"},
		{"empty", ""},
		{"arbitrary", "custom_hint"},
		{"max_bound_64", strings.Repeat("a", 64)},
		{"access_token", "access_token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tok := issueBasicToken(t, in, ag.ClientID, ag.ClientSecret)
			st, _, raw := clientRawReq(t, in, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded",
				url.Values{"token": {tok}, "token_type_hint": {tc.hint}}.Encode())
			if st != http.StatusOK || len(raw) != 0 {
				t.Fatalf("token_type_hint=%q = %d (%s), want 200 empty", tc.hint, st, safeErrCode(raw))
			}
			if st, _, _ := clientRawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tok); st != http.StatusUnauthorized {
				t.Fatalf("whoami after revoke with hint %q = %d, want 401", tc.hint, st)
			}
		})
	}

	// A hint over the 64-byte form bound stays 400 invalid_request and leaves
	// the token valid.
	t.Run("over_bound_65", func(t *testing.T) {
		tok := issueBasicToken(t, in, ag.ClientID, ag.ClientSecret)
		st, hdr, raw := clientRawReq(t, in, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded",
			url.Values{"token": {tok}, "token_type_hint": {strings.Repeat("a", 65)}}.Encode())
		if st != http.StatusBadRequest || hdr.Get("Cache-Control") != "no-store" || safeErrCode(raw) != "invalid_request" {
			t.Fatalf("over-bound hint = %d cc=%q (%s), want 400 no-store invalid_request", st, hdr.Get("Cache-Control"), safeErrCode(raw))
		}
		if st, _, _ := clientRawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tok); st != http.StatusOK {
			t.Fatalf("token unexpectedly revoked after over-bound hint: whoami = %d, want 200", st)
		}
	})
}

// TestRevokeToken_DoesNotPurgeExpiredJTIs pins ADR 0005 Decision 27 (#138):
// POST /oauth/revoke records the client assertion's jti (refusing replays) but
// does not run PurgeJTIs; an expired assertion_jtis row survives revocation and
// is swept on POST /oauth/token.
func TestRevokeToken_DoesNotPurgeExpiredJTIs(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	edK := genAPIEdKey(t, "rev-np-k1")
	agentID := seedJWTAgentWithKeys(t, in, "rev-np-jwt", []credential.JWK{edK.jwk})
	tokOwner := registerSecretAgent(t, in, "rev-np-holder")
	tok1 := issueBasicToken(t, in, tokOwner.ClientID, tokOwner.ClientSecret)
	tok2 := issueBasicToken(t, in, tokOwner.ClientID, tokOwner.ClientSecret)

	dbNow, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p := in.Store.Dialect().Placeholder
	if _, err := in.Store.SQL().ExecContext(t.Context(),
		"INSERT INTO assertion_jtis (identity_id, jti, expires_at) VALUES ("+p(1)+", "+p(2)+", "+p(3)+")", //nolint:gosec // dialect placeholders only; values are bound
		agentID, "rev-np-expired", dbNow.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	expiredCount := func() int {
		var n int
		if err := in.Store.SQL().QueryRowContext(t.Context(),
			"SELECT count(*) FROM assertion_jtis WHERE identity_id = "+p(1)+" AND jti = "+p(2),
			agentID, "rev-np-expired").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Authenticated POST /oauth/revoke succeeds, revokes tok1, and leaves the
	// expired assertion_jtis row intact.
	revAssert := signAPIEd(`{"alg":"EdDSA","kid":"rev-np-k1"}`, mustMarshalAPI(t, map[string]any{
		"iss": "rev-np-jwt", "sub": "rev-np-jwt", "aud": in.URL,
		"iat": dbNow.Unix(), "exp": dbNow.Add(2 * time.Minute).Unix(), "jti": "rev-np-jti-1",
	}), edK.priv)
	st, _, raw := clientRawReq(t, in, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded",
		url.Values{
			"token":                 {tok1},
			"client_id":             {"rev-np-jwt"},
			"client_assertion_type": {oauth.AssertionTypeJWTBearer},
			"client_assertion":      {revAssert},
		}.Encode())
	if st != http.StatusOK || len(raw) != 0 {
		t.Fatalf("authenticated revoke = %d (%s), want 200 empty", st, safeErrCode(raw))
	}
	if st, _, _ := clientRawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tok1); st != http.StatusUnauthorized {
		t.Fatalf("whoami(tok1) after revoke = %d, want 401", st)
	}
	if n := expiredCount(); n != 1 {
		t.Fatalf("expired assertion_jtis count after /oauth/revoke = %d, want 1 (purge is token-endpoint only)", n)
	}

	// Replaying the same assertion on POST /oauth/revoke is still refused with
	// 401 invalid_client and does not revoke tok2 (proving recording stayed active).
	st, hdr, raw := clientRawReq(t, in, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded",
		url.Values{
			"token":                 {tok2},
			"client_id":             {"rev-np-jwt"},
			"client_assertion_type": {oauth.AssertionTypeJWTBearer},
			"client_assertion":      {revAssert},
		}.Encode())
	if st != http.StatusUnauthorized || hdr.Get("Cache-Control") != "no-store" || safeErrCode(raw) != "invalid_client" {
		t.Fatalf("replayed revoke assertion = %d cc=%q (%s), want 401 no-store invalid_client", st, hdr.Get("Cache-Control"), safeErrCode(raw))
	}
	if st, _, _ := clientRawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tok2); st != http.StatusOK {
		t.Fatalf("whoami(tok2) after replayed revoke = %d, want 200", st)
	}

	// Control: a fresh assertion on POST /oauth/token sweeps the exact same
	// expired row to 0.
	tokAssert := signAPIEd(`{"alg":"EdDSA","kid":"rev-np-k1"}`, mustMarshalAPI(t, map[string]any{
		"iss": "rev-np-jwt", "sub": "rev-np-jwt", "aud": in.URL,
		"iat": dbNow.Unix(), "exp": dbNow.Add(2 * time.Minute).Unix(), "jti": "rev-np-jti-2",
	}), edK.priv)
	st, _, raw = clientRawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		assertionForm("rev-np-jwt", oauth.AssertionTypeJWTBearer, tokAssert))
	if st != http.StatusOK {
		t.Fatalf("control /oauth/token = %d (%s), want 200", st, safeErrCode(raw))
	}
	if n := expiredCount(); n != 0 {
		t.Fatalf("expired assertion_jtis count after control /oauth/token = %d, want 0", n)
	}
}

func TestRule_identity_28_ReplayAcrossEndpoints(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.PublicBaseURL = "https://mesh.example"
		c.RateAuthPerMinute = 100
	})
	if a.Issuer != b.Issuer {
		t.Fatal("replay test requires both replicas to accept the same audience")
	}
	k, priv := genClientEdKey(t, "xep-k1")
	reg := registerJWTAgent(t, a, "xep-jwt", k)
	secAg := registerSecretAgent(t, a, "xep-holder")

	dbNow, err := a.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	tokenForm := func(assertion string) string {
		return url.Values{
			"grant_type":            {"client_credentials"},
			"client_id":             {reg.ClientID},
			"client_assertion_type": {oauth.AssertionTypeJWTBearer},
			"client_assertion":      {assertion},
		}.Encode()
	}
	revokeForm := func(tok, assertion string) string {
		return url.Values{
			"token":                 {tok},
			"client_id":             {reg.ClientID},
			"client_assertion_type": {oauth.AssertionTypeJWTBearer},
			"client_assertion":      {assertion},
		}.Encode()
	}
	countTokens := func() int {
		var n int
		p := a.Store.Dialect().Placeholder
		if err := a.Store.SQL().QueryRowContext(t.Context(),
			"SELECT count(*) FROM server_tokens t JOIN identities i ON i.id = t.identity_id WHERE i.name = "+p(1),
			reg.ClientID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Case 1: revoke on A, then token on B -> 200 then 401 invalid_client, 0 new token rows.
	t1 := issueBasicToken(t, a, secAg.ClientID, secAg.ClientSecret)
	a1 := signClientEdAssertion(t, priv, "xep-k1", reg.ClientID, a.Issuer, "xep-jti-1", dbNow)
	if st, _, raw := clientRawReq(t, a, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded", revokeForm(t1, a1)); st != http.StatusOK {
		t.Fatalf("case 1 revoke = %d (%s), want 200", st, safeErrCode(raw))
	}
	if st, _, raw := clientRawReq(t, b, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", tokenForm(a1)); st != http.StatusUnauthorized || !strings.Contains(string(raw), `"invalid_client"`) {
		t.Fatalf("case 1 replay on token = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}
	if n := countTokens(); n != 0 {
		t.Fatalf("case 1 jwt token rows = %d, want 0", n)
	}

	// Case 2: token on A, then revoke on B -> 200 then 401 invalid_client, target token NOT revoked.
	t2 := issueBasicToken(t, a, secAg.ClientID, secAg.ClientSecret)
	a2 := signClientEdAssertion(t, priv, "xep-k1", reg.ClientID, a.Issuer, "xep-jti-2", dbNow)
	if st, _, raw := clientRawReq(t, a, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", tokenForm(a2)); st != http.StatusOK {
		t.Fatalf("case 2 token = %d (%s), want 200", st, safeErrCode(raw))
	}
	if st, _, raw := clientRawReq(t, b, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded", revokeForm(t2, a2)); st != http.StatusUnauthorized || !strings.Contains(string(raw), `"invalid_client"`) {
		t.Fatalf("case 2 replay on revoke = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}
	if st, _, _ := clientRawReq(t, a, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+t2); st != http.StatusOK {
		t.Fatalf("case 2 target token unexpectedly revoked: whoami = %d", st)
	}

	// Case 3: revoke on A, then revoke on B -> 200 then 401 invalid_client.
	t3 := issueBasicToken(t, a, secAg.ClientID, secAg.ClientSecret)
	a3 := signClientEdAssertion(t, priv, "xep-k1", reg.ClientID, a.Issuer, "xep-jti-3", dbNow)
	if st, _, raw := clientRawReq(t, a, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded", revokeForm(t3, a3)); st != http.StatusOK {
		t.Fatalf("case 3 first revoke = %d (%s), want 200", st, safeErrCode(raw))
	}
	if st, _, raw := clientRawReq(t, b, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded", revokeForm(t3, a3)); st != http.StatusUnauthorized || !strings.Contains(string(raw), `"invalid_client"`) {
		t.Fatalf("case 3 second revoke = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}

	// Case 4: revoke with a token value that revokes nothing on A, then token on B -> 200 then 401, no new token row.
	beforeCount := countTokens()
	a4 := signClientEdAssertion(t, priv, "xep-k1", reg.ClientID, a.Issuer, "xep-jti-4", dbNow)
	if st, _, raw := clientRawReq(t, a, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded", revokeForm("does-not-revoke-anything", a4)); st != http.StatusOK {
		t.Fatalf("case 4 noop revoke = %d (%s), want 200", st, safeErrCode(raw))
	}
	if st, _, raw := clientRawReq(t, b, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", tokenForm(a4)); st != http.StatusUnauthorized || !strings.Contains(string(raw), `"invalid_client"`) {
		t.Fatalf("case 4 replay on token = %d (%s), want 401 invalid_client", st, safeErrCode(raw))
	}
	if afterCount := countTokens(); afterCount != beforeCount {
		t.Fatalf("case 4 jwt token rows grew from %d to %d", beforeCount, afterCount)
	}

	// A new assertion with the same audience must authenticate on replica B.
	// This rules out a 401 caused by a mismatched audience.
	fresh := signClientEdAssertion(t, priv, "xep-k1", reg.ClientID, a.Issuer, "xep-control", dbNow)
	if st, _, raw := clientRawReq(t, b, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", tokenForm(fresh)); st != http.StatusOK {
		t.Fatalf("fresh assertion on replica B = %d (%s), want 200", st, safeErrCode(raw))
	}
}

func TestRule_identity_26_PresentedAuthMustPass(t *testing.T) {
	in := apitest.StartRealWithAddressLimit(t, 100, func(c *config.Config) {
		c.RateAuthPerMinute = 5
	})
	ag := registerSecretAgent(t, in, "rev-auth-fail")
	tok := issueBasicToken(t, in, ag.ClientID, ag.ClientSecret)

	// 5 requests with valid server token and wrong Basic secret -> 401 invalid_client, token still works, attempts counted.
	for i := range 5 {
		st, _, raw := clientRawReq(t, in, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded",
			"token="+url.QueryEscape(tok), "Authorization", basicHeader(ag.ClientID, "amsec_wrong_secret_value"))
		if st != http.StatusUnauthorized || !strings.Contains(string(raw), `"invalid_client"`) {
			t.Fatalf("attempt %d = %d (%s), want 401 invalid_client", i+1, st, safeErrCode(raw))
		}
	}
	if st, _, _ := clientRawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tok); st != http.StatusOK {
		t.Fatalf("server token was revoked despite failed client auth: whoami = %d", st)
	}
	// 6th request with valid Basic secret is blocked by per-(client_id, addr) Attempts -> 429.
	st, hdr, raw := clientRawReq(t, in, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded",
		"token="+url.QueryEscape(tok), "Authorization", basicHeader(ag.ClientID, ag.ClientSecret))
	if st != http.StatusTooManyRequests || hdr.Get("Retry-After") == "" || !strings.Contains(string(raw), `"temporarily_unavailable"`) {
		t.Fatalf("6th revoke attempt = %d hdr=%v (%s), want 429 temporarily_unavailable", st, hdr, safeErrCode(raw))
	}
}

func TestRule_identity_23_RevokedOnEveryReplica(t *testing.T) {
	a, b := apitest.StartRealPair(t)
	ag := registerSecretAgent(t, a, "rev-rep-23")
	tok := issueBasicToken(t, a, ag.ClientID, ag.ClientSecret)

	if st, _, _ := clientRawReq(t, b, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tok); st != http.StatusOK {
		t.Fatalf("whoami on B before revoke = %d, want 200", st)
	}
	if st, _, raw := clientRawReq(t, a, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded",
		"token="+url.QueryEscape(tok)); st != http.StatusOK {
		t.Fatalf("revoke on A = %d (%s), want 200", st, safeErrCode(raw))
	}
	if st, _, raw := clientRawReq(t, b, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tok); st != http.StatusUnauthorized || !strings.Contains(string(raw), `"unauthenticated"`) {
		t.Fatalf("whoami on B after revoke = %d (%s), want 401 unauthenticated", st, safeErrCode(raw))
	}
}

func TestRule_log_05_UpdateClient(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	reg := registerSecretAgent(t, in, "audit-upd-05")
	other := registerSecretAgent(t, in, "audit-upd-other")

	// Unauthorized attempt (wrong reg token -> 401 invalid_client) writes NO audit line.
	if st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
		fmt.Sprintf(`{"client_id":%q}`, reg.ClientID), "Authorization", "Bearer "+other.RegistrationAccessToken); st != http.StatusUnauthorized {
		t.Fatalf("unauthorized updateClient = %d (%s), want 401", st, safeErrCode(raw))
	}
	for line := range strings.SplitSeq(in.LogText(), "\n") {
		if strings.Contains(line, `"audit":true`) && strings.Contains(line, `"update_client"`) {
			t.Fatalf("unauthorized updateClient wrote an audit line: %s", line)
		}
	}

	// Authorized attempt refused for method switch -> 400 invalid_client_metadata, audited (ADR 0005 Decision 34).
	if st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
		fmt.Sprintf(`{"client_id":%q,"token_endpoint_auth_method":"private_key_jwt"}`, reg.ClientID),
		"Authorization", "Bearer "+reg.RegistrationAccessToken); st != http.StatusBadRequest {
		t.Fatalf("refused method switch = %d (%s), want 400", st, safeErrCode(raw))
	}

	// Successful rotation -> 200 ok, audited.
	st, _, raw := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+reg.ClientID, "application/json",
		fmt.Sprintf(`{"client_id":%q}`, reg.ClientID), "Authorization", "Bearer "+reg.RegistrationAccessToken)
	if st != http.StatusOK {
		t.Fatalf("updateClient = %d (%s), want 200", st, safeErrCode(raw))
	}
	var rot updClientRegResp
	if err := json.Unmarshal(raw, &rot); err != nil {
		t.Fatal(err)
	}

	logs := in.LogText()
	for _, secretVal := range []string{reg.ClientSecret, reg.RegistrationAccessToken, rot.ClientSecret, rot.RegistrationAccessToken} {
		if strings.Contains(logs, secretVal) {
			t.Fatalf("updateClient logs leaked a secret")
		}
	}
	var foundRefused, foundOK int
	for line := range strings.SplitSeq(logs, "\n") {
		if !strings.Contains(line, `"audit":true`) || !strings.Contains(line, `"update_client"`) || !strings.Contains(line, reg.ClientID) {
			continue
		}
		if strings.Contains(line, `"outcome":"invalid_client_metadata"`) {
			foundRefused++
		}
		if strings.Contains(line, `"outcome":"ok"`) {
			foundOK++
		}
	}
	if foundRefused != 1 || foundOK != 1 {
		t.Fatalf("update_client audit counts: refused=%d ok=%d, want 1 and 1", foundRefused, foundOK)
	}
}

func TestOAuth_SecretsNeverLogged(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.LogLevel = slog.LevelDebug
		c.RateAuthPerMinute = 200
		c.Registration = config.RegistrationEnrollment
	})
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())

	// Create an enrollment token for /oauth/register success path.
	st, _, raw := clientRawReq(t, in, http.MethodPost, "/v1/enrollment-tokens", "application/json",
		`{"uses":2}`, "Authorization", "Bearer "+adm.Token)
	if st != http.StatusCreated {
		t.Fatalf("createEnrollmentToken = %d (%s), want 201", st, safeErrCode(raw))
	}
	var enr struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &enr); err != nil {
		t.Fatal(err)
	}

	const (
		sentinelBasicBad   = "amsec_SENTINEL_BASIC_BAD_SECRET_VALUE_000000000001"
		sentinelBearerBad  = "amreg_SENTINEL_BEARER_BAD_TOKEN_VALUE_000000000002" //nolint:gosec // test sentinel value, not a credential
		sentinelEnrollBad  = "amenr_SENTINEL_ENROLL_BAD_TOKEN_VALUE_000000000003"
		sentinelAssertBad  = "eyJhbGciOiJFZERTQSJ9.eyJpc3MiOiJTRU5USU5FTF9BU1NFUlRfQkFEIn0.SENTINEL_ASSERT_SIG_004"
		sentinelRevokeBad  = "amtok_SENTINEL_REVOKE_BAD_TOKEN_VALUE_000000000005"
		sentinelSubjectTok = "SENTINEL_SUBJECT_TOKEN_VALUE_000000000000000000006"
	)

	sentinels := []string{
		enr.Token,
		sentinelBasicBad,
		sentinelBearerBad,
		sentinelEnrollBad,
		sentinelAssertBad,
		sentinelRevokeBad,
		sentinelSubjectTok,
	}

	// 1. /oauth/register: success (secret client + jwt client) and refusal.
	nologSec := in.Env.Unique("nolog-sec")
	nologJWT := in.Env.Unique("nolog-jwt")
	st, _, raw = clientRawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		fmt.Sprintf(`{"client_name":%q,"token_endpoint_auth_method":"client_secret_basic"}`, nologSec),
		"Authorization", "Bearer "+enr.Token)
	if st != http.StatusCreated {
		t.Fatalf("register secret = %d (%s)", st, safeErrCode(raw))
	}
	var secReg updClientRegResp
	_ = json.Unmarshal(raw, &secReg)
	sentinels = append(sentinels, secReg.ClientSecret, secReg.RegistrationAccessToken)

	k1, priv1 := genClientEdKey(t, "nl-k1")
	jwtRegBody, _ := json.Marshal(map[string]any{ //nolint:gosec // OAuth 2.0 auth method name, not a credential
		"client_name":                nologJWT,
		"token_endpoint_auth_method": "private_key_jwt",
		"jwks":                       map[string]any{"keys": []map[string]any{jwkJSONMap(k1)}},
	})
	st, _, raw = clientRawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		string(jwtRegBody), "Authorization", "Bearer "+enr.Token)
	if st != http.StatusCreated {
		t.Fatalf("register jwt = %d (%s)", st, safeErrCode(raw))
	}
	var jwtReg updClientRegResp
	_ = json.Unmarshal(raw, &jwtReg)
	sentinels = append(sentinels, jwtReg.RegistrationAccessToken)

	// Refusal on /oauth/register.
	_, _, refReg := clientRawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"nolog-bad"}`, "Authorization", "Bearer "+sentinelEnrollBad)

	// 2. /oauth/token: Basic success, JWT success, Basic refusal, JWT refusal, subject_token 501.
	tokBasic := issueBasicToken(t, in, secReg.ClientID, secReg.ClientSecret)
	sentinels = append(sentinels, tokBasic)

	dbNow, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	goodAssert := signClientEdAssertion(t, priv1, "nl-k1", jwtReg.ClientID, in.URL, "nolog-jti-1", dbNow)
	sentinels = append(sentinels, goodAssert)
	st, _, raw = clientRawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		url.Values{
			"grant_type":            {"client_credentials"},
			"client_id":             {jwtReg.ClientID},
			"client_assertion_type": {oauth.AssertionTypeJWTBearer},
			"client_assertion":      {goodAssert},
		}.Encode())
	if st != http.StatusOK {
		t.Fatalf("jwt issueToken = %d (%s)", st, safeErrCode(raw))
	}
	var jwtTok struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(raw, &jwtTok)
	sentinels = append(sentinels, jwtTok.AccessToken)

	_, _, refBasic := clientRawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials", "Authorization", basicHeader(secReg.ClientID, sentinelBasicBad))
	_, _, refAssert := clientRawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		url.Values{
			"grant_type":            {"client_credentials"},
			"client_id":             {jwtReg.ClientID},
			"client_assertion_type": {oauth.AssertionTypeJWTBearer},
			"client_assertion":      {sentinelAssertBad},
		}.Encode())
	_, _, refExchange := clientRawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		url.Values{
			"grant_type":         {"urn:ietf:params:oauth:grant-type:token-exchange"},
			"subject_token":      {sentinelSubjectTok},
			"subject_token_type": {"urn:ietf:params:oauth:token-type:id_token"},
		}.Encode())

	// 3. /oauth/register/{client_id}: success and refusal.
	st, _, raw = clientRawReq(t, in, http.MethodPut, "/oauth/register/"+secReg.ClientID, "application/json",
		fmt.Sprintf(`{"client_id":%q}`, secReg.ClientID), "Authorization", "Bearer "+secReg.RegistrationAccessToken)
	if st != http.StatusOK {
		t.Fatalf("updateClient = %d (%s)", st, safeErrCode(raw))
	}
	var rotSec updClientRegResp
	_ = json.Unmarshal(raw, &rotSec)
	sentinels = append(sentinels, rotSec.ClientSecret, rotSec.RegistrationAccessToken)

	_, _, refUpd := clientRawReq(t, in, http.MethodPut, "/oauth/register/"+secReg.ClientID, "application/json",
		fmt.Sprintf(`{"client_id":%q}`, secReg.ClientID), "Authorization", "Bearer "+sentinelBearerBad)

	// 4. /oauth/revoke: success (server token) and refusal (wrong Basic + bad token sentinel).
	_, _, refRevOk := clientRawReq(t, in, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded",
		"token="+url.QueryEscape(jwtTok.AccessToken))
	_, _, refRevBad := clientRawReq(t, in, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded",
		"token="+url.QueryEscape(sentinelRevokeBad), "Authorization", basicHeader(secReg.ClientID, sentinelBasicBad))

	// Check logs and every non-issuing response body against all sentinels.
	logs := in.LogText()
	refBodies := map[string]string{
		"register_refusal": string(refReg),
		"basic_refusal":    string(refBasic),
		"assert_refusal":   string(refAssert),
		"exchange_501":     string(refExchange),
		"update_refusal":   string(refUpd),
		"revoke_ok":        string(refRevOk),
		"revoke_refusal":   string(refRevBad),
	}
	for _, s := range sentinels {
		if s == "" {
			continue
		}
		if strings.Contains(logs, s) {
			t.Errorf("instance debug logs leaked sentinel of length %d", len(s))
		}
		for label, body := range refBodies {
			if strings.Contains(body, s) {
				t.Errorf("response %s leaked sentinel of length %d", label, len(s))
			}
		}
	}

	// Scan any test artifact files under AGENTMESH_TEST_OUT (if set) for sentinels.
	if outDir := os.Getenv("AGENTMESH_TEST_OUT"); outDir != "" {
		root, rerr := os.OpenRoot(outDir) //nolint:gosec // walking test's own AGENTMESH_TEST_OUT directory
		if rerr != nil {
			t.Fatalf("open AGENTMESH_TEST_OUT: %v", rerr)
		}
		defer func() { _ = root.Close() }()
		if err := fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			data, ferr := root.ReadFile(path)
			if ferr != nil {
				return ferr
			}
			for _, s := range sentinels {
				if s != "" && bytes.Contains(data, []byte(s)) {
					t.Errorf("artifact %s leaked sentinel of length %d", filepath.Base(path), len(s))
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("walk AGENTMESH_TEST_OUT: %v", err)
		}
	}
}
