package oauth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

type fakeClientStore struct {
	views    map[string]access.IdentityView
	creds    map[int64]identities.Credential
	keys     map[int64][]credential.JWK // by credential id
	err      error
	calls    int
	keyReads int
}

func (f *fakeClientStore) LookupClient(_ context.Context, _ dialect.Queryer, name string) (access.IdentityView, identities.Credential, bool, error) {
	f.calls++
	if f.err != nil {
		return access.IdentityView{}, identities.Credential{}, false, f.err
	}
	v, ok := f.views[name]
	if !ok {
		return access.IdentityView{}, identities.Credential{}, false, ports.ErrNotFound
	}
	c, hasCred := f.creds[v.ID()]
	return v, c, hasCred, nil
}

func (f *fakeClientStore) CredentialKeys(_ context.Context, _ dialect.Queryer, credentialID int64) ([]credential.JWK, error) {
	f.keyReads++
	return f.keys[credentialID], f.err
}

func (f *fakeClientStore) RecordJTI(_ context.Context, _ *sql.Tx, _ int64, _ string, _ time.Time) error {
	return f.err
}

func ctxWithPresented(p Presented) context.Context {
	return context.WithValue(context.Background(), presentedKey{}, p)
}

func TestAuthenticator_ClientBasic(t *testing.T) {
	rawSec, hash, err := credential.New(credential.Secret)
	if err != nil {
		t.Fatal(err)
	}
	// Bootstrap-style long secret (100 bytes, amsec_ prefix) must also authenticate.
	longSec := "amsec_" + strings.Repeat("b", 94)
	longHash := credential.Hash(longSec)

	store := &fakeClientStore{
		views: map[string]access.IdentityView{
			"agent-1":  access.NewIdentityView(10, "agent-1", access.Agent, false, nil, false),
			"boot-1":   access.NewIdentityView(11, "boot-1", access.Agent, false, nil, false),
			"retired":  access.NewIdentityView(12, "retired", access.Agent, false, nil, true),
			"server":   access.NewIdentityView(1, "server", access.Server, false, nil, false),
			"human-1":  access.NewIdentityView(13, "human-1", access.Human, false, nil, false),
			"revoked":  access.NewIdentityView(14, "revoked", access.Agent, false, nil, false),
			"jwt-only": access.NewIdentityView(15, "jwt-only", access.Agent, false, nil, false),
		},
		creds: map[int64]identities.Credential{
			1:  {ID: 1, Kind: authMethodSecret, SecretHash: hash},
			10: {ID: 100, Kind: authMethodSecret, SecretHash: hash},
			11: {ID: 101, Kind: authMethodSecret, SecretHash: longHash},
			12: {ID: 102, Kind: authMethodSecret, SecretHash: hash},
			13: {ID: 103, Kind: authMethodSecret, SecretHash: hash},
			15: {ID: 105, Kind: "private_key_jwt", SecretHash: hash},
		},
	}

	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	attempts := NewAttempts(3, func() time.Time { return now })
	auth := &Authenticator{
		creds:    store,
		attempts: attempts,
		issuer:   "http://127.0.0.1:8420",
		queryer:  func() dialect.Queryer { return nil },
	}

	// 1. Valid generated 49-byte secret succeeds.
	got, err := auth.Client(ctxWithPresented(Presented{Basic: true, ClientID: "agent-1", Secret: rawSec}), map[string]string{"grant_type": "client_credentials"}, "192.0.2.1")
	if err != nil {
		t.Fatalf("valid basic: %v", err)
	}
	if got.View.ID() != 10 || got.CredentialID != 100 || got.Method != authMethodSecret {
		t.Fatalf("got = %+v", got)
	}

	// 2. Valid >49-byte bootstrap secret succeeds.
	got, err = auth.Client(ctxWithPresented(Presented{Basic: true, ClientID: "boot-1", Secret: secret.New(longSec)}), map[string]string{"grant_type": "client_credentials"}, "192.0.2.1")
	if err != nil {
		t.Fatalf("valid bootstrap basic: %v", err)
	}
	if got.View.ID() != 11 || got.CredentialID != 101 {
		t.Fatalf("got = %+v", got)
	}

	// 3. Every Basic failure class makes exactly 1 joined LookupClient call and returns ErrClient.
	failures := map[string]struct {
		p         Presented
		form      map[string]string
		addr      string
		wantCalls int
	}{
		"unknown client":      {Presented{Basic: true, ClientID: "no-such", Secret: rawSec}, nil, "192.0.2.50", 1},
		"wrong secret":        {Presented{Basic: true, ClientID: "agent-1", Secret: secret.New("amsec_wrong")}, nil, "192.0.2.51", 1},
		"retired agent":       {Presented{Basic: true, ClientID: "retired", Secret: rawSec}, nil, "192.0.2.52", 1},
		"server identity":     {Presented{Basic: true, ClientID: "server", Secret: rawSec}, nil, "192.0.2.53", 1},
		"human identity":      {Presented{Basic: true, ClientID: "human-1", Secret: rawSec}, nil, "192.0.2.54", 1},
		"revoked credential":  {Presented{Basic: true, ClientID: "revoked", Secret: rawSec}, nil, "192.0.2.55", 1},
		"jwt cred with basic": {Presented{Basic: true, ClientID: "jwt-only", Secret: rawSec}, nil, "192.0.2.56", 1},
		"bearer refused":      {Presented{Bearer: secret.New("amtok_abc")}, nil, "192.0.2.57", 0},
		"missing credentials": {Presented{}, map[string]string{"grant_type": "client_credentials"}, "192.0.2.58", 0},
	}
	for name, tc := range failures {
		t.Run(name, func(t *testing.T) {
			before := store.calls
			_, err := auth.Client(ctxWithPresented(tc.p), tc.form, tc.addr)
			if !errors.Is(err, ErrClient) {
				t.Fatalf("%s: err = %v, want ErrClient", name, err)
			}
			if delta := store.calls - before; delta != tc.wantCalls {
				t.Fatalf("%s: LookupClient calls = %d, want %d", name, delta, tc.wantCalls)
			}
		})
	}

	// 3b. Combining Basic with form client_id or assertion parameters is invalid_request (400).
	multiAuth := map[string]map[string]string{
		"basic plus form id":        {"client_id": "agent-1"},
		"basic plus assertion":      {"client_assertion": "jwt"},
		"basic plus assertion type": {"client_assertion_type": "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
	}
	for name, form := range multiAuth {
		t.Run(name, func(t *testing.T) {
			_, err := auth.Client(ctxWithPresented(Presented{Basic: true, ClientID: "agent-1", Secret: rawSec}), form, "192.0.2.60")
			oerr, ok := errors.AsType[*Error](err)
			if !ok || oerr.Status != 400 || oerr.Code != "invalid_request" {
				t.Fatalf("%s: err = %v, want 400 invalid_request", name, err)
			}
		})
	}

	// 4. Per-(client_id, addr) rate limit: successes never count; 3 failures block the 4th with 429
	//    without touching the store; another client_id from the same addr is not blocked; store outage does not count.
	for range 5 {
		if _, err := auth.Client(ctxWithPresented(Presented{Basic: true, ClientID: "agent-1", Secret: rawSec}), nil, "192.0.2.99"); err != nil {
			t.Fatalf("success counted against attempts: %v", err)
		}
	}
	for range 3 {
		if _, err := auth.Client(ctxWithPresented(Presented{Basic: true, ClientID: "agent-1", Secret: secret.New("bad")}), nil, "192.0.2.99"); !errors.Is(err, ErrClient) {
			t.Fatalf("failure err = %v, want ErrClient", err)
		}
	}
	beforeCalls := store.calls
	_, err = auth.Client(ctxWithPresented(Presented{Basic: true, ClientID: "agent-1", Secret: rawSec}), nil, "192.0.2.99")
	oerr, ok := errors.AsType[*Error](err)
	if !ok || oerr.Status != 429 || oerr.Code != "temporarily_unavailable" || oerr.RetryAfter < time.Second {
		t.Fatalf("4th attempt err = %+v, want 429 temporarily_unavailable with RetryAfter", err)
	}
	if store.calls != beforeCalls {
		t.Fatalf("blocked attempt reached store: calls delta=%d", store.calls-beforeCalls)
	}
	if _, err := auth.Client(ctxWithPresented(Presented{Basic: true, ClientID: "boot-1", Secret: secret.New(longSec)}), nil, "192.0.2.99"); err != nil {
		t.Fatalf("other client on same addr blocked: %v", err)
	}

	// Store outage passes through without recording a failure.
	outage := errors.New("db unreachable")
	store.err = outage
	for range 5 {
		if _, err := auth.Client(ctxWithPresented(Presented{Basic: true, ClientID: "boot-1", Secret: secret.New(longSec)}), nil, "192.0.2.77"); !errors.Is(err, outage) {
			t.Fatalf("outage err = %v, want outage", err)
		}
	}
	store.err = nil
	if _, err := auth.Client(ctxWithPresented(Presented{Basic: true, ClientID: "boot-1", Secret: secret.New(longSec)}), nil, "192.0.2.77"); err != nil {
		t.Fatalf("after outage recovery: %v (outage must not count as failure)", err)
	}
}

// A refused assertion takes the same store reads whether or not the client
// exists, and a client without keys is refused even when its assertion
// verifies under dummyKeys.
func TestClientAssertion_UnknownClientSameSteps(t *testing.T) {
	if err := credential.CheckJWKS(dummyKeys); err != nil {
		t.Fatal(err)
	}
	issuer := "https://issuer.test"
	known, dummy := genTestEdKey(t, ""), genTestEdKey(t, "")
	saved := dummyKeys
	t.Cleanup(func() { dummyKeys = saved })
	dummyKeys = []credential.JWK{dummy.jwk}
	store := &fakeClientStore{
		views: map[string]access.IdentityView{
			"known":  access.NewIdentityView(20, "known", access.Agent, false, nil, false),
			"secret": access.NewIdentityView(21, "secret", access.Agent, false, nil, false),
		},
		creds: map[int64]identities.Credential{
			20: {ID: 200, Kind: authMethodJWT},
			21: {ID: 210, Kind: authMethodSecret},
		},
		keys: map[int64][]credential.JWK{200: {known.jwk}},
	}
	clocks := 0
	a := NewAuthenticator(nil, store, nil, issuer)
	a.queryer = func() dialect.Queryer { return nil }
	a.clockNow = func(context.Context) (time.Time, error) { clocks++; return time.Now(), nil }
	a.recordJTI = func(context.Context, int64, string, time.Time) error { t.Fatal("recorded"); return nil }
	for _, id := range []string{"known", "secret", "unknown"} {
		store.calls, store.keyReads, clocks = 0, 0, 0
		now := time.Now()
		raw := signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{
			"iss": id, "sub": id, "aud": issuer, "iat": now.Unix(), "exp": now.Add(2 * time.Minute).Unix(), "jti": "j",
		}), dummy.priv)
		form := map[string]string{"client_id": id, "client_assertion_type": AssertionTypeJWTBearer, "client_assertion": raw}
		if _, err := a.Client(ctxWithPresented(Presented{}), form, "192.0.2.1"); !errors.Is(err, ErrClient) {
			t.Fatalf("%s: %v, want ErrClient", id, err)
		}
		if store.calls != 1 || store.keyReads != 1 || clocks != 1 {
			t.Errorf("%s: lookups=%d key reads=%d clock reads=%d, want 1 each", id, store.calls, store.keyReads, clocks)
		}
	}
}

