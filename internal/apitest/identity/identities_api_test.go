//go:build apitest

package identity_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

type identityBody struct {
	ID        int64   `json:"id"`
	Name      string  `json:"name"`
	Kind      string  `json:"kind"`
	Admin     bool    `json:"admin"`
	Scope     *int64  `json:"scope"`
	CreatedAt string  `json:"created_at"`
	RetiredAt *string `json:"retired_at"`
}

type createdIdentityBody struct {
	Identity                identityBody `json:"identity"`
	ClientSecret            *string      `json:"client_secret"`
	RegistrationAccessToken *string      `json:"registration_access_token"`
}

type whoamiBody struct {
	ID        int64   `json:"id"`
	Name      string  `json:"name"`
	Kind      string  `json:"kind"`
	Admin     bool    `json:"admin"`
	Scope     *int64  `json:"scope"`
	Email     *string `json:"email"`
	Inbox     *int64  `json:"inbox"`
	ExpiresAt string  `json:"expires_at"`
}

type identitySummaryBody struct {
	ID        int64   `json:"id"`
	Name      string  `json:"name"`
	Kind      string  `json:"kind"`
	Admin     bool    `json:"admin"`
	Scope     *int64  `json:"scope"`
	Live      bool    `json:"live"`
	Inbox     *int64  `json:"inbox"`
	RetiredAt *string `json:"retired_at"`
}

type identityPageBody struct {
	Items      []identitySummaryBody `json:"items"`
	NextCursor *string               `json:"next_cursor"`
}

func makeEd25519JWKMap(t *testing.T, kid string, withAlg bool) map[string]any {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	m := map[string]any{
		"kty": "OKP",
		"crv": "Ed25519",
		"x":   base64.RawURLEncoding.EncodeToString(pub),
	}
	if withAlg {
		m["alg"] = "EdDSA"
	}
	if kid != "" {
		m["kid"] = kid
	}
	return m
}

const authMethodPrivateKeyJWT = "private_key_jwt" //nolint:gosec // OAuth token_endpoint_auth_method name, not a secret

