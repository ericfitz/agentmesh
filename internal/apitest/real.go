//go:build apitest

package apitest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/handlers/delivery"
	"github.com/ericfitz/agentmesh/internal/httpserver"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/wake"
	"github.com/ericfitz/agentmesh/internal/wire"
)

// PairSessionBudget is storetest.PairSessionBudget: see it for what it counts and
// for TestStartRealPair_OracleSessionCount, which counts the sessions of a pair under load.
const PairSessionBudget = storetest.PairSessionBudget

// Sessions is the database sessions the instance holds at most: its pool and
// its wake poller.
func (i *Instance) Sessions() int { return i.MaxConns + 1 }

// PairWorstCase is the sessions a pair can hold at most: both pools, both
// pollers, and the run's owner pool and runtime pool.
func PairWorstCase(a, b *Instance) int { return a.Sessions() + b.Sessions() + a.Env.FixedSessions() }

// realListen is realConfig's listen address; startReal replaces it with the
// address of the instance's own listener.
const realListen = "127.0.0.1:0"

// realConfig is the production configuration of one test instance: the
// defaults of the settings table, the run's store settings.
func realConfig(env *storetest.Env) config.Config {
	sc := env.Config
	return config.Config{
		Listen:                  realListen,
		LogLevel:                slog.LevelInfo,
		MaxRequestBytes:         1 << 20,
		RateRequestsPerMinute:   600,
		RateWriteBytesPerMinute: 8 << 20,
		RateAuthPerMinute:       30,
		DBEngine:                sc.Engine,
		DBMaxOpenConns:          sc.MaxOpenConns,
		DBMaxIdleConns:          sc.MaxIdleConns,
		WakePollInterval:        wake.DefaultInterval,

		AgentTokenLifetime:          60 * time.Minute,
		RegistrationTokenGrace:      10 * time.Minute,
		TaskOwnerGrace:              15 * time.Minute,
		SessionLease:                60 * time.Second,
		SessionRetention:            24 * time.Hour,
		WatchMax:                    50 * time.Second,
		CatchupMaxAge:               24 * time.Hour,
		CatchupMaxMessages:          100,
		MaxSubscriptionsPerIdentity: 10,
		MaxSessionsPerIdentity:      10,
		IdempotencyRetention:        24 * time.Hour,
		InboxesEnabled:              true,
		ChannelCreationOpen:         true,
		Registration:                config.RegistrationOpen,
	}
}

// StartReal starts one instance of the production server over the run's
// schema: wire.Build's handlers, start steps and wake poller, behind the whole
// chain. mods change the configuration before the stores open.
func StartReal(t *testing.T, mods ...func(*config.Config)) *Instance {
	t.Helper()
	env := realEnv(t)
	return startReal(t, env, 0, mods)
}

// TryStartReal runs the same startup path as StartReal, returning any start-step
// failure as an error before calling srv.Start (production's guarantee that
// StartSteps finish before Serve accepts is tested in cmd/agentmesh-server
// TestServe_StartSteps).
func TryStartReal(t *testing.T, mods ...func(*config.Config)) (*Instance, error) {
	t.Helper()
	env := realEnv(t)
	return tryStartReal(t, env, 0, mods)
}

// StartRealWithAddressLimit starts one real instance with httpserver's
// per-source-address limit (AddressLimit) overridden to addrPerMin while
// wire.Build keeps cfg.RateAuthPerMinute for oauth.Attempts, allowing API tests
// to prove the per-(client_id, addr) failed-attempt limiter through production
// wiring without AddressLimit firing first.
func StartRealWithAddressLimit(t *testing.T, addrPerMin int, mods ...func(*config.Config)) *Instance {
	t.Helper()
	env := realEnv(t)
	return startReal(t, env, addrPerMin, mods)
}

// StartRealPair starts two real instances on one schema: two replicas. Each
// pool is sized so that the pair, with both pollers and the owner connection,
// stays within PairSessionBudget (a mod that raises db_max_open_conns past
// that fails the test).
func StartRealPair(t *testing.T, mods ...func(*config.Config)) (a, b *Instance) {
	t.Helper()
	env := realEnv(t)
	pool := env.PairPoolSize()
	if pool < 2 {
		t.Fatalf("apitest: PairSessionBudget %d leaves a pool of %d per instance", PairSessionBudget, pool)
	}
	size := func(c *config.Config) {
		c.DBMaxOpenConns = pool
		c.DBMaxIdleConns = min(c.DBMaxIdleConns, pool)
	}
	all := append([]func(*config.Config){size}, mods...)
	a = startReal(t, env, 0, all)
	b = startReal(t, env, 0, all)
	if n := PairWorstCase(a, b); n > PairSessionBudget {
		t.Fatalf("apitest: a pair holds up to %d sessions, over PairSessionBudget %d", n, PairSessionBudget)
	}
	return a, b
}

