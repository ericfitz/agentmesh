//go:build apitest

package identity_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/identities"
)

type clientRegResp struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ClientSecret            *string  `json:"client_secret"`
	ClientSecretExpiresAt   *int     `json:"client_secret_expires_at"`
	Jwks                    *struct {
		Keys []credential.JWK `json:"keys"`
	} `json:"jwks"`
	RegistrationAccessToken string `json:"registration_access_token"`
	RegistrationClientURI   string `json:"registration_client_uri"`
}

func assertOAuthJSONErr(t *testing.T, status int, hdr http.Header, raw []byte, wantStatus int, wantCode string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("status = %d (%s), want %d", status, safeErrCode(raw), wantStatus)
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if cc := hdr.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var body map[string]any
	decodeJSON(t, raw, &body, "error body")
	if body["error"] != wantCode {
		t.Errorf("error = %s, want %q", safeErrCode(raw), wantCode)
	}
}

func makeTestEd25519JWK(t *testing.T, kid string) map[string]any {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	return map[string]any{
		"kty": "OKP",
		"crv": "Ed25519",
		"alg": "EdDSA",
		"kid": kid,
		"x":   base64.RawURLEncoding.EncodeToString(pub),
	}
}

func newIdentitiesStore(in *apitest.Instance) *identities.Store {
	ch := channels.NewStore(in.Store)
	del := storedelivery.NewStore(in.Store, ch, storedelivery.Options{Inboxes: true})
	return identities.NewStore(in.Store, identities.Seams{Inbox: del})
}

func countIdentitiesNamed(t *testing.T, in *apitest.Instance, nm string) int {
	t.Helper()
	p := in.Store.Dialect().Placeholder
	var n int
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM identities WHERE name = "+p(1), nm).Scan(&n); err != nil {
		t.Fatalf("count identities(%s): %v", nm, err)
	}
	return n
}

func enrollUsesLeft(t *testing.T, in *apitest.Instance, id int64) int {
	t.Helper()
	p := in.Store.Dialect().Placeholder
	var n int
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT uses_left FROM enroll_tokens WHERE id = "+p(1), id).Scan(&n); err != nil {
		t.Fatalf("uses_left(%d): %v", id, err)
	}
	return n
}

func liveCredAndRegHashes(t *testing.T, in *apitest.Instance, identityID int64) (credHash, regHash string) {
	t.Helper()
	p := in.Store.Dialect().Placeholder
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT COALESCE(secret_hash, '') FROM credentials WHERE live_identity_id = "+p(1), identityID).Scan(&credHash); err != nil {
		t.Fatalf("read live credential hash: %v", err)
	}
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT token_hash FROM reg_tokens WHERE live_identity_id = "+p(1), identityID).Scan(&regHash); err != nil {
		t.Fatalf("read live reg_token hash: %v", err)
	}
	return credHash, regHash
}