func TestRule_identity_50_CreateAgent(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	nonAdm := fixture.NewAgent(t, in.Env)
	d := in.Env.DB.Dialect()
	p := d.Placeholder

	// 1. client_secret_basic returns 201 with client_secret (amsec_) and registration_access_token (amreg_).
	secretName := in.Env.Unique("agsec")
	var cSec createdIdentityBody
	if status := in.JSON(t, "POST", "/v1/identities", &adm, map[string]any{
		"name": secretName,
		"kind": "agent",
	}, &cSec); status != 201 {
		t.Fatalf("create client_secret_basic: status %d, want 201", status)
	}
	if cSec.Identity.Name != secretName || cSec.Identity.Kind != "agent" || cSec.Identity.Admin || cSec.Identity.ID <= 0 {
		t.Fatalf("unexpected identity: %+v", cSec.Identity)
	}
	if cSec.ClientSecret == nil || !strings.HasPrefix(*cSec.ClientSecret, "amsec_") || !credential.WellFormed(credential.Secret, *cSec.ClientSecret) {
		t.Fatalf("client_secret malformed or missing")
	}
	if cSec.RegistrationAccessToken == nil || !strings.HasPrefix(*cSec.RegistrationAccessToken, "amreg_") || !credential.WellFormed(credential.RegistrationToken, *cSec.RegistrationAccessToken) {
		t.Fatalf("registration_access_token malformed or missing")
	}

	// 2. private_key_jwt with jwks returns 201, no client_secret, has registration_access_token.
	jwtName := in.Env.Unique("agjwt")
	var cJWT createdIdentityBody
	if status := in.JSON(t, "POST", "/v1/identities", &adm, map[string]any{
		"name":                       jwtName,
		"kind":                       "agent",
		"token_endpoint_auth_method": authMethodPrivateKeyJWT,
		"jwks":                       map[string]any{"keys": []any{makeEd25519JWKMap(t, "k1", true)}},
	}, &cJWT); status != 201 {
		t.Fatalf("create private_key_jwt: status %d, want 201", status)
	}
	if cJWT.ClientSecret != nil {
		t.Fatalf("private_key_jwt returned client_secret")
	}
	if cJWT.RegistrationAccessToken == nil || !strings.HasPrefix(*cJWT.RegistrationAccessToken, "amreg_") {
		t.Fatalf("private_key_jwt missing registration_access_token")
	}

	// 2b. Omitted alg on OKP/Ed25519 JWK is accepted (inferred as EdDSA).
	var cOmitAlg createdIdentityBody
	if status := in.JSON(t, "POST", "/v1/identities", &adm, map[string]any{
		"name":                       in.Env.Unique("agalg"),
		"kind":                       "agent",
		"token_endpoint_auth_method": authMethodPrivateKeyJWT,
		"jwks":                       map[string]any{"keys": []any{makeEd25519JWKMap(t, "k2", false)}},
	}, &cOmitAlg); status != 201 {
		t.Fatalf("create private_key_jwt omitted alg: status %d, want 201", status)
	}

	// 2c. JWK carrying private member "d" is refused with validation and never stored or logged.
	jwkWithPrivate := makeEd25519JWKMap(t, "kpriv", true)
	const privateSentinel = "PRIVATE_KEY_D_SENTINEL_NEVER_STORE"
	jwkWithPrivate["d"] = privateSentinel
	status, raw := in.Do(t, "POST", "/v1/identities", &adm, map[string]any{
		"name":                       in.Env.Unique("agpriv"),
		"kind":                       "agent",
		"token_endpoint_auth_method": authMethodPrivateKeyJWT,
		"jwks":                       map[string]any{"keys": []any{jwkWithPrivate}},
	})
	if status != 400 {
		t.Fatalf("jwk with private d: status %d (%s), want 400", status, safeErrCode(raw))
	}
	if code, _, _ := in.Problem(t, raw); code != "validation" {
		t.Errorf("jwk with private d: code %q, want validation", code)
	}
	if strings.Contains(in.LogText(), privateSentinel) {
		t.Fatal("server logs leaked private JWK member d")
	}

	// 3. Non-administrator gets forbidden even for a reserved name (decision comes first).
	status, raw = in.Do(t, "POST", "/v1/identities", &nonAdm, map[string]any{
		"name": "server",
		"kind": "agent",
	})
	if status != 403 {
		t.Fatalf("non-admin reserved name: status %d (%s), want 403", status, safeErrCode(raw))
	}
	if code, _, _ := in.Problem(t, raw); code != "forbidden" {
		t.Errorf("non-admin reserved name: code %q, want forbidden", code)
	}

	// 4. Taken name (live) is conflict.
	status, raw = in.Do(t, "POST", "/v1/identities", &adm, map[string]any{
		"name": secretName,
		"kind": "agent",
	})
	if status != 409 {
		t.Fatalf("duplicate live name: status %d (%s), want 409", status, safeErrCode(raw))
	}
	if code, _, _ := in.Problem(t, raw); code != "conflict" {
		t.Errorf("duplicate live name: code %q, want conflict", code)
	}

	// 5. Taken name (retired) is conflict.
	if _, err := in.Env.DB.SQL().ExecContext(t.Context(),
		"UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+p(1), cSec.Identity.ID); err != nil {
		t.Fatalf("retire identity: %v", err)
	}
	status, raw = in.Do(t, "POST", "/v1/identities", &adm, map[string]any{
		"name": secretName,
		"kind": "agent",
	})
	if status != 409 {
		t.Fatalf("duplicate retired name: status %d (%s), want 409", status, safeErrCode(raw))
	}
	if code, _, _ := in.Problem(t, raw); code != "conflict" {
		t.Errorf("duplicate retired name: code %q, want conflict", code)
	}

	// 6. Reserved names server, general, dm are validation naming "name".
	for _, reserved := range []string{"server", "general", "dm"} {
		status, raw = in.Do(t, "POST", "/v1/identities", &adm, map[string]any{
			"name": reserved,
			"kind": "agent",
		})
		if status != 400 {
			t.Fatalf("reserved %q: status %d (%s), want 400", reserved, status, safeErrCode(raw))
		}
		code, _, errs := in.Problem(t, raw)
		if code != "validation" {
			t.Errorf("reserved %q: code %q, want validation", reserved, code)
		}
		hasName := false
		for _, e := range errs {
			if e["member"] == "name" {
				hasName = true
			}
		}
		if !hasName {
			t.Errorf("reserved %q: validation errors %v did not name 'name'", reserved, errs)
		}
	}

	// 6b. Validation rejection table (Definition of Done B: one case per rejection branch).
	// Mismatched alg/crv passes OpenAPI enum checks and reaches handler credential.CheckJWKS.
	badKeyJWK := makeEd25519JWKMap(t, "kbad", true)
	badKeyJWK["alg"] = "ES256"
	validationCases := []struct {
		name        string
		body        map[string]any
		wantMembers []string
	}{
		{
			name: "jwks with client_secret_basic",
			body: map[string]any{
				"name":                       in.Env.Unique("vb1"),
				"kind":                       "agent",
				"token_endpoint_auth_method": "client_secret_basic",
				"jwks":                       map[string]any{"keys": []any{makeEd25519JWKMap(t, "k3", true)}},
			},
			wantMembers: []string{"jwks"},
		},
		{
			name: "private_key_jwt without jwks",
			body: map[string]any{
				"name":                       in.Env.Unique("vb2"),
				"kind":                       "agent",
				"token_endpoint_auth_method": authMethodPrivateKeyJWT,
			},
			wantMembers: []string{"jwks"},
		},
		{
			name: "bad key set (mismatched alg for Ed25519)",
			body: map[string]any{
				"name":                       in.Env.Unique("vb3"),
				"kind":                       "agent",
				"token_endpoint_auth_method": authMethodPrivateKeyJWT,
				"jwks":                       map[string]any{"keys": []any{badKeyJWK}},
			},
			wantMembers: []string{"jwks"},
		},
		{
			name: "invalid character in name",
			body: map[string]any{
				"name": "Bad_Name",
				"kind": "agent",
			},
			wantMembers: []string{"name"},
		},
		{
			name: "over-long name (64 bytes)",
			body: map[string]any{
				"name": strings.Repeat("a", 64),
				"kind": "agent",
			},
			wantMembers: []string{"name"},
		},
		{
			name: "unrecognized token_endpoint_auth_method",
			body: map[string]any{
				"name":                       in.Env.Unique("vb6"),
				"kind":                       "agent",
				"token_endpoint_auth_method": "none",
			},
			wantMembers: []string{"token_endpoint_auth_method"},
		},
		{
			name: "multiple errors at once (bad name + private_key_jwt without jwks)",
			body: map[string]any{
				"name":                       "server",
				"kind":                       "agent",
				"token_endpoint_auth_method": authMethodPrivateKeyJWT,
			},
			wantMembers: []string{"name", "jwks"},
		},
	}
	for _, tc := range validationCases {
		status, raw = in.Do(t, "POST", "/v1/identities", &adm, tc.body)
		if status != 400 {
			t.Fatalf("%s: status %d (%s), want 400", tc.name, status, safeErrCode(raw))
		}
		code, _, errs := in.Problem(t, raw)
		if code != "validation" {
			t.Errorf("%s: code %q, want validation", tc.name, code)
		}
		gotMembers := map[string]bool{}
		for _, e := range errs {
			if m, ok := e["member"].(string); ok {
				gotMembers[m] = true
			}
		}
		for _, wantM := range tc.wantMembers {
			if !gotMembers[wantM] {
				t.Errorf("%s: validation errors %v did not name %q", tc.name, errs, wantM)
			}
		}
	}

	// 7. Open scope succeeds with scope echoed in response; done scope is conflict; unknown scope is not_found.
	openScope := fixture.NewScope(t, in.Env, in.Env.Unique("opensc"))
	scopedName := in.Env.Unique("agopen")
	var cScoped createdIdentityBody
	if status := in.JSON(t, "POST", "/v1/identities", &adm, map[string]any{
		"name":  scopedName,
		"kind":  "agent",
		"scope": openScope,
	}, &cScoped); status != 201 {
		t.Fatalf("create in open scope: status %d, want 201", status)
	}
	if cScoped.Identity.Scope == nil || *cScoped.Identity.Scope != openScope {
		t.Fatalf("create in open scope: response scope = %v, want %d", cScoped.Identity.Scope, openScope)
	}

	doneScope := fixture.NewScope(t, in.Env, in.Env.Unique("donesc"))
	if _, err := in.Env.DB.SQL().ExecContext(t.Context(),
		"UPDATE scopes SET state = 'done' WHERE id = "+p(1), doneScope); err != nil {
		t.Fatalf("set scope done: %v", err)
	}
	status, raw = in.Do(t, "POST", "/v1/identities", &adm, map[string]any{
		"name":  in.Env.Unique("agdone"),
		"kind":  "agent",
		"scope": doneScope,
	})
	if status != 409 {
		t.Fatalf("done scope: status %d (%s), want 409", status, safeErrCode(raw))
	}
	if code, _, _ := in.Problem(t, raw); code != "conflict" {
		t.Errorf("done scope: code %q, want conflict", code)
	}

	status, raw = in.Do(t, "POST", "/v1/identities", &adm, map[string]any{
		"name":  in.Env.Unique("agnosc"),
		"kind":  "agent",
		"scope": 999999999,
	})
	if status != 404 {
		t.Fatalf("unknown scope: status %d (%s), want 404", status, safeErrCode(raw))
	}
	if code, _, _ := in.Problem(t, raw); code != "not_found" {
		t.Errorf("unknown scope: code %q, want not_found", code)
	}

	// 8. Unsupported inputs (501 ledger rows 7, 8, 9) return 501 not_implemented.
	unsupportedBodies := []map[string]any{
		{"name": in.Env.Unique("hum1"), "kind": "human"},
		{"name": in.Env.Unique("hum2"), "kind": "agent", "issuer": "https://idp.example.com"},
		{"name": in.Env.Unique("hum3"), "kind": "agent", "email": "u@example.com"},
	}
	for i, body := range unsupportedBodies {
		status, raw = in.Do(t, "POST", "/v1/identities", &adm, body)
		if status != 501 {
			t.Fatalf("unsupported[%d]: status %d (%s), want 501", i, status, safeErrCode(raw))
		}
		if code, _, _ := in.Problem(t, raw); code != "not_implemented" {
			t.Errorf("unsupported[%d]: code %q, want not_implemented", i, code)
		}
	}

	// 9. Idempotency-Key refused with validation (api-50).
	status, raw = in.Do(t, "POST", "/v1/identities", &adm, map[string]any{
		"name": in.Env.Unique("agidem"),
		"kind": "agent",
	}, "Idempotency-Key", "7d2c1f8e-0b1a-4f6c-9a64-2f5e9c1d3b77")
	if status != 400 {
		t.Fatalf("Idempotency-Key: status %d (%s), want 400", status, safeErrCode(raw))
	}
	if code, _, _ := in.Problem(t, raw); code != "validation" {
		t.Errorf("Idempotency-Key: code %q, want validation", code)
	}
}

