//go:build apitest

package identity_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
)

type tokenResp struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int    `json:"expires_in"`
}

func basicHeader(clientID, secret string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(clientID)+":"+url.QueryEscape(secret)))
}

func seedSecretAgent(t *testing.T, in *apitest.Instance, name string) (id int64, rawSecret string) {
	t.Helper()
	ch := channels.NewStore(in.Store)
	del := storedelivery.NewStore(in.Store, ch, storedelivery.Options{Inboxes: true})
	ids := identities.NewStore(in.Store, identities.Seams{Inbox: del})
	if err := in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		created, err := ids.CreateAgent(t.Context(), tx, identities.NewAgent{
			Name:   name,
			Method: "client_secret_basic",
		})
		if err != nil {
			return err
		}
		id = created.View.ID()
		rawSecret = created.Secret.Reveal()
		return nil
	}); err != nil {
		t.Fatalf("seedSecretAgent(%s): %v", name, err)
	}
	return id, rawSecret
}

func seedJWTAgent(t *testing.T, in *apitest.Instance, name string) int64 {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ch := channels.NewStore(in.Store)
	del := storedelivery.NewStore(in.Store, ch, storedelivery.Options{Inboxes: true})
	ids := identities.NewStore(in.Store, identities.Seams{Inbox: del})
	var id int64
	if err := in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		created, err := ids.CreateAgent(t.Context(), tx, identities.NewAgent{
			Name:   name,
			Method: "private_key_jwt",
			Keys: []credential.JWK{{
				Kty: "OKP",
				Crv: "Ed25519",
				Alg: "EdDSA",
				Kid: "k1",
				X:   base64.RawURLEncoding.EncodeToString(pub),
			}},
		})
		if err != nil {
			return err
		}
		id = created.View.ID()
		return nil
	}); err != nil {
		t.Fatalf("seedJWTAgent(%s): %v", name, err)
	}
	return id
}

func TestRule_identity_21_ClientCredentialsBasic(t *testing.T) {
	in := apitest.StartReal(t)
	agentID, sec := seedSecretAgent(t, in, "basic-agent")

	st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials", "Authorization", basicHeader("basic-agent", sec))
	if st != http.StatusOK {
		t.Fatalf("issueToken: status = %d %s, want 200", st, raw)
	}
	if cc := hdr.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var tok tokenResp
	if err := json.Unmarshal(raw, &tok); err != nil {
		t.Fatalf("unmarshal token: %v (%s)", err, raw)
	}
	if tok.TokenType != "Bearer" || tok.ExpiresIn != 3600 {
		t.Fatalf("token response = %+v, want Bearer 3600", tok)
	}

	// Token is accepted by /v1/whoami.
	st, _, raw = rawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tok.AccessToken)
	if st != http.StatusOK {
		t.Fatalf("whoami: status = %d %s, want 200", st, raw)
	}
	var me struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &me); err != nil {
		t.Fatal(err)
	}
	if me.ID != agentID || me.Name != "basic-agent" {
		t.Fatalf("whoami = %+v, want id=%d name=basic-agent", me, agentID)
	}
}