func TestRule_identity_11_Register(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.Registration = "open"
	})
	wantIssuer := strings.TrimRight(in.Issuer, "/")

	// 1. client_secret_basic in open mode without token.
	status, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"reg-secret-agent","token_endpoint_auth_method":"client_secret_basic"}`)
	if status != http.StatusCreated {
		t.Fatalf("register secret: status = %d (%s), want 201", status, safeErrCode(raw))
	}
	if cc := hdr.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var got clientRegResp
	decodeJSON(t, raw, &got, "register secret 201")
	if got.ClientID != "reg-secret-agent" || got.ClientName != "reg-secret-agent" {
		t.Fatalf("client_id/name = %q/%q", got.ClientID, got.ClientName)
	}
	if got.TokenEndpointAuthMethod != "client_secret_basic" {
		t.Errorf("method = %q, want client_secret_basic", got.TokenEndpointAuthMethod)
	}
	if !slices.Equal(got.GrantTypes, []string{"client_credentials"}) {
		t.Errorf("grant_types = %v, want [client_credentials]", got.GrantTypes)
	}
	if got.ClientSecret == nil || !strings.HasPrefix(*got.ClientSecret, "amsec_") {
		t.Errorf("client_secret missing or bad prefix (present=%v)", got.ClientSecret != nil)
	}
	if got.ClientSecretExpiresAt == nil || *got.ClientSecretExpiresAt != 0 {
		t.Errorf("client_secret_expires_at = %v, want 0", got.ClientSecretExpiresAt)
	}
	if !strings.HasPrefix(got.RegistrationAccessToken, "amreg_") {
		t.Errorf("registration_access_token bad prefix (len=%d)", len(got.RegistrationAccessToken))
	}
	if got.RegistrationClientURI != wantIssuer+"/oauth/register/reg-secret-agent" {
		t.Errorf("registration_client_uri = %q, want %q", got.RegistrationClientURI, wantIssuer+"/oauth/register/reg-secret-agent")
	}

	// Verify inbox and its subscription exist (channel-05, delivery-14).
	p := in.Store.Dialect().Placeholder
	var identID int64
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT id FROM identities WHERE name = "+p(1), "reg-secret-agent").Scan(&identID); err != nil {
		t.Fatalf("lookup registered identity: %v", err)
	}
	var inboxID int64
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT id FROM channels WHERE owner_id = "+p(1)+" AND kind = 'inbox' AND live_name IS NOT NULL", identID).Scan(&inboxID); err != nil {
		t.Fatalf("lookup registered inbox: %v", err)
	}
	var subCount int
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM subscriptions WHERE identity_id = "+p(1)+" AND channel_id = "+p(2), identID, inboxID).Scan(&subCount); err != nil {
		t.Fatalf("lookup inbox subscription: %v", err)
	}
	if subCount != 1 {
		t.Errorf("inbox subscription count = %d, want 1", subCount)
	}

	// 2. private_key_jwt in open mode without token.
	jwk := makeTestEd25519JWK(t, "k-reg-1")
	payload, _ := json.Marshal(map[string]any{ //nolint:gosec // OAuth auth method name, not a credential
		"client_name":                "reg-jwt-agent",
		"token_endpoint_auth_method": "private_key_jwt",
		"jwks":                       map[string]any{"keys": []any{jwk}},
	})
	status, hdr, raw = rawReq(t, in, http.MethodPost, "/oauth/register", "application/json", string(payload))
	if status != http.StatusCreated {
		t.Fatalf("register jwt: status = %d (%s), want 201", status, safeErrCode(raw))
	}
	if cc := hdr.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var gotJWT clientRegResp
	decodeJSON(t, raw, &gotJWT, "register jwt 201")
	if gotJWT.TokenEndpointAuthMethod != "private_key_jwt" {
		t.Errorf("method = %q, want private_key_jwt", gotJWT.TokenEndpointAuthMethod)
	}
	if gotJWT.ClientSecret != nil || gotJWT.ClientSecretExpiresAt != nil {
		t.Errorf("jwt registration should not return client_secret or expires_at")
	}
	if gotJWT.Jwks == nil || len(gotJWT.Jwks.Keys) != 1 || gotJWT.Jwks.Keys[0].Kid != "k-reg-1" {
		t.Errorf("jwt registration jwks = %+v", gotJWT.Jwks)
	}
	if !strings.HasPrefix(gotJWT.RegistrationClientURI, wantIssuer+"/") {
		t.Errorf("registration_client_uri = %q, want prefix %q", gotJWT.RegistrationClientURI, wantIssuer+"/")
	}

	// Audit log carries register_client without leaking secret or registration_access_token.
	logs := in.LogText()
	if !strings.Contains(logs, `"operation":"register_client"`) {
		t.Errorf("audit log missing register_client")
	}
	if strings.Contains(logs, *got.ClientSecret) || strings.Contains(logs, got.RegistrationAccessToken) {
		t.Errorf("logs leaked client_secret or registration_access_token")
	}
}

func TestRule_identity_11_MethodAndKeys(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.Registration = "open"
	})

	// No method defaults to client_secret_basic.
	status, _, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"default-method-agent"}`)
	if status != http.StatusCreated {
		t.Fatalf("default method: status = %d (%s), want 201", status, safeErrCode(raw))
	}
	var got clientRegResp
	decodeJSON(t, raw, &got, "default method register")
	if got.TokenEndpointAuthMethod != "client_secret_basic" || got.ClientSecret == nil {
		t.Fatalf("default method got method=%q hasSecret=%v", got.TokenEndpointAuthMethod, got.ClientSecret != nil)
	}

	jwk := makeTestEd25519JWK(t, "k1")
	jwksWithNoMethod, _ := json.Marshal(map[string]any{
		"client_name": "refuse-jwks-default",
		"jwks":        map[string]any{"keys": []any{jwk}},
	})
	jwksWithSecret, _ := json.Marshal(map[string]any{
		"client_name":                "refuse-jwks-secret",
		"token_endpoint_auth_method": "client_secret_basic",
		"jwks":                       map[string]any{"keys": []any{jwk}},
	})
	emptyJWKSWithDefault := `{"client_name":"refuse-empty-jwks-default","jwks":{"keys":[]}}`
	jwtWithoutJWKS := `{"client_name":"refuse-jwt-no-jwks","token_endpoint_auth_method":"private_key_jwt"}`
	badMethodEnum := `{"client_name":"refuse-bad-method","token_endpoint_auth_method":"client_secret_post"}`
	elevenKeys := make([]any, 11)
	for i := range elevenKeys {
		elevenKeys[i] = makeTestEd25519JWK(t, "k-"+string(rune('a'+i)))
	}
	tooManyKeys, _ := json.Marshal(map[string]any{ //nolint:gosec // OAuth auth method name, not a credential
		"client_name":                "refuse-11-keys",
		"token_endpoint_auth_method": "private_key_jwt",
		"jwks":                       map[string]any{"keys": elevenKeys},
	})
	emptyKidJWK := makeTestEd25519JWK(t, "tmp")
	emptyKidJWK["kid"] = ""
	emptyKidBody, _ := json.Marshal(map[string]any{ //nolint:gosec // OAuth auth method name, not a credential
		"client_name":                "refuse-empty-kid",
		"token_endpoint_auth_method": "private_key_jwt",
		"jwks":                       map[string]any{"keys": []any{emptyKidJWK}},
	})
	emptyYJWK := makeTestEd25519JWK(t, "k-y")
	emptyYJWK["y"] = ""
	emptyYBody, _ := json.Marshal(map[string]any{ //nolint:gosec // OAuth auth method name, not a credential
		"client_name":                "refuse-empty-y",
		"token_endpoint_auth_method": "private_key_jwt",
		"jwks":                       map[string]any{"keys": []any{emptyYJWK}},
	})

	for _, tc := range []struct {
		name, agent, body string
	}{
		{"jwks with defaulted method", "refuse-jwks-default", string(jwksWithNoMethod)},
		{"jwks with client_secret_basic", "refuse-jwks-secret", string(jwksWithSecret)},
		{"empty jwks with defaulted method", "refuse-empty-jwks-default", emptyJWKSWithDefault},
		{"private_key_jwt without jwks", "refuse-jwt-no-jwks", jwtWithoutJWKS},
		{"unknown auth method enum", "refuse-bad-method", badMethodEnum},
		{"jwks with 11 keys", "refuse-11-keys", string(tooManyKeys)},
		{"jwk with explicit empty kid", "refuse-empty-kid", string(emptyKidBody)},
		{"jwk with explicit empty y on OKP", "refuse-empty-y", string(emptyYBody)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, hdr, b := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json", tc.body)
			assertOAuthJSONErr(t, st, hdr, b, http.StatusBadRequest, "invalid_client_metadata")
			if n := countIdentitiesNamed(t, in, tc.agent); n != 0 {
				t.Fatalf("agent %q was created on refusal (count=%d)", tc.agent, n)
			}
		})
	}
}