func TestRule_identity_27_Whoami(t *testing.T) {
	in := apitest.StartReal(t)
	scopeID := fixture.NewScope(t, in.Env, in.Env.Unique("whosc"))
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	scoped := fixture.NewAgent(t, in.Env, fixture.WithScope(scopeID))
	p := in.Env.DB.Dialect().Placeholder

	// Read exact expires_at from server_tokens for scoped agent.
	var wantExp time.Time
	if err := in.Env.DB.SQL().QueryRowContext(t.Context(),
		"SELECT expires_at FROM server_tokens WHERE token_hash = "+p(1), credential.Hash(scoped.Token)).Scan(&wantExp); err != nil {
		t.Fatalf("read token expires_at: %v", err)
	}
	wantExp = wantExp.UTC()

	// Scoped agent with inboxes enabled.
	var wScoped whoamiBody
	if status := in.JSON(t, "GET", "/v1/whoami", &scoped, nil, &wScoped); status != 200 {
		t.Fatalf("whoami scoped: status %d, want 200", status)
	}
	if wScoped.ID != scoped.ID || wScoped.Name != scoped.Name || wScoped.Kind != "agent" || wScoped.Admin {
		t.Fatalf("whoami scoped fields = %+v", wScoped)
	}
	if wScoped.Scope == nil || *wScoped.Scope != scopeID {
		t.Fatalf("whoami scoped scope = %v, want %d", wScoped.Scope, scopeID)
	}
	if wScoped.Inbox == nil || *wScoped.Inbox != scoped.InboxID {
		t.Fatalf("whoami scoped inbox = %v, want %d", wScoped.Inbox, scoped.InboxID)
	}
	if gotExp := parseRFC3339(t, wScoped.ExpiresAt); !gotExp.Equal(wantExp) {
		t.Fatalf("whoami expires_at = %v, want %v", gotExp, wantExp)
	}

	// Admin agent.
	var wAdm whoamiBody
	if status := in.JSON(t, "GET", "/v1/whoami", &adm, nil, &wAdm); status != 200 {
		t.Fatalf("whoami admin: status %d, want 200", status)
	}
	if !wAdm.Admin || wAdm.Scope != nil || wAdm.Inbox == nil || *wAdm.Inbox != adm.InboxID {
		t.Fatalf("whoami admin = %+v, want admin=true scope=nil inbox=%d", wAdm, adm.InboxID)
	}

	// Instance with inboxes disabled omits inbox.
	inNoInbox := apitest.StartReal(t, func(c *config.Config) {
		c.InboxesEnabled = false
	})
	var wDisabled whoamiBody
	if status := inNoInbox.JSON(t, "GET", "/v1/whoami", &scoped, nil, &wDisabled); status != 200 {
		t.Fatalf("whoami inboxes=false: status %d, want 200", status)
	}
	if wDisabled.Inbox != nil {
		t.Fatalf("whoami with inboxes disabled returned inbox = %d, want nil", *wDisabled.Inbox)
	}
}