func TestRule_identity_21_FailuresAreAlike(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	_, validSec := seedSecretAgent(t, in, "alive-agent")
	revokedID, revokedSec := seedSecretAgent(t, in, "revoked-agent")
	retiredID, retiredSec := seedSecretAgent(t, in, "retired-agent")
	_ = seedJWTAgent(t, in, "jwt-agent")

	ch := channels.NewStore(in.Store)
	del := storedelivery.NewStore(in.Store, ch, storedelivery.Options{Inboxes: true})
	ids := identities.NewStore(in.Store, identities.Seams{Inbox: del})
	if err := in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		if err := ids.RevokeCredentials(t.Context(), tx, revokedID); err != nil {
			return err
		}
		p := in.Store.Dialect().Placeholder
		_, err := tx.ExecContext(t.Context(), "UPDATE identities SET retired_at = "+in.Store.Dialect().Now()+" WHERE id = "+p(1), retiredID) //nolint:gosec // dialect text and placeholder only; id is bound
		return err
	}); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name, id, sec string
	}{
		{"unknown client", "does-not-exist", validSec},
		{"wrong secret", "alive-agent", "amsec_wrongsecretvalue"},
		{"revoked credential", "revoked-agent", revokedSec},
		{"retired identity", "retired-agent", retiredSec},
		{"private_key_jwt with basic", "jwt-agent", validSec},
	}

	stripVolatile := func(h http.Header) http.Header {
		out := h.Clone()
		out.Del("X-Request-Id")
		out.Del("Date")
		return out
	}

	var firstHdr http.Header
	var firstBody []byte
	for i, tc := range cases {
		st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials", "Authorization", basicHeader(tc.id, tc.sec))
		if st != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d %s, want 401", tc.name, st, raw)
		}
		clean := stripVolatile(hdr)
		if i == 0 {
			firstHdr = clean
			firstBody = raw
			if clean.Get("Content-Type") != "application/json" || clean.Get("Cache-Control") != "no-store" || !strings.Contains(string(raw), `"invalid_client"`) {
				t.Fatalf("%s: hdr=%v body=%s", tc.name, clean, raw)
			}
			continue
		}
		if !maps.EqualFunc(clean, firstHdr, slices.Equal) || !bytes.Equal(raw, firstBody) {
			t.Fatalf("%s differs from first failure: hdr=%v/%v body=%s/%s",
				tc.name, clean, firstHdr, raw, firstBody)
		}
	}
}

func TestRule_identity_22_TokenForm(t *testing.T) {
	in := apitest.StartReal(t)
	_, sec := seedSecretAgent(t, in, "form-agent")

	st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials", "Authorization", basicHeader("form-agent", sec))
	if st != http.StatusOK {
		t.Fatalf("status = %d %s, want 200", st, raw)
	}
	var tok tokenResp
	if err := json.Unmarshal(raw, &tok); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok.AccessToken, "amtok_") || len(tok.AccessToken) != 49 {
		t.Fatalf("access_token = %q (len=%d), want amtok_ 49 bytes", tok.AccessToken, len(tok.AccessToken))
	}
	p := in.Store.Dialect().Placeholder
	var storedHash string
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT token_hash FROM server_tokens WHERE token_hash = "+p(1), credential.Hash(tok.AccessToken)).Scan(&storedHash); err != nil {
		t.Fatalf("expected hashed token in server_tokens: %v", err)
	}
	var rawCount int
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM server_tokens WHERE token_hash = "+p(1), tok.AccessToken).Scan(&rawCount); err != nil {
		t.Fatal(err)
	}
	if rawCount != 0 {
		t.Fatal("raw token value was stored instead of hash")
	}
}

func TestRule_identity_24_AgentLifetime(t *testing.T) {
	for _, tc := range []struct {
		name    string
		minutes int
		wantSec int
	}{
		{"default_60m", 0, 3600},
		{"custom_5m", 5, 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mods []func(*config.Config)
			if tc.minutes > 0 {
				m := tc.minutes
				mods = append(mods, func(c *config.Config) {
					c.AgentTokenLifetime = time.Duration(m) * time.Minute
				})
			}
			in := apitest.StartReal(t, mods...)
			agentName := "life-" + strings.ReplaceAll(tc.name, "_", "-")
			_, sec := seedSecretAgent(t, in, agentName)

			before, err := in.Store.Now(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
				"grant_type=client_credentials", "Authorization", basicHeader(agentName, sec))
			if st != http.StatusOK {
				t.Fatalf("status = %d %s, want 200", st, raw)
			}
			var tok tokenResp
			if err := json.Unmarshal(raw, &tok); err != nil {
				t.Fatal(err)
			}
			if tok.ExpiresIn != tc.wantSec {
				t.Fatalf("expires_in = %d, want %d", tok.ExpiresIn, tc.wantSec)
			}

			st, _, raw = rawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tok.AccessToken)
			if st != http.StatusOK {
				t.Fatalf("whoami: %d %s", st, raw)
			}
			var me struct {
				ExpiresAt time.Time `json:"expires_at"`
			}
			if err := json.Unmarshal(raw, &me); err != nil {
				t.Fatal(err)
			}
			wantExp := before.Add(time.Duration(tc.wantSec) * time.Second)
			if diff := me.ExpiresAt.Sub(wantExp).Abs(); diff > time.Second {
				t.Fatalf("whoami expires_at = %v, want within 1s of %v (diff=%v)", me.ExpiresAt, wantExp, diff)
			}
		})
	}
}