func TestRule_identity_10_Modes(t *testing.T) {
	t.Run("loopback_default_is_open", func(t *testing.T) {
		in := apitest.StartReal(t, func(c *config.Config) {
			c.Registration = ""
		})
		st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json", `{"client_name":"mode-open-loopback"}`)
		if st != http.StatusCreated {
			t.Fatalf("status = %d (%s), want 201", st, safeErrCode(raw))
		}
	})

	t.Run("enrollment_without_token_refused", func(t *testing.T) {
		in := apitest.StartReal(t, func(c *config.Config) {
			c.Registration = "enrollment"
		})
		st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json", `{"client_name":"mode-enroll-no-tok"}`)
		assertOAuthJSONErr(t, st, hdr, raw, http.StatusUnauthorized, "invalid_client")
		if got := hdr.Get("WWW-Authenticate"); got != `Bearer realm="agentmesh"` {
			t.Errorf("WWW-Authenticate = %q, want the Bearer challenge", got)
		}
	})

	t.Run("public_base_url_forces_enrollment_by_default", func(t *testing.T) {
		in := apitest.StartReal(t, func(c *config.Config) {
			c.PublicBaseURL = "https://mesh.example"
			c.Registration = ""
		})
		st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json", `{"client_name":"mode-pub-default"}`)
		assertOAuthJSONErr(t, st, hdr, raw, http.StatusUnauthorized, "invalid_client")
	})

	t.Run("public_base_url_with_explicit_open_accepted", func(t *testing.T) {
		in := apitest.StartReal(t, func(c *config.Config) {
			c.PublicBaseURL = "https://mesh.example"
			c.Registration = "open"
		})
		st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json", `{"client_name":"mode-pub-open"}`)
		if st != http.StatusCreated {
			t.Fatalf("status = %d (%s), want 201", st, safeErrCode(raw))
		}
		var got clientRegResp
		decodeJSON(t, raw, &got, "public open register")
		if got.RegistrationClientURI != "https://mesh.example/oauth/register/mode-pub-open" {
			t.Errorf("registration_client_uri = %q", got.RegistrationClientURI)
		}
	})
}