func listAllIdentities(t *testing.T, in *apitest.Instance, caller fixture.Agent, query string) []identitySummaryBody {
	t.Helper()
	var all []identitySummaryBody
	cursorVal := ""
	for range 200 {
		u := "/v1/identities?" + query
		if cursorVal != "" {
			u += "&cursor=" + url.QueryEscape(cursorVal)
		}
		var page identityPageBody
		if status := in.JSON(t, "GET", u, &caller, nil, &page); status != 200 {
			t.Fatalf("GET %s: status %d", u, status)
		}
		all = append(all, page.Items...)
		if page.NextCursor == nil || *page.NextCursor == "" {
			return all
		}
		cursorVal = *page.NextCursor
	}
	t.Fatal("list walk did not terminate")
	return nil
}

func TestRule_identity_53_List(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	liveAg := fixture.NewAgent(t, in.Env)
	retAg := fixture.NewAgent(t, in.Env)
	d := in.Env.DB.Dialect()
	p := d.Placeholder

	// Mark retAg retired.
	if _, err := in.Env.DB.SQL().ExecContext(t.Context(),
		"UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+p(1), retAg.ID); err != nil {
		t.Fatalf("retire retAg: %v", err)
	}

	walk := func(query string) []identitySummaryBody { return listAllIdentities(t, in, adm, query) }

	// Default list: live identities only; no server; liveAg has live=false (no session) and inbox set.
	def := walk("limit=200")
	byID := map[int64]identitySummaryBody{}
	for _, it := range def {
		if it.Name == "server" || it.Kind == "server" {
			t.Fatalf("default list returned server: %+v", it)
		}
		byID[it.ID] = it
	}
	gotLive, ok := byID[liveAg.ID]
	if !ok || gotLive.Live || gotLive.RetiredAt != nil || gotLive.Inbox == nil || *gotLive.Inbox != liveAg.InboxID {
		t.Fatalf("liveAg entry = (%+v, ok=%v), want live=false retired_at=nil inbox=%d", gotLive, ok, liveAg.InboxID)
	}
	if _, ok := byID[retAg.ID]; ok {
		t.Fatal("default list included retired agent")
	}

	// include_retired=true adds retAg with retired_at set and no inbox; still never server.
	withRet := walk("limit=200&include_retired=true&kind=agent")
	var foundRet *identitySummaryBody
	for i := range withRet {
		if withRet[i].Name == "server" || withRet[i].Kind == "server" {
			t.Fatalf("include_retired list returned server: %+v", withRet[i])
		}
		if withRet[i].Kind != "agent" {
			t.Fatalf("kind=agent returned kind %q", withRet[i].Kind)
		}
		if withRet[i].ID == retAg.ID {
			foundRet = &withRet[i]
		}
	}
	if foundRet == nil || foundRet.RetiredAt == nil || foundRet.Inbox != nil {
		t.Fatalf("retired entry = %+v, want retired_at!=nil and inbox=nil", foundRet)
	}

	// kind=human returns 501 not_implemented (501 ledger row 10).
	status, raw := in.Do(t, "GET", "/v1/identities?kind=human", &adm, nil)
	if status != 501 {
		t.Fatalf("kind=human: status %d (%s), want 501", status, safeErrCode(raw))
	}
	if code, _, _ := in.Problem(t, raw); code != "not_implemented" {
		t.Errorf("kind=human: code %q, want not_implemented", code)
	}
}

