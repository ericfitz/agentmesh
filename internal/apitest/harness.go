//go:build apitest

// Package apitest is the API integration suite: the HTTP chain over a real
// store, on the engine AGENTMESH_API_ENGINE names (default postgres).
package apitest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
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
	Stop         func(context.Context)
	WatchIdle    func() bool
	ReserveWatch func(int64) (func(), error)
	URL          string
	Issuer       string // the settings' issuer (real instances; "" on a stub)
	Client       *http.Client
	Env          *storetest.Env
	Store        *store.DB // the instance's own runtime pool
	Logs         *bytes.Buffer
	Proxy        *Proxy
	Stub         *handlerstest.Stub // nil on a real instance
	logMu        *sync.Mutex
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

// Match the generated route without serving it. A request target can contain
// secrets, so only its contract name may be used in shape diagnostics.
var shapeRoutes = func() *http.ServeMux {
	mux := http.NewServeMux()
	api.HandlerFromMux(nil, mux)
	return mux
}()

// OperationID gives the contract name for a concrete request, or "unknown".
func OperationID(method, target string) string {
	u, err := url.ParseRequestURI(target)
	if err == nil {
		_, pattern := shapeRoutes.Handler(&http.Request{Method: method, URL: u})
		_, path, _ := strings.Cut(pattern, " ")
		if id, ok := api.OperationID(method, path); ok {
			return id
		}
	}
	return "unknown"
}

// CheckShape checks api-02 through api-04 without including response data,
// dynamic keys or decoder errors in the report. Even success bodies carry secrets.
func CheckShape(t *testing.T, operationID string, status int, body []byte) {
	t.Helper()
	if reason := shapeProblem(operationID, status, body); reason != "" {
		t.Errorf("%s HTTP %d: response violates %s", operationID, status, reason)
	}
}

// CheckReplaced verifies that a watch response is a non-retryable 409 replaced
// problem conforming to api-02..04 and carrying none of the wake fields.
func CheckReplaced(t *testing.T, status int, raw []byte) {
	t.Helper()
	var fields map[string]json.RawMessage
	if status != 409 || json.Unmarshal(raw, &fields) != nil || string(fields["code"]) != `"replaced"` || string(fields["retryable"]) != "false" {
		t.Fatalf("held watch HTTP %d, want non-retryable 409 replaced", status)
	}
	CheckShape(t, "watch", status, raw)
	for _, key := range []string{"outcome", "count", "count_capped", "channels", "highest_seq"} {
		if _, ok := fields[key]; ok {
			t.Fatalf("replaced carried %s", key)
		}
	}
}

func shapeProblem(op string, status int, body []byte) string {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var obj map[string]any
	if d.Decode(&obj) != nil || d.Decode(new(any)) != io.EOF {
		return "invalid JSON"
	}
	if obj == nil {
		return "api-04"
	}
	if status != 200 && (status != 201 || op != "openSession") {
		op = ""
	}
	for k, v := range obj {
		if reason := checkValue(v, k, op, false); reason != "" {
			return reason
		}
	}
	return ""
}

// Only a successful response's immediate members have a nonempty operation.
// Names in metadata and context belong to the caller, not to the schema.
func checkValue(v any, key, op string, callerData bool) string {
	if callerData {
		key = ""
	}
	if v == nil || v == "" {
		return "api-04"
	}
	switch key {
	case "id", "seq", "revision", "channel", "sender", "creator", "scope", "inbox",
		"reply_to", "thread_root", "from_seq", "to_seq", "lowest_retained_seq", "next_before", "next_after":
		if key == "id" && op == "openSession" {
			if _, ok := v.(string); !ok {
				return "api-02"
			}
		} else if _, ok := v.(json.Number); !ok {
			return "api-02"
		}
	case "accessed_at", "commit_time", "created_at", "deferred_until", "done_at", "expires_at",
		"last_pass_at", "last_run_at", "lease_expires_at", "leased_until", "reclaimed_at",
		"retired_at", "revoked_at", "set_at", "since", "started_at", "time", "until", "updated_at":
		const layout = api.TimeLayout
		s, _ := v.(string)
		if stamp, err := time.Parse(layout, s); err != nil || stamp.Format(layout) != s {
			return "api-03"
		}
	}
	switch value := v.(type) {
	case json.Number:
		// A search score is fractional. Other numeric members are integers.
		if key != "score" || !strings.ContainsAny(value.String(), ".eE") {
			const maxInteger = 1<<53 - 1
			if n, err := value.Int64(); err != nil || n > maxInteger || n < -maxInteger {
				return "api-02"
			}
		}
	case []any:
		if len(value) == 0 && !emptyArrayAllowed(op, key) {
			return "api-04"
		}
		for _, item := range value {
			if reason := checkValue(item, "", "", callerData); reason != "" {
				return reason
			}
		}
	case map[string]any:
		callerData = callerData || key == "metadata" || key == "context"
		for k, item := range value {
			if reason := checkValue(item, k, "", callerData); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func emptyArrayAllowed(op, key string) bool {
	switch op {
	case "getAcl":
		return key == "entries"
	case "receive":
		return key == "messages"
	case "listAdmins", "listChannels", "listEnrollmentTokens", "listIdentities", "listScopes",
		"listTagSubscriptions", "listTasks", "listTaskComments", "listUsers", "getHistory", "getMemoryHistory",
		"getTaskHistory", "getStatusHistory", "search":
		return key == "items"
	}
	return false
}