func TestRule_identity_12_NameTaken(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.Registration = "open"
	})

	// Seed a live agent via register so it has a live credential and reg token.
	st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json", `{"client_name":"existing-live"}`)
	if st != http.StatusCreated {
		t.Fatalf("seed live agent: %d (%s)", st, safeErrCode(raw))
	}
	var liveID int64
	p := in.Store.Dialect().Placeholder
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT id FROM identities WHERE name = "+p(1), "existing-live").Scan(&liveID); err != nil {
		t.Fatal(err)
	}
	origCred, origReg := liveCredAndRegHashes(t, in, liveID)

	// Colliding with live agent -> 409 invalid_client_metadata; credential & reg token unchanged.
	st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json", `{"client_name":"existing-live"}`)
	assertOAuthJSONErr(t, st, hdr, raw, http.StatusConflict, "invalid_client_metadata")
	afterCred, afterReg := liveCredAndRegHashes(t, in, liveID)
	if afterCred != origCred || afterReg != origReg {
		t.Fatalf("409 collision modified existing agent's credential or reg token")
	}

	// Colliding with retired agent -> 409 invalid_client_metadata.
	retired := fixture.NewAgent(t, in.Env, fixture.WithName("existing-retired"))
	if _, err := in.Store.SQL().ExecContext(t.Context(),
		"UPDATE identities SET retired_at = "+in.Store.Dialect().Now()+" WHERE id = "+p(1), retired.ID); err != nil {
		t.Fatalf("retire agent: %v", err)
	}
	st, hdr, raw = rawReq(t, in, http.MethodPost, "/oauth/register", "application/json", `{"client_name":"existing-retired"}`)
	assertOAuthJSONErr(t, st, hdr, raw, http.StatusConflict, "invalid_client_metadata")

	// Reserved name "server" -> 400 invalid_client_metadata.
	st, hdr, raw = rawReq(t, in, http.MethodPost, "/oauth/register", "application/json", `{"client_name":"server"}`)
	assertOAuthJSONErr(t, st, hdr, raw, http.StatusBadRequest, "invalid_client_metadata")
}

