package client

import (
	"context"
	"crypto"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ericfitz/agentmesh/internal/auth/keys"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/fileacl"
	"github.com/ericfitz/agentmesh/internal/profile"
	"github.com/ericfitz/agentmesh/internal/testkit"
)

// countingRT counts requests by path.
type countingRT struct {
	mu    sync.Mutex
	paths map[string]int
}

func (c *countingRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	if c.paths == nil {
		c.paths = map[string]int{}
	}
	c.paths[r.URL.Path]++
	c.mu.Unlock()
	return http.DefaultTransport.RoundTrip(r)
}

func (c *countingRT) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.paths {
		n += v
	}
	return n
}

// The register command in the missing-credential error is the caller's.
func TestServerOpenWithoutCredentialNamesCaller(t *testing.T) {
	e := testkit.NewProfileEnv(t)
	e.Save(t, profile.Profile{Name: "default", Mode: profile.ModeLocal}, profile.Profile{Name: "lab", Mode: profile.ModeServer, Server: "http://127.0.0.1:1"})
	_, err := Open(context.Background(), Options{Environ: e.Environ, Cwd: t.TempDir(), Profile: "lab", Identity: "pat", RegisterCommand: "agentmesh-mcponly register"})
	if err == nil || !strings.Contains(err.Error(), "run agentmesh-mcponly register") || strings.Contains(err.Error(), "run agentmesh register") {
		t.Fatalf("err %v", err)
	}
}

func TestServerOpenWithoutCredential(t *testing.T) {
	e := testkit.NewProfileEnv(t)
	e.Save(t, profile.Profile{Name: "default", Mode: profile.ModeLocal}, profile.Profile{Name: "lab", Mode: profile.ModeServer, Server: "http://127.0.0.1:1"})
	_, err := Open(context.Background(), Options{Environ: e.Environ, Cwd: t.TempDir(), Profile: "lab", Identity: "pat"})
	if err == nil || !strings.Contains(err.Error(), "run agentmesh register") || !strings.Contains(err.Error(), `"pat"`) || !strings.Contains(err.Error(), `"lab"`) {
		t.Fatalf("err %v", err)
	}
	var re *ResolveError
	if !errors.As(err, &re) {
		t.Fatalf("err %T is not a *ResolveError", err)
	}
}

func TestServerOpenRefusesWideCredential(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Milestone 6 choice 5: the mode check is Unix-only; Windows sets an
		// owner-only ACL on save (credential.TestSaveSetsOwnerOnlyACL).
		t.Skip("Unix modes")
	}
	e := testkit.NewProfileEnv(t)
	e.Save(t, profile.Profile{Name: "lab", Mode: profile.ModeServer, Server: "http://127.0.0.1:1"})
	saveCredential(t, e, "lab", "pat")
	path := filepath.Join(profile.CredentialDir(e.Config, "lab"), "pat")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(context.Background(), Options{Environ: e.Environ, Cwd: t.TempDir(), Profile: "lab"}); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("err %v", err)
	}
}

func TestServerOpenNeverExchangesBeforeFirstCall(t *testing.T) {
	e := testkit.NewProfileEnv(t)
	e.Save(t, profile.Profile{Name: "lab", Mode: profile.ModeServer, Server: "http://127.0.0.1:1"})
	saveCredential(t, e, "lab", "pat")
	rt := &countingRT{}
	// NoDiscover: Open's one call is the discover of the trust step
	// (TestFirstContactPinsAndSaysSo); this test is about the token exchange.
	c, err := Open(context.Background(), Options{Environ: e.Environ, Cwd: t.TempDir(), Profile: "lab", NoDiscover: true, HTTP: &http.Client{Transport: rt}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if n := rt.total(); n != 0 {
		t.Fatalf("%d requests during Open, want 0", n)
	}
	if _, err := os.Stat(filepath.Join(e.Data, "tokens")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Open created the token directory: %v", err)
	}
	// The first call dials (and fails: nothing listens on port 1).
	if _, err := c.Bus.ListChannels(context.Background()); err == nil {
		t.Fatal("ListChannels reached a server on port 1")
	}
}

// The client Source exchanges tokens through must not refresh on a 401 of its
// own: a rejected assertion is one attempt, then an error.
func TestServerTokenEndpoint401IsNotRetried(t *testing.T) {
	var tokens, others atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": srv.URL, "token_endpoint": srv.URL + "/v1/auth/token", "jwks_uri": srv.URL + "/jwks"})
		case "/v1/auth/token":
			tokens.Add(1)
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"type":"about:blank","title":"x","status":401,"code":"unauthenticated","detail":"no"}`))
		default:
			others.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()
	e := testkit.NewProfileEnv(t)
	e.Save(t, profile.Profile{Name: "lab", Mode: profile.ModeServer, Server: srv.URL})
	saveCredential(t, e, "lab", "pat")
	c, err := Open(context.Background(), Options{Environ: e.Environ, Cwd: t.TempDir(), Profile: "lab", NoDiscover: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_, err = c.Bus.ListChannels(context.Background())
	if err == nil {
		t.Fatal("ListChannels succeeded against a server rejecting every assertion")
	}
	if n := tokens.Load(); n != 1 {
		t.Fatalf("%d token requests, want 1", n)
	}
	if n := others.Load(); n != 0 {
		t.Fatalf("%d bearer requests were sent without a token", n)
	}
}

// writeKeyFile writes k as a PEM file at t.TempDir()/agent.pem and restricts it
// to its owner (Windows: keys.WriteFile sets no DACL, Ruling 12).
func writeKeyFile(t *testing.T, k keys.Algorithm) (path string, signer interface{ Public() crypto.PublicKey }) {
	t.Helper()
	s, err := keys.Generate(k)
	if err != nil {
		t.Fatal(err)
	}
	pemb, err := keys.EncodePrivatePEM(s)
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "agent.pem")
	if err := keys.WriteFile(path, pemb); err != nil {
		t.Fatal(err)
	}
	if err := fileacl.OwnerOnly(path); err != nil {
		t.Fatal(err)
	}
	return path, s
}

// TestServerOpenCredentialFileRefusals: a missing file and a wide-mode file are
// ResolveErrors; the latter wraps credential.ErrNotOwnerOnly.
func TestServerOpenCredentialFileRefusals(t *testing.T) {
	e := testkit.NewProfileEnv(t)
	o := Options{Environ: e.Environ, Cwd: t.TempDir(), Profile: "lab", Identity: "pat", Server: "http://127.0.0.1:1"}
	o.Credential = filepath.Join(t.TempDir(), "absent.pem")
	_, err := Open(context.Background(), o)
	var re *ResolveError
	if !errors.As(err, &re) || !strings.Contains(err.Error(), o.Credential) {
		t.Fatalf("missing: %v", err)
	}
	if runtime.GOOS != "windows" {
		path, _ := writeKeyFile(t, keys.EdDSA)
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		o.Credential = path
		_, err := Open(context.Background(), o)
		if !errors.As(err, &re) || !errors.Is(err, credential.ErrNotOwnerOnly) {
			t.Fatalf("wide: %v", err)
		}
	}
}