func TestRule_access_30_ListFilter(t *testing.T) {
	in := apitest.StartReal(t)
	scopeA := fixture.NewScope(t, in.Env, in.Env.Unique("sca"))
	scopeB := fixture.NewScope(t, in.Env, in.Env.Unique("scb"))

	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	unscoped := fixture.NewAgent(t, in.Env)
	peerA := fixture.NewAgent(t, in.Env, fixture.WithScope(scopeA))
	callerA := fixture.NewAgent(t, in.Env, fixture.WithScope(scopeA))
	otherB := fixture.NewAgent(t, in.Env, fixture.WithScope(scopeB))

	var all []identitySummaryBody
	cursorVal := ""
	for range 500 {
		u := "/v1/identities?limit=1"
		if cursorVal != "" {
			u += "&cursor=" + url.QueryEscape(cursorVal)
		}
		var page identityPageBody
		if status := in.JSON(t, "GET", u, &callerA, nil, &page); status != 200 {
			t.Fatalf("GET %s: status %d", u, status)
		}
		if page.NextCursor != nil && len(page.Items) == 0 {
			t.Fatalf("empty page before last for scoped caller")
		}
		all = append(all, page.Items...)
		if page.NextCursor == nil || *page.NextCursor == "" {
			break
		}
		cursorVal = *page.NextCursor
	}

	seen := map[int64]bool{}
	for _, it := range all {
		seen[it.ID] = true
		if !it.Admin && (it.Scope == nil || *it.Scope != scopeA) {
			t.Fatalf("scoped caller saw disallowed identity: %+v", it)
		}
	}
	for _, want := range []int64{adm.ID, peerA.ID, callerA.ID} {
		if !seen[want] {
			t.Errorf("scoped caller missed identity %d", want)
		}
	}
	for _, forbid := range []int64{unscoped.ID, otherB.ID} {
		if seen[forbid] {
			t.Errorf("scoped caller saw forbidden identity %d", forbid)
		}
	}
}