func TestRule_identity_13_LastUseAcrossReplicas(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.Registration = "enrollment"
		c.RateAuthPerMinute = 1000
	})
	ids := newIdentitiesStore(a)

	issueSingleUse := func(label string) string {
		t.Helper()
		var rawTok string
		if err := a.Store.InTx(t.Context(), func(tx *sql.Tx) error {
			_, raw, err := ids.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
				Label:    label,
				Uses:     1,
				Lifetime: 10 * time.Minute,
			})
			if err != nil {
				return err
			}
			rawTok = raw.Reveal()
			return nil
		}); err != nil {
			t.Fatalf("issue token %s: %v", label, err)
		}
		return rawTok
	}

	// 1. Forced race with hook.Pause at identity.register.before_spend.
	forcedTok := issueSingleUse("forced-race")
	release, chA := pauseClientReq(t, "identity.register.before_spend",
		a, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"race-forced-a"}`, "Authorization", "Bearer "+forcedTok)

	// Replica B registers while A is paused after PeekEnrollToken and before SpendEnrollToken.
	stB, _, rawB := rawReq(t, b, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"race-forced-b"}`, "Authorization", "Bearer "+forcedTok)
	if stB != http.StatusCreated {
		release()
		t.Fatalf("replica B status = %d (%s), want 201", stB, safeErrCode(rawB))
	}

	release()
	resA := awaitPausedReq(t, chA)
	assertOAuthJSONErr(t, resA.status, resA.hdr, resA.raw, http.StatusUnauthorized, "invalid_client")
	if n := countIdentitiesNamed(t, a, "race-forced-a"); n != 0 {
		t.Fatalf("losing replica A created identity (count=%d)", n)
	}
	if n := countIdentitiesNamed(t, a, "race-forced-b"); n != 1 {
		t.Fatalf("winning replica B identity count = %d, want 1", n)
	}

	// 2. 20 unsynchronized rounds with fresh single-use tokens.
	for i := range 20 {
		label := "unsync-" + string(rune('a'+i))
		tok := issueSingleUse(label)
		nameA := "race-a-" + string(rune('a'+i))
		nameB := "race-b-" + string(rune('a'+i))
		ctx := t.Context()
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		var rA, rB pausedReqResult
		go func() {
			defer wg.Done()
			<-start
			st, hdr, raw, err := tryRawReq(ctx, a, http.MethodPost, "/oauth/register", "application/json",
				`{"client_name":"`+nameA+`"}`, "Authorization", "Bearer "+tok)
			rA = pausedReqResult{status: st, hdr: hdr, raw: raw, err: err}
		}()
		go func() {
			defer wg.Done()
			<-start
			st, hdr, raw, err := tryRawReq(ctx, b, http.MethodPost, "/oauth/register", "application/json",
				`{"client_name":"`+nameB+`"}`, "Authorization", "Bearer "+tok)
			rB = pausedReqResult{status: st, hdr: hdr, raw: raw, err: err}
		}()
		close(start)
		wg.Wait()

		if rA.err != nil {
			t.Fatalf("round %d replica A: %v", i, rA.err)
		}
		if rB.err != nil {
			t.Fatalf("round %d replica B: %v", i, rB.err)
		}
		statuses := []int{rA.status, rB.status}
		slices.Sort(statuses)
		if !slices.Equal(statuses, []int{http.StatusCreated, http.StatusUnauthorized}) {
			t.Fatalf("round %d: statuses = [%d, %d] (A=%s, B=%s), want [201, 401]",
				i, rA.status, rB.status, safeErrCode(rA.raw), safeErrCode(rB.raw))
		}
		if total := countIdentitiesNamed(t, a, nameA) + countIdentitiesNamed(t, a, nameB); total != 1 {
			t.Fatalf("round %d: created identities = %d, want 1", i, total)
		}
	}
}