func TestRule_identity_03_OneHolder(t *testing.T) {
	in := apitest.StartReal(t)
	agentID, sec := seedSecretAgent(t, in, "holder-agent")

	var toks [2]string
	for i := range 2 {
		st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials", "Authorization", basicHeader("holder-agent", sec))
		if st != http.StatusOK {
			t.Fatalf("token %d: %d %s", i, st, raw)
		}
		var tr tokenResp
		if err := json.Unmarshal(raw, &tr); err != nil {
			t.Fatal(err)
		}
		toks[i] = tr.AccessToken
	}
	if toks[0] == toks[1] {
		t.Fatal("two issued tokens were identical")
	}
	for i, tk := range toks {
		st, _, raw := rawReq(t, in, http.MethodGet, "/v1/whoami", "", "", "Authorization", "Bearer "+tk)
		if st != http.StatusOK {
			t.Fatalf("whoami %d: %d %s", i, st, raw)
		}
		var me struct {
			ID int64 `json:"id"`
		}
		if err := json.Unmarshal(raw, &me); err != nil {
			t.Fatal(err)
		}
		if me.ID != agentID {
			t.Fatalf("whoami %d id = %d, want %d", i, me.ID, agentID)
		}
	}
}

func TestRule_identity_08_ServerCannotAuthenticate(t *testing.T) {
	in := apitest.StartReal(t)
	st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials", "Authorization", basicHeader("server", "amsec_anything"))
	if st != http.StatusUnauthorized || !strings.Contains(string(raw), `"invalid_client"`) {
		t.Fatalf("server auth: %d %s, want 401 invalid_client", st, raw)
	}
}

func TestRule_api_13_TokenExchange(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	_, validSec := seedSecretAgent(t, in, "exch-agent")

	inputs := []struct {
		name, body, wantMember string
	}{
		{"grant_type token-exchange", "grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Atoken-exchange", "grant_type"},
		{"subject_token", "grant_type=client_credentials&subject_token=tok", "subject_token"},
		{"subject_token_type", "grant_type=client_credentials&subject_token_type=urn%3Aietf%3Aparams%3Aoauth%3Atoken-type%3Ajwt", "subject_token_type"},
	}
	auths := []struct {
		name, hdr string
	}{
		{"valid_creds", basicHeader("exch-agent", validSec)},
		{"invalid_creds", basicHeader("exch-agent", "amsec_wrong")},
	}

	var before int
	if err := in.Store.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM server_tokens").Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, a := range auths {
		for _, tc := range inputs {
			t.Run(a.name+"/"+tc.name, func(t *testing.T) {
				st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
					tc.body, "Authorization", a.hdr)
				if st != http.StatusNotImplemented {
					t.Fatalf("status = %d %s, want 501", st, raw)
				}
				code, _, _ := in.Problem(t, raw)
				if code != "not_implemented" {
					t.Fatalf("problem = (%q, %s), want not_implemented", code, raw)
				}
				var pd struct {
					Detail string `json:"detail"`
				}
				if err := json.Unmarshal(raw, &pd); err != nil {
					t.Fatalf("unmarshal problem detail: %v", err)
				}
				if !strings.Contains(pd.Detail, tc.wantMember) ||
					(tc.wantMember == "subject_token" && strings.Contains(pd.Detail, "subject_token_type")) {
					t.Fatalf("detail = %q, want exact member %q", pd.Detail, tc.wantMember)
				}
			})
		}
	}
	var after int
	if err := in.Store.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM server_tokens").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("token exchange refusals created %d tokens", after-before)
	}
}