func TestClientAssertion_Accepted(t *testing.T) {
	issuer := "https://issuer.test"
	k := genTestEdKey(t, "")
	store := &fakeClientStore{
		views: map[string]access.IdentityView{"known": access.NewIdentityView(20, "known", access.Agent, false, nil, false)},
		creds: map[int64]identities.Credential{20: {ID: 200, Kind: authMethodJWT}},
		keys:  map[int64][]credential.JWK{200: {k.jwk}},
	}
	now := time.Now()
	a := NewAuthenticator(nil, store, nil, issuer)
	a.queryer = func() dialect.Queryer { return nil }
	a.clockNow = func(context.Context) (time.Time, error) { return now, nil }
	var recorded string
	a.recordJTI = func(_ context.Context, id int64, jti string, _ time.Time) error {
		recorded = fmt.Sprintf("%d %s", id, jti)
		return nil
	}
	raw := signEdRaw(`{"alg":"EdDSA"}`, mustJSON(t, map[string]any{
		"iss": "known", "sub": "known", "aud": issuer, "iat": now.Unix(), "exp": now.Add(2 * time.Minute).Unix(), "jti": "j1",
	}), k.priv)
	form := map[string]string{"client_id": "known", "client_assertion_type": AssertionTypeJWTBearer, "client_assertion": raw}
	got, err := a.Client(ctxWithPresented(Presented{}), form, "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	if got.View.ID() != 20 || got.CredentialID != 200 || got.Method != authMethodJWT || recorded != "20 j1" {
		t.Fatalf("client = %+v, recorded %q", got, recorded)
	}
}

// With the attempt limiter wired and no source address, authentication fails
// instead of running unlimited.
func TestAuthenticator_NoSourceAddressFails(t *testing.T) {
	a := NewAuthenticator(nil, nil, NewAttempts(1, time.Now), "")
	_, err := a.Client(t.Context(), nil, "")
	if err == nil || errors.Is(err, ErrClient) {
		t.Fatalf("err = %v, want a server fault", err)
	}
}
