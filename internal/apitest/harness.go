//go:build apitest

// Package apitest is the API integration suite: the HTTP chain over a real
// store, on the engine AGENTMESH_API_ENGINE names (default postgres).
package apitest

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/handlers/handlerstest"
	"github.com/ericfitz/agentmesh/internal/httpserver"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

// EnvEngine names the suite's engine.
const EnvEngine = "AGENTMESH_API_ENGINE"

// Instance is one server over the run's schema; Proxy gates its own pool's
// sockets. Logs is written while the server runs: read it through LogText.
type Instance struct {
	URL    string
	Issuer string // the settings' issuer (real instances; "" on a stub)
	Client *http.Client
	Env    *storetest.Env
	Store  *store.DB // the instance's own runtime pool
	Logs   *bytes.Buffer
	Proxy  *Proxy
	Stub   *handlerstest.Stub // nil on a real instance
	logMu  *sync.Mutex
	// MaxConns is the instance pool's configured size (the pair budget counts it).
	MaxConns int
}

// LogText returns the instance's log so far.
func (i *Instance) LogText() string {
	i.logMu.Lock()
	defer i.logMu.Unlock()
	return i.Logs.String()
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// Engine is the suite's engine: AGENTMESH_API_ENGINE, postgres when unset;
// any other value is an error naming it.
func Engine() (dialect.Engine, error) {
	v := os.Getenv(EnvEngine)
	switch v {
	case "", "postgres":
		return dialect.Postgres, nil
	case "oracle":
		return dialect.Oracle, nil
	}
	return "", fmt.Errorf("apitest: %s is %q, want postgres or oracle", EnvEngine, v)
}

// Start starts one instance with the production defaults; mods change its
// Deps before New.
func Start(t *testing.T, mods ...func(*httpserver.Deps)) *Instance {
	t.Helper()
	e, err := Engine()
	if err != nil {
		t.Fatal(err)
	}
	env, ok := storetest.EnvOf(e)
	if !ok {
		t.Fatalf("apitest: no %s run: AGENTMESH_TEST_ENGINES must select %s", e, e)
	}
	return start(t, env, mods)
}

// StartPair starts two instances on one schema: two replicas.
func StartPair(t *testing.T, mods ...func(*httpserver.Deps)) (a, b *Instance) {
	t.Helper()
	a = Start(t, mods...)
	return a, start(t, a.Env, mods)
}

func start(t *testing.T, env *storetest.Env, mods []func(*httpserver.Deps)) *Instance {
	t.Helper()
	proxy := newGate()
	cfg := env.Config
	db, err := store.OpenForTest(t.Context(), cfg, proxy.wrap)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	in := &Instance{Env: env, Store: db, Logs: &bytes.Buffer{}, Proxy: proxy, Stub: handlerstest.New(), logMu: &sync.Mutex{}, MaxConns: cfg.MaxOpenConns}
	deps := httpserver.Deps{
		Log:             middleware.NewLogger(lockedWriter{mu: in.logMu, buf: in.Logs}, slog.LevelInfo),
		Impl:            in.Stub,
		Implemented:     handlerstest.Implemented,
		Auth:            tokens.NewStore(db),
		StoreClass:      db.Dialect().Classify,
		AuthLookups:     cfg.MaxOpenConns / 2,
		MaxRequestBytes: 1 << 20,
		Now:             time.Now,
	}
	for _, m := range mods {
		m(&deps)
	}
	h, err := httpserver.New(deps)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	in.URL, in.Client = srv.URL, srv.Client()
	return in
}

// Get sends GET target with tok as the bearer ("" sends none) and returns
// the status and body.
func (i *Instance) Get(t *testing.T, target, tok string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "GET", i.URL+target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := i.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var b bytes.Buffer
	if _, err := b.ReadFrom(resp.Body); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, b.Bytes()
}