func TestRule_api_32_FailedAttemptsPerClient(t *testing.T) {
	// Override AddressLimit to 100/min while keeping cfg.RateAuthPerMinute = 5
	// for oauth.Attempts, proving the wired per-(client_id, addr) limiter
	// independently of AddressLimit.
	in := apitest.StartRealWithAddressLimit(t, 100, func(c *config.Config) {
		c.RateAuthPerMinute = 5
		c.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("::1/128")}
	})
	_, secA := seedSecretAgent(t, in, "lim-a")
	_, secB := seedSecretAgent(t, in, "lim-b")

	// 5 failures for (lim-a, 203.0.113.10) answer 401 invalid_client.
	for i := range 5 {
		st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials",
			"Authorization", basicHeader("lim-a", "amsec_wrong"),
			"X-Forwarded-For", "203.0.113.10")
		if st != http.StatusUnauthorized || !strings.Contains(string(raw), `"invalid_client"`) {
			t.Fatalf("failure %d: %d %s, want 401 invalid_client", i+1, st, raw)
		}
	}

	// 6th attempt for (lim-a, 203.0.113.10) — even with its valid secret — is
	// 429 temporarily_unavailable with positive integer Retry-After.
	st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials",
		"Authorization", basicHeader("lim-a", secA),
		"X-Forwarded-For", "203.0.113.10")
	ra, raErr := strconv.Atoi(hdr.Get("Retry-After"))
	if st != http.StatusTooManyRequests || !strings.Contains(string(raw), `"temporarily_unavailable"`) ||
		hdr.Get("Cache-Control") != "no-store" || raErr != nil || ra < 1 {
		t.Fatalf("6th attempt: status=%d cc=%q retry-after=%q body=%s, want 429 with positive Retry-After",
			st, hdr.Get("Cache-Control"), hdr.Get("Retry-After"), raw)
	}

	// Another client_id (lim-b) from the EXACT SAME blocked source address still
	// gets 401 invalid_client on a wrong secret (proving (client_id, addr) key).
	st, _, raw = rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials",
		"Authorization", basicHeader("lim-b", "amsec_wrong"),
		"X-Forwarded-For", "203.0.113.10")
	if st != http.StatusUnauthorized || !strings.Contains(string(raw), `"invalid_client"`) {
		t.Fatalf("other client on same blocked address: %d %s, want 401 invalid_client", st, raw)
	}

	// Successes never count against the per-(client_id, addr) failure limit.
	for i := range 6 {
		st, _, raw = rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials",
			"Authorization", basicHeader("lim-b", secB),
			"X-Forwarded-For", "203.0.113.10")
		if st != http.StatusOK {
			t.Fatalf("success %d for lim-b on same address: %d %s, want 200", i+1, st, raw)
		}
	}

	// Same client_id (lim-a) from another source address is NOT locked out (no bucket per client_id alone).
	st, _, raw = rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials",
		"Authorization", basicHeader("lim-a", secA),
		"X-Forwarded-For", "203.0.113.11")
	if st != http.StatusOK {
		t.Fatalf("same client from other address: %d %s, want 200", st, raw)
	}
}

func TestIssueToken_GrantTypeAndMultiAuth(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
	})
	_, sec := seedSecretAgent(t, in, "gt-agent")

	var before int
	if err := in.Store.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM server_tokens").Scan(&before); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		body     string
		wantCode string
	}{
		{"unsupported grant_type", "grant_type=foo", "unsupported_grant_type"},
		{"missing grant_type", "", "invalid_request"},
		{"empty grant_type", "grant_type=", "invalid_request"},
		{"basic plus matching body client_id", "grant_type=client_credentials&client_id=gt-agent", "invalid_request"},
		{"basic plus differing body client_id", "grant_type=client_credentials&client_id=other-agent", "invalid_request"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
				tc.body, "Authorization", basicHeader("gt-agent", sec))
			if st != http.StatusBadRequest || hdr.Get("Cache-Control") != "no-store" || !strings.Contains(string(raw), `"`+tc.wantCode+`"`) {
				t.Fatalf("%s: status=%d cc=%q body=%s, want 400 %s", tc.name, st, hdr.Get("Cache-Control"), raw, tc.wantCode)
			}
		})
	}

	var after int
	if err := in.Store.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM server_tokens").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("refused grant_type/multi-auth requests created %d tokens", after-before)
	}
}