func realEnv(t *testing.T) *storetest.Env {
	t.Helper()
	e, err := Engine()
	if err != nil {
		t.Fatal(err)
	}
	env, ok := storetest.EnvOf(e)
	if !ok {
		t.Fatalf("apitest: no %s run: AGENTMESH_TEST_ENGINES must select %s", e, e)
	}
	return env
}

func startReal(t *testing.T, env *storetest.Env, addrLimitOverride int, mods []func(*config.Config)) *Instance {
	t.Helper()
	in, err := tryStartReal(t, env, addrLimitOverride, mods)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func tryStartReal(t *testing.T, env *storetest.Env, addrLimitOverride int, mods []func(*config.Config)) (*Instance, error) {
	t.Helper()
	cfg := realConfig(env)
	for _, m := range mods {
		m(&cfg)
	}
	if cfg.DBMaxOpenConns < 2 {
		t.Fatalf("apitest: db_max_open_conns is %d, at least 2", cfg.DBMaxOpenConns)
	}
	sc := env.Config
	sc.MaxOpenConns, sc.MaxIdleConns = cfg.DBMaxOpenConns, min(cfg.DBMaxIdleConns, cfg.DBMaxOpenConns)

	// The listener is bound first, so the issuer (identity-29) is the origin the
	// instance really serves: no port is reserved and released.
	srv := httptest.NewUnstartedServer(nil)
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().String()
	// As in production, the listener is plain HTTP on a loopback address: every
	// connection is of kind PlainLoopback, so the Host check (api-35) runs.
	srv.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
		return middleware.WithListenerKind(ctx, middleware.PlainLoopback)
	}
	if cfg.Listen == realListen {
		cfg.Listen = addr
	}

	if cfg.Registration == "" { // a mod asked for the default
		cfg.Registration = cfg.DefaultRegistration()
	}

	proxy := newGate()
	db, err := storetest.Connect(t.Context(), env.Engine, func() (*store.DB, error) {
		return store.OpenForTest(t.Context(), sc, proxy.wrap)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	in := &Instance{Env: env, Store: db, Logs: &bytes.Buffer{}, Proxy: proxy, logMu: &sync.Mutex{}, MaxConns: cfg.DBMaxOpenConns}
	log := middleware.NewLogger(lockedWriter{mu: in.logMu, buf: in.Logs}, cfg.LogLevel)

	// The poller lives until cleanup, past the test body's own context use.
	pctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	poller, err := storetest.Connect(pctx, env.Engine, func() (*wake.Poller, error) {
		return wake.Start(pctx, sc, cfg.WakePollInterval, log)
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer scancel()
		_ = poller.StopContext(sctx)
	})

	app, err := wire.Build(cfg, db, log, poller)
	if err != nil {
		srv.Close()
		return nil, err
	}
	if err := wire.RunSteps(t.Context(), app.Steps); err != nil {
		srv.Close()
		return nil, err
	}
	registry := delivery.RegistryForTest(handlers.DeliveryForTest(app.Server))
	in.Stop, in.WatchIdle, in.ReserveWatch = app.Stop, registry.IdleForTest, registry.Reserve
	t.Cleanup(func() {
		if app.Stop != nil {
			sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer scancel()
			app.Stop(sctx)
		}
	})

	authLimit := cfg.RateAuthPerMinute
	if addrLimitOverride > 0 {
		authLimit = addrLimitOverride
	}
	h, err := httpserver.New(httpserver.Deps{
		Log:         log,
		Impl:        app.Server,
		Implemented: app.Implemented,
		Unsupported: app.Unsupported,
		Auth:        app.Auth,
		StoreClass:  db.Dialect().Classify,
		AuthLookups: cfg.AuthLookups(),
		Limits: httpserver.Limits{
			RequestsPerMinute:   cfg.RateRequestsPerMinute,
			WriteBytesPerMinute: cfg.RateWriteBytesPerMinute,
			AuthPerMinute:       authLimit,
		},
		TrustedProxies:  cfg.TrustedProxies,
		MaxRequestBytes: cfg.MaxRequestBytes,
		Now:             time.Now,
		IssuerHost:      middleware.IssuerHost(app.Settings.Issuer),
	})
	if err != nil {
		srv.Close()
		return nil, err
	}
	srv.Config.Handler = h
	srv.Start()
	in.URL, in.Client, in.Issuer = srv.URL, srv.Client(), app.Settings.Issuer
	return in, nil
}

// Do sends method target with a's token as the bearer (nil sends none). A
// non-nil body is sent as JSON (a string or []byte is sent as it is); hdr
// holds header name and value pairs and may replace the defaults. It returns
// the status and the raw body.
func (i *Instance) Do(t *testing.T, method, target string, a *fixture.Agent, body any, hdr ...string) (status int, raw []byte) {
	t.Helper()
	status, raw, err := i.TryDo(t.Context(), method, target, a, body, hdr...)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 0 {
		CheckShape(t, OperationID(method, target), status, raw)
	}
	return status, raw
}

// TryDo is Do returning its failures as an error instead of failing the test,
// so goroutines other than the test's own can use it.
func (i *Instance) TryDo(ctx context.Context, method, target string, a *fixture.Agent, body any, hdr ...string) (status int, raw []byte, err error) {
	if len(hdr)%2 != 0 {
		return 0, nil, fmt.Errorf("apitest: Do takes header name and value pairs, got %d strings", len(hdr))
	}
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = bytes.NewReader([]byte(b))
	case []byte:
		rd = bytes.NewReader(b)
	default:
		enc, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("apitest: encode the body: %w", err)
		}
		rd = bytes.NewReader(enc)
	}
	req, err := http.NewRequestWithContext(ctx, method, i.URL+target, rd)
	if err != nil {
		return 0, nil, err
	}
	if a != nil {
		req.Header.Set("Authorization", "Bearer "+a.Token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k := 0; k+1 < len(hdr); k += 2 {
		req.Header.Set(hdr[k], hdr[k+1])
	}
	resp, err := i.Client.Do(req)
	if err != nil {
		// The client's *url.Error prints the request URL, query included.
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = fmt.Errorf("apitest: %s transport: %w", method, ue.Err)
		}
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err = io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, raw, nil
}

// JSON is Do, decoding a non-empty body into out when out is not nil, and
// returns the status.
func (i *Instance) JSON(t *testing.T, method, target string, a *fixture.Agent, body any, out any, hdr ...string) int {
	t.Helper()
	status, raw := i.Do(t, method, target, a, body, hdr...)
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			// Both the body and the decoder error can contain credentials.
			t.Fatalf("apitest: %s answered HTTP %d with unexpected JSON (%d bytes)", method, status, len(raw))
		}
	}
	return status
}