func TestRule_identity_14_BoundNameAndScope(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.Registration = "enrollment"
	})
	ids := newIdentitiesStore(in)

	// 1. Name-bound token refuses another name and keeps its use.
	var nameTokID int64
	var nameTok string
	if err := in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		issued, raw, err := ids.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
			Label:        "bound-name",
			IdentityName: "ci-runner",
			Uses:         1,
			Lifetime:     10 * time.Minute,
		})
		if err != nil {
			return err
		}
		nameTokID = issued.ID
		nameTok = raw.Reveal()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"other"}`, "Authorization", "Bearer "+nameTok)
	assertOAuthJSONErr(t, st, hdr, raw, http.StatusBadRequest, "invalid_client_metadata")
	if left := enrollUsesLeft(t, in, nameTokID); left != 1 {
		t.Fatalf("uses_left after wrong name = %d, want 1", left)
	}
	st, _, raw = rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"ci-runner"}`, "Authorization", "Bearer "+nameTok)
	if st != http.StatusCreated {
		t.Fatalf("matching bound name: %d (%s), want 201", st, safeErrCode(raw))
	}

	// 2. Scoped token creates agent in open scope; closed ("done") scope refuses and keeps use.
	var openScopeID, doneScopeID int64
	var openTok, doneTok string
	var doneTokID int64
	if err := in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		var err error
		if openScopeID, err = ids.CreateScope(t.Context(), tx, "open-work"); err != nil {
			return err
		}
		if doneScopeID, err = ids.CreateScope(t.Context(), tx, "done-work"); err != nil {
			return err
		}
		_, raw1, err := ids.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
			Label:    "open-scope-tok",
			ScopeID:  &openScopeID,
			Uses:     1,
			Lifetime: 10 * time.Minute,
		})
		if err != nil {
			return err
		}
		openTok = raw1.Reveal()
		t2, raw2, err := ids.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
			Label:    "done-scope-tok",
			ScopeID:  &doneScopeID,
			Uses:     1,
			Lifetime: 10 * time.Minute,
		})
		if err != nil {
			return err
		}
		doneTokID = t2.ID
		doneTok = raw2.Reveal()
		p := in.Store.Dialect().Placeholder
		_, err = tx.ExecContext(t.Context(), "UPDATE scopes SET state = 'done' WHERE id = "+p(1), doneScopeID) //nolint:gosec // dialect placeholder only; id is bound
		return err
	}); err != nil {
		t.Fatal(err)
	}

	st, _, raw = rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"scoped-agent"}`, "Authorization", "Bearer "+openTok)
	if st != http.StatusCreated {
		t.Fatalf("open scope register: %d (%s), want 201", st, safeErrCode(raw))
	}
	p := in.Store.Dialect().Placeholder
	var gotScope sql.NullInt64
	if err := in.Store.SQL().QueryRowContext(t.Context(),
		"SELECT scope_id FROM identities WHERE name = "+p(1), "scoped-agent").Scan(&gotScope); err != nil {
		t.Fatal(err)
	}
	if !gotScope.Valid || gotScope.Int64 != openScopeID {
		t.Fatalf("scoped-agent scope_id = %+v, want %d", gotScope, openScopeID)
	}

	st, hdr, raw = rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"done-scope-agent"}`, "Authorization", "Bearer "+doneTok)
	assertOAuthJSONErr(t, st, hdr, raw, http.StatusBadRequest, "invalid_client_metadata")
	if left := enrollUsesLeft(t, in, doneTokID); left != 1 {
		t.Fatalf("done-scope token uses_left = %d, want 1", left)
	}
	if n := countIdentitiesNamed(t, in, "done-scope-agent"); n != 0 {
		t.Fatalf("done-scope agent created (count=%d)", n)
	}
}

