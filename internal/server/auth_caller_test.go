package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/auth/token"
	"github.com/ericfitz/agentmesh/internal/core"
)

// callerProbe serves one request through the authenticate middleware and
// returns what the handler behind it saw.
func callerProbe(t *testing.T, a Authenticator, r *http.Request) (id string, c core.Caller, status int) {
	t.Helper()
	h := authenticate(a, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, c = IdentityFrom(r.Context()), core.CallerFrom(r.Context())
		if authErrorFrom(r.Context()) != nil {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return id, c, w.Code
}

func bearerRequest(raw string) *http.Request {
	r := httptest.NewRequest("GET", "/v1/channels", nil)
	r.Header.Set("Authorization", "Bearer "+raw)
	return r
}

func TestBearerCarriesCaller(t *testing.T) {
	e := newEnv(t, envOptions{issuer: true})
	b := Bearer{Verifier: token.Verifier{Own: e.issuer}, Now: e.clock.Now}
	for _, tc := range []struct {
		name string
		in   token.MintInput
		want core.Caller
	}{
		{"human", token.MintInput{Identity: "dana", Kind: token.KindHuman, Email: "dana@example.com"}, core.Caller{Kind: "human", Email: "dana@example.com"}},
		{"agent", token.MintInput{Identity: "pat", Kind: token.KindAgent}, core.Caller{Kind: "agent"}},
	} {
		raw, _, err := e.issuer.Mint(context.Background(), tc.in)
		if err != nil {
			t.Fatalf("%s: Mint: %v", tc.name, err)
		}
		id, c, status := callerProbe(t, b, bearerRequest(raw))
		if id != tc.in.Identity || c != tc.want || status != http.StatusOK {
			t.Fatalf("%s: identity %q caller %+v status %d", tc.name, id, c, status)
		}
	}
}

func TestInProcessHasNoCaller(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil).WithContext(withInprocIdentity(context.Background(), "pat"))
	id, c, _ := callerProbe(t, InProcess{}, r)
	if id != "pat" || c != (core.Caller{}) {
		t.Fatalf("identity %q caller %+v", id, c)
	}
	// A caller already on the incoming context is not carried through.
	r = r.WithContext(core.WithCaller(r.Context(), core.Caller{Kind: "human", Email: "x@example.com"}))
	if _, c, _ = callerProbe(t, InProcess{}, r); c != (core.Caller{}) {
		t.Fatalf("InProcess kept an incoming caller %+v", c)
	}
	if _, c, _ = callerProbe(t, RefuseAll{}, httptest.NewRequest("GET", "/", nil)); c != (core.Caller{}) {
		t.Fatalf("RefuseAll caller %+v", c)
	}
}

func TestBadBearerHasNoCaller(t *testing.T) {
	e := newEnv(t, envOptions{issuer: true})
	b := Bearer{Verifier: token.Verifier{Own: e.issuer}, Now: e.clock.Now}
	raw, _, err := e.issuer.Mint(context.Background(), token.MintInput{Identity: "dana", Kind: token.KindHuman, Email: "dana@example.com"})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	e.clock.Advance(2 * time.Hour) // the issuer's lifetime is one hour
	id, c, status := callerProbe(t, b, bearerRequest(raw))
	if id != "" || c != (core.Caller{}) || status != http.StatusUnauthorized {
		t.Fatalf("identity %q caller %+v status %d", id, c, status)
	}
}
