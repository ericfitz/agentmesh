package client

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/auth/keys"
	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/bus/remote"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/gen"
	"github.com/ericfitz/agentmesh/internal/profile"
	"github.com/ericfitz/agentmesh/internal/server/cmd"
	"github.com/ericfitz/agentmesh/internal/testkit"
	"github.com/ericfitz/agentmesh/internal/trusttest"
)

// startServer runs `agentmesh-server` on a loopback port over a temp SQLite
// file (open registration) and returns its base URL.
func startServer(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	out, errb := &testkit.LockedBuffer{}, &testkit.LockedBuffer{}
	done := make(chan int, 1)
	// The directory is made before the stop cleanup is registered, so its
	// RemoveAll runs after the server has closed the database (Windows
	// refuses to delete an open file).
	db := filepath.Join(t.TempDir(), "srv.sqlite")
	go func() {
		done <- cmd.Run(ctx, append([]string{"-listen", "127.0.0.1:0", "-sqlite", db}, trusttest.SQLiteSets(t, db)...), nil, out, errb)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("server did not stop")
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if m := listeningRE.FindStringSubmatch(out.String()); m != nil {
			return "http://" + m[1]
		}
		select {
		case code := <-done:
			t.Fatalf("server exited %d: %s %s", code, out.String(), errb.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatalf("no listening line: %s %s", out.String(), errb.String())
	return ""
}

func TestServerOpenExchangesAndCalls(t *testing.T) {
	ctx := context.Background()
	base := startServer(t)
	e := testkit.NewProfileEnv(t)
	registerServerProfile(t, e, base, "pat")
	rt := &countingRT{}
	o := Options{Environ: e.Environ, Cwd: t.TempDir(), Profile: "lab", HTTP: &http.Client{Transport: rt}}

	c, err := Open(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if c.Resolved.Identity != "pat" || c.Resolved.IdentitySource != "credential" || c.Source == nil || c.Local != nil {
		t.Fatalf("resolved %+v", c.Resolved)
	}
	chs, err := c.Bus.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(chs) == 0 || chs[0].Name != "general" {
		t.Fatalf("channels %+v", chs)
	}
	cache := filepath.Join(e.Data, "tokens", "lab", "pat.json")
	fi, err := os.Stat(cache)
	if err != nil {
		t.Fatalf("token cache: %v", err)
	}
	// Windows has no mode bits; the cache's owner-only ACL is checked by
	// credential.TestCacheSaveSetsOwnerOnlyACL.
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("cache mode %v", fi.Mode().Perm())
	}
	if n := rt.count("/v1/auth/token"); n != 1 {
		t.Fatalf("%d exchanges, want 1", n)
	}

	// A second Open reuses the cached bearer: no exchange.
	c2, err := Open(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c2.Close() }()
	if _, err := c2.Bus.ListChannels(ctx); err != nil {
		t.Fatal(err)
	}
	if n := rt.count("/v1/auth/token"); n != 1 {
		t.Fatalf("%d exchanges after the second Open, want 1", n)
	}
}

// A cached bearer the server no longer accepts: the first call is a 401, the
// transport refreshes once and the retry succeeds.
func TestServerStaleCacheRefreshes(t *testing.T) {
	ctx := context.Background()
	base := startServer(t)
	e := testkit.NewProfileEnv(t)
	registerServerProfile(t, e, base, "pat")
	rt := &countingRT{}
	o := Options{Environ: e.Environ, Cwd: t.TempDir(), Profile: "lab", HTTP: &http.Client{Transport: rt}}
	c, err := Open(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Bus.ListChannels(ctx); err != nil {
		t.Fatal(err)
	}
	// Corrupt the cached token but keep it valid-looking.
	cache := filepath.Join(e.Data, "tokens", "lab", "pat.json")
	raw, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	tokKey := ""
	for k, v := range m {
		if s, ok := v.(string); ok && strings.Count(s, ".") == 2 {
			tokKey = k
			m[k] = s[:len(s)-4] + "AAAA"
		}
	}
	if tokKey == "" {
		t.Fatalf("no JWT member in the cache entry: %s", raw)
	}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(cache, b, 0o600); err != nil {
		t.Fatal(err)
	}
	c2, err := Open(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c2.Close() }()
	before := rt.count("/v1/auth/token")
	if _, err := c2.Bus.ListChannels(ctx); err != nil {
		t.Fatalf("ListChannels with a stale cached bearer: %v", err)
	}
	if n := rt.count("/v1/auth/token") - before; n != 1 {
		t.Fatalf("%d exchanges for the stale bearer, want exactly 1", n)
	}
	_ = c.Close()
}

// TestServerOpenWithCredentialFile: -credential signs with the named file and
// leaves the credential store alone.
func TestServerOpenWithCredentialFile(t *testing.T) {
	ctx := context.Background()
	base := startServer(t)
	e := testkit.NewProfileEnv(t)
	path, signer := writeKeyFile(t, keys.EdDSA)
	gc, err := gen.NewClientWithResponses(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Register(ctx, gc, "pat", signer.Public(), ""); err != nil {
		t.Fatal(err)
	}
	c, err := Open(ctx, Options{Environ: e.Environ, Cwd: t.TempDir(), Profile: "lab", Identity: "pat", Server: base, Credential: path})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	h, err := c.Bus.Health(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.Tier != bus.TierIdentity {
		t.Fatalf("tier %q, want identity", h.Tier)
	}
	if _, err := os.Stat(filepath.Join(e.Config, "credentials", "lab")); !os.IsNotExist(err) {
		t.Fatalf("credentials/lab exists: %v", err)
	}
}

var listeningRE = regexp.MustCompile(`listening on (\S+) `)

func (c *countingRT) count(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paths[path]
}

// registerServerProfile registers identity at base with a fresh key saved in
// the credential store of profile "lab", and writes the profile.
func registerServerProfile(t *testing.T, e *testkit.ProfileEnv, base, identity string) {
	t.Helper()
	k, err := keys.Generate(keys.EdDSA)
	if err != nil {
		t.Fatal(err)
	}
	c, err := gen.NewClientWithResponses(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Register(context.Background(), c, identity, k.Public(), ""); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := (credential.Store{Dir: profile.CredentialDir(e.Config, "lab")}).Save(identity, k); err != nil {
		t.Fatal(err)
	}
	e.Save(t, profile.Profile{Name: "default", Mode: profile.ModeLocal}, profile.Profile{Name: "lab", Mode: profile.ModeServer, Server: base})
}