func TestRule_identity_52_ResetTokenName(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.Registration = "enrollment"
	})
	ids := newIdentitiesStore(in)

	// Create an existing agent with a credential and reg token.
	var agentID int64
	var resetTokID int64
	var resetTok string
	if err := in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		created, err := ids.CreateAgent(t.Context(), tx, identities.NewAgent{
			Name:     "reset-target",
			Method:   "client_secret_basic",
			RegToken: true,
		})
		if err != nil {
			return err
		}
		agentID = created.View.ID()
		tok, raw, err := ids.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
			Label:        "reset-tok",
			IdentityName: "reset-target",
			IdentityID:   &agentID,
			Replaces:     true,
			Uses:         1,
			Lifetime:     10 * time.Minute,
		})
		if err != nil {
			return err
		}
		resetTokID = tok.ID
		resetTok = raw.Reveal()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	origCred, origReg := liveCredAndRegHashes(t, in, agentID)

	// Wrong client_name is 400 invalid_client_metadata; token keeps use; credential & reg token unchanged.
	st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"someone-else"}`, "Authorization", "Bearer "+resetTok)
	assertOAuthJSONErr(t, st, hdr, raw, http.StatusBadRequest, "invalid_client_metadata")
	if left := enrollUsesLeft(t, in, resetTokID); left != 1 {
		t.Fatalf("reset token uses_left after wrong name = %d, want 1", left)
	}
	afterCred, afterReg := liveCredAndRegHashes(t, in, agentID)
	if afterCred != origCred || afterReg != origReg {
		t.Fatalf("wrong name on reset token altered credential or reg token")
	}

	// Matching client_name succeeds (201), keeps same identity id, rotates credential & reg token.
	st, _, raw = rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"reset-target"}`, "Authorization", "Bearer "+resetTok)
	if st != http.StatusCreated {
		t.Fatalf("matching reset token: %d (%s), want 201", st, safeErrCode(raw))
	}
	newCred, newReg := liveCredAndRegHashes(t, in, agentID)
	if newCred == origCred || newReg == origReg {
		t.Fatalf("reset redemption did not rotate credential and reg token")
	}

	// Second redemption is 401 invalid_client.
	st, hdr, raw = rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"reset-target"}`, "Authorization", "Bearer "+resetTok)
	assertOAuthJSONErr(t, st, hdr, raw, http.StatusUnauthorized, "invalid_client")
}

func TestRegister_NonJSONRefused(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.Registration = "enrollment"
	})
	ids := newIdentitiesStore(in)

	var tokID int64
	var rawTok string
	if err := in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		issued, raw, err := ids.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
			Label:    "non-json-tok",
			Uses:     1,
			Lifetime: 10 * time.Minute,
		})
		if err != nil {
			return err
		}
		tokID = issued.ID
		rawTok = raw.Reveal()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		ct, body string
	}{
		{"text/plain", `{"client_name":"bad-ct-1"}`},
		{"application/x-www-form-urlencoded", "client_name=bad-ct-2"},
	} {
		st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/register", tc.ct, tc.body,
			"Authorization", "Bearer "+rawTok)
		assertOAuthJSONErr(t, st, hdr, raw, http.StatusBadRequest, "invalid_request")
	}
	if left := enrollUsesLeft(t, in, tokID); left != 1 {
		t.Fatalf("token lost a use on non-JSON request: uses_left=%d, want 1", left)
	}
	if countIdentitiesNamed(t, in, "bad-ct-1")+countIdentitiesNamed(t, in, "bad-ct-2") != 0 {
		t.Fatal("identity created on non-JSON request")
	}
}

func TestRegister_RetryAfterLostResponse(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.Registration = "enrollment"
	})
	ids := newIdentitiesStore(in)

	var tokID int64
	var rawTok string
	if err := in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		issued, raw, err := ids.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
			Label:    "retry-tok",
			Uses:     2,
			Lifetime: 10 * time.Minute,
		})
		if err != nil {
			return err
		}
		tokID = issued.ID
		rawTok = raw.Reveal()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	st, _, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"retry-agent"}`, "Authorization", "Bearer "+rawTok)
	if st != http.StatusCreated {
		t.Fatalf("first register: %d (%s), want 201", st, safeErrCode(raw))
	}
	st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"retry-agent"}`, "Authorization", "Bearer "+rawTok)
	assertOAuthJSONErr(t, st, hdr, raw, http.StatusConflict, "invalid_client_metadata")

	if n := countIdentitiesNamed(t, in, "retry-agent"); n != 1 {
		t.Fatalf("retry-agent count = %d, want 1", n)
	}
	if left := enrollUsesLeft(t, in, tokID); left != 1 {
		t.Fatalf("token uses_left = %d, want 1 (lost one use, not two)", left)
	}
}

func TestRule_api_05_RegistrationUnknownMember(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.Registration = "open"
	})
	st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"a","redirect_uris":[]}`)
	assertOAuthJSONErr(t, st, hdr, raw, http.StatusBadRequest, "invalid_client_metadata")
	if n := countIdentitiesNamed(t, in, "a"); n != 0 {
		t.Fatalf("identity created on unknown member (count=%d)", n)
	}
}