func TestRule_log_05_CreateIdentity(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())

	targetName := in.Env.Unique("audag")
	var created createdIdentityBody
	if status := in.JSON(t, "POST", "/v1/identities", &adm, map[string]any{
		"name": targetName,
		"kind": "agent",
	}, &created); status != 201 {
		t.Fatalf("createIdentity: status %d, want 201", status)
	}

	logs := in.LogText()
	if created.ClientSecret != nil && strings.Contains(logs, *created.ClientSecret) {
		t.Fatal("server logs leaked client_secret")
	}
	if created.RegistrationAccessToken != nil && strings.Contains(logs, *created.RegistrationAccessToken) {
		t.Fatal("server logs leaked registration_access_token")
	}
	if strings.Contains(logs, "amsec_") || strings.Contains(logs, "amreg_") {
		t.Fatal("server logs contain secret prefix")
	}

	var matched int
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if rec["audit"] == true && rec["operation"] == "create_identity" && rec["actor"] == adm.Name && rec["target_name"] == targetName && rec["target"] == strconv.FormatInt(created.Identity.ID, 10) && rec["outcome"] == "ok" {
			matched++
		}
	}
	if matched != 1 {
		t.Fatalf("matching create_identity audit lines = %d, want 1\nlogs:\n%s", matched, logs)
	}
}