// Problem decodes an error answer: its code, whether it is retryable and its
// member errors.
func (i *Instance) Problem(t *testing.T, raw []byte) (code string, retryable bool, errs []map[string]any) {
	t.Helper()
	code, retryable, errs, err := i.TryProblem(raw)
	if err != nil {
		t.Fatal(err)
	}
	return code, retryable, errs
}

// Redact is what a failure message may say about a response body: its error
// code when that is a known one, and its size. The body itself can hold a
// credential and the CI logs of a public repository are public.
func Redact(raw []byte) string {
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(raw, &body); err == nil {
		switch body.Error {
		case "invalid_request",
			"unsupported_grant_type",
			"invalid_client",
			"invalid_client_metadata",
			"temporarily_unavailable":
			return body.Error
		}
		if slices.Contains(problem.Codes(), problem.Code(body.Code)) {
			return body.Code
		}
		if body.Error != "" || body.Code != "" {
			return fmt.Sprintf("<unknown> len=%d", len(raw))
		}
	}
	return fmt.Sprintf("len=%d", len(raw))
}

// TryProblem lets a caller include the HTTP status and expected code in
// its failure. An unexpected success can carry credentials, so neither
// the body nor the decoder's error belongs in the diagnostic.
func (i *Instance) TryProblem(raw []byte) (code string, retryable bool, errs []map[string]any, err error) {
	var p struct {
		Code      string           `json:"code"`
		Retryable bool             `json:"retryable"`
		Errors    []map[string]any `json:"errors"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", false, nil, fmt.Errorf("apitest: invalid problem response (%d bytes)", len(raw))
	}
	if p.Code == "" {
		return "", false, nil, fmt.Errorf("apitest: missing problem code (%d bytes)", len(raw))
	}
	return p.Code, p.Retryable, p.Errors, nil
}

// Held starts a request that stops at point and returns the release function,
// which requires status want and returns the response body.
func (i *Instance) Held(t *testing.T, a fixture.Agent, point, method, path string, body any, hdr ...string) func(want int) []byte {
	t.Helper()
	reached, release := hook.Pause(t, point)
	type answer struct {
		status int
		raw    []byte
		err    error
	}
	done := make(chan answer, 1)
	go func() {
		status, raw, err := i.TryDo(t.Context(), method, path, &a, body, hdr...)
		done <- answer{status, raw, err}
	}()
	select {
	case <-reached:
	case got := <-done:
		t.Fatalf("answered before %s: %d %s %v", point, got.status, Redact(got.raw), got.err)
	case <-time.After(30 * time.Second):
		t.Fatalf("did not reach %s", point)
	}
	return func(want int) []byte {
		t.Helper()
		release()
		got := <-done
		if got.status != want || got.err != nil {
			t.Fatalf("held %s HTTP %d %s %v, want %d", method, got.status, Redact(got.raw), got.err, want)
		}
		return got.raw
	}
}