func TestRegister_BasicAuthRefused(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.Registration = "open"
	})
	// Basic auth on registerClient is refused as 401 invalid_client (even in open mode).
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("some-agent:amsec_dummy"))
	st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"basic-refused"}`, "Authorization", basic)
	assertOAuthJSONErr(t, st, hdr, raw, http.StatusUnauthorized, "invalid_client")
	if n := countIdentitiesNamed(t, in, "basic-refused"); n != 0 {
		t.Fatalf("identity created with Basic auth (count=%d)", n)
	}
}

func TestRule_glossary_03_RegistrationNames(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.Registration = "enrollment"
		c.RateAuthPerMinute = 100
	})
	ids := newIdentitiesStore(in)

	var tokID int64
	var rawTok string
	if err := in.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		issued, raw, err := ids.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
			Label:    "name-check-tok",
			Uses:     1,
			Lifetime: 10 * time.Minute,
		})
		if err != nil {
			return err
		}
		tokID = issued.ID
		rawTok = raw.Reveal()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var before int
	if err := in.Store.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM identities").Scan(&before); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		body     string
		wantCode string
	}{
		{"uppercase", `{"client_name":"Bad"}`, "invalid_client_metadata"},
		{"over 63 bytes", `{"client_name":"` + strings.Repeat("a", 64) + `"}`, "invalid_client_metadata"},
		{"leading hyphen", `{"client_name":"-x"}`, "invalid_client_metadata"},
		{"slash", `{"client_name":"a/b"}`, "invalid_client_metadata"},
		{"empty", `{"client_name":""}`, "invalid_client_metadata"},
		{"absent", `{}`, "invalid_client_metadata"},
		{"reserved everyone", `{"client_name":"everyone"}`, "invalid_client_metadata"},
		{"reserved dm", `{"client_name":"dm"}`, "invalid_client_metadata"},
		{"wrong type integer", `{"client_name":5}`, "invalid_request"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
				tc.body, "Authorization", "Bearer "+rawTok)
			assertOAuthJSONErr(t, st, hdr, raw, http.StatusBadRequest, tc.wantCode)
			if left := enrollUsesLeft(t, in, tokID); left != 1 {
				t.Fatalf("token uses_left = %d, want 1", left)
			}
		})
	}

	var after int
	if err := in.Store.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM identities").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("invalid registration names created %d identities", after-before)
	}
}

func TestRegister_BadTokenRateLimited(t *testing.T) {
	// Override AddressLimit to 100/min while keeping cfg.RateAuthPerMinute = 1
	// for oauth.Attempts so the 429 proves the enrollment-token store-error
	// charge and Attempts.Blocked path through production wiring. One failure
	// a minute, so no stall short of a minute refills the bucket between the
	// two requests.
	in := apitest.StartRealWithAddressLimit(t, 100, func(c *config.Config) {
		c.Registration = "enrollment"
		c.RateAuthPerMinute = 1
		c.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	})

	st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"rl-a"}`,
		"Authorization", "Bearer amenr_bad_token_guess",
		"X-Forwarded-For", "198.51.100.10")
	assertOAuthJSONErr(t, st, hdr, raw, http.StatusUnauthorized, "invalid_client")

	// The second attempt from the same resolved source address is 429 with Retry-After.
	st, hdr, raw = rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"rl-a"}`,
		"Authorization", "Bearer amenr_bad_token_guess",
		"X-Forwarded-For", "198.51.100.10")
	assertOAuthJSONErr(t, st, hdr, raw, http.StatusTooManyRequests, "temporarily_unavailable")
	ra, err := strconv.Atoi(hdr.Get("Retry-After"))
	if err != nil || ra < 1 {
		t.Fatalf("Retry-After = %q (%v), want positive integer seconds", hdr.Get("Retry-After"), err)
	}

	// A different source address is not locked out.
	st, hdr, raw = rawReq(t, in, http.MethodPost, "/oauth/register", "application/json",
		`{"client_name":"rl-b"}`,
		"Authorization", "Bearer amenr_bad_token_guess",
		"X-Forwarded-For", "198.51.100.11")
	assertOAuthJSONErr(t, st, hdr, raw, http.StatusUnauthorized, "invalid_client")
}

// A bad enrollment token is judged before the metadata, so it is charged as a
// failed attempt whatever the body holds; a missing one is refused the same way.
func TestRegister_TokenBeforeMetadata(t *testing.T) {
	in := apitest.StartRealWithAddressLimit(t, 100, func(c *config.Config) {
		c.Registration = "enrollment"
		c.RateAuthPerMinute = 1
		c.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	})
	for i, auth := range []string{"Bearer amenr_bad_token_guess", ""} {
		hdrs := []string{"X-Forwarded-For", "198.51.100." + strconv.Itoa(20+i)}
		if auth != "" {
			hdrs = append(hdrs, "Authorization", auth)
		}
		body := `{"client_name":"tm","token_endpoint_auth_method":"none"}`
		st, hdr, raw := rawReq(t, in, http.MethodPost, "/oauth/register", "application/json", body, hdrs...)
		assertOAuthJSONErr(t, st, hdr, raw, http.StatusUnauthorized, "invalid_client")
		st, hdr, raw = rawReq(t, in, http.MethodPost, "/oauth/register", "application/json", body, hdrs...)
		assertOAuthJSONErr(t, st, hdr, raw, http.StatusTooManyRequests, "temporarily_unavailable")
	}
}