func TestCreateIdentity_AfterActorRetired(t *testing.T) {
	in := apitest.StartReal(t)
	d := in.Env.DB.Dialect()
	p := d.Placeholder

	t.Run("retired", func(t *testing.T) {
		adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
		targetName := in.Env.Unique("raceag")

		reached, release := hook.Pause(t, "identity.create.before_lock")
		type result struct {
			status int
			raw    []byte
			err    error
		}
		done := make(chan result, 1)
		go func() {
			st, raw, err := in.TryDo(t.Context(), "POST", "/v1/identities", &adm, map[string]any{
				"name": targetName,
				"kind": "agent",
			})
			done <- result{status: st, raw: raw, err: err}
		}()

		select {
		case <-reached:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for identity.create.before_lock")
		}

		// Retire the acting administrator while the request is paused before locking.
		if _, err := in.Env.DB.SQL().ExecContext(t.Context(),
			"UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+p(1), adm.ID); err != nil {
			release()
			t.Fatalf("retire actor: %v", err)
		}
		release()

		res := <-done
		if res.err != nil {
			t.Fatalf("TryDo: %v", res.err)
		}
		if res.status != 401 {
			t.Fatalf("retired actor status %d (%s), want 401", res.status, safeErrCode(res.raw))
		}
		if code, _, _ := in.Problem(t, res.raw); code != "unauthenticated" {
			t.Fatalf("retired actor code %q, want unauthenticated", code)
		}

		// Confirm no identity, credential, or inbox was created.
		var idCount, chCount int
		if err := in.Env.DB.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM identities WHERE name = "+p(1), targetName).Scan(&idCount); err != nil || idCount != 0 {
			t.Fatalf("identities count for %q = %d (err=%v), want 0", targetName, idCount, err)
		}
		if err := in.Env.DB.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM channels WHERE name = "+p(1), "dm/"+targetName).Scan(&chCount); err != nil || chCount != 0 {
			t.Fatalf("inbox count for dm/%s = %d (err=%v), want 0", targetName, chCount, err)
		}
	})

	t.Run("demoted", func(t *testing.T) {
		adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
		targetName := in.Env.Unique("demag")

		reached, release := hook.Pause(t, "identity.create.before_lock")
		type result struct {
			status int
			raw    []byte
			err    error
		}
		done := make(chan result, 1)
		go func() {
			st, raw, err := in.TryDo(t.Context(), "POST", "/v1/identities", &adm, map[string]any{
				"name": targetName,
				"kind": "agent",
			})
			done <- result{status: st, raw: raw, err: err}
		}()

		select {
		case <-reached:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for identity.create.before_lock")
		}

		// Demote the acting administrator while paused before locking.
		if _, err := in.Env.DB.SQL().ExecContext(t.Context(),
			"UPDATE identities SET admin = "+p(1)+" WHERE id = "+p(2), d.Bool(false), adm.ID); err != nil {
			release()
			t.Fatalf("demote actor: %v", err)
		}
		release()

		res := <-done
		if res.err != nil {
			t.Fatalf("TryDo: %v", res.err)
		}
		if res.status != 403 {
			t.Fatalf("demoted actor status %d (%s), want 403", res.status, safeErrCode(res.raw))
		}
		if code, _, _ := in.Problem(t, res.raw); code != "forbidden" {
			t.Fatalf("demoted actor code %q, want forbidden", code)
		}

		var idCount int
		if err := in.Env.DB.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM identities WHERE name = "+p(1), targetName).Scan(&idCount); err != nil || idCount != 0 {
			t.Fatalf("identities count for %q = %d (err=%v), want 0", targetName, idCount, err)
		}
	})
}