func TestRule_api_01_TokenUnavailable(t *testing.T) {
	in := apitest.StartReal(t)
	_, sec := seedSecretAgent(t, in, "outage-agent")

	in.Proxy.Stop()
	defer in.Proxy.Start()

	st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
		"grant_type=client_credentials", "Authorization", basicHeader("outage-agent", sec))
	if st != http.StatusServiceUnavailable {
		t.Fatalf("status = %d %s, want 503", st, raw)
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json (never problem+json)", ct)
	}
	if cc := hdr.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("body not JSON: %v (%s)", err, raw)
	}
	if m["error"] != "temporarily_unavailable" {
		t.Fatalf("error = %v, want temporarily_unavailable (body=%s)", m["error"], raw)
	}
	if _, hasCode := m["code"]; hasCode {
		t.Fatalf("answer is a problem document, not OAuth JSON: %s", raw)
	}
}

func TestToken_CredentialChangedBeforeInsert(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, in *apitest.Instance, ids *identities.Store, agentID int64) error
	}{
		{
			name: "rotated",
			mutate: func(_ *testing.T, in *apitest.Instance, ids *identities.Store, agentID int64) error {
				_, newHash, err := credential.New(credential.Secret)
				if err != nil {
					return err
				}
				return in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
					return ids.SetSecret(t.Context(), tx, agentID, newHash)
				})
			},
		},
		{
			name: "revoked_without_replacement",
			mutate: func(_ *testing.T, in *apitest.Instance, ids *identities.Store, agentID int64) error {
				return in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
					return ids.RevokeCredentials(t.Context(), tx, agentID)
				})
			},
		},
		{
			name: "retired",
			mutate: func(_ *testing.T, in *apitest.Instance, _ *identities.Store, agentID int64) error {
				p := in.Store.Dialect().Placeholder
				return in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
					_, err := tx.ExecContext(t.Context(),
						"UPDATE identities SET retired_at = "+in.Store.Dialect().Now()+" WHERE id = "+p(1), agentID) //nolint:gosec // dialect SQL fragments only; id is bound
					return err
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := apitest.StartReal(t)
			agentName := "race-" + strings.ReplaceAll(tc.name, "_", "-")
			agentID, sec := seedSecretAgent(t, in, agentName)

			reached, release := hook.Pause(t, "identity.token.before_lock")

			type res struct {
				status int
				body   []byte
			}
			ch := make(chan res, 1)
			go func() {
				st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded",
					"grant_type=client_credentials", "Authorization", basicHeader(agentName, sec))
				ch <- res{st, raw}
			}()

			select {
			case <-reached:
			case <-time.After(10 * time.Second):
				t.Fatal("did not reach identity.token.before_lock")
			}

			chStore := channels.NewStore(in.Store)
			del := storedelivery.NewStore(in.Store, chStore, storedelivery.Options{Inboxes: true})
			ids := identities.NewStore(in.Store, identities.Seams{Inbox: del})
			if err := tc.mutate(t, in, ids, agentID); err != nil {
				release()
				t.Fatalf("mutate (%s): %v", tc.name, err)
			}

			release()
			var got res
			select {
			case got = <-ch:
			case <-time.After(15 * time.Second):
				t.Fatal("timed out waiting for token request to complete after release")
			}
			if got.status != http.StatusUnauthorized || !strings.Contains(string(got.body), `"invalid_client"`) {
				t.Fatalf("%s before insert: %d %s, want 401 invalid_client", tc.name, got.status, got.body)
			}
			p := in.Store.Dialect().Placeholder
			var tokCount int
			if err := in.Store.SQL().QueryRowContext(t.Context(),
				"SELECT count(*) FROM server_tokens WHERE identity_id = "+p(1), agentID).Scan(&tokCount); err != nil {
				t.Fatal(err)
			}
			if tokCount != 0 {
				t.Fatalf("expected 0 tokens for %s agent, got %d", tc.name, tokCount)
			}
		})
	}
}
