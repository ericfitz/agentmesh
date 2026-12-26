package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"strings"
	"time"

	"github.com/sijms/go-ora/v3/network"

	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/httpserver"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/wake"
	"github.com/ericfitz/agentmesh/internal/wire"
)

// Server-token lookups (api-34): a request waits up to authLookupWait for
// one of the AuthLookups slots, and a lookup runs at most authLookupTimeout.
const (
	authLookupWait    = 500 * time.Millisecond
	authLookupTimeout = 5 * time.Second
)

// checkImplemented is a start check: the implemented set must hold
// getLiveness, which every server implements (health-01).
func checkImplemented(m map[string]bool) error {
	if !m["getLiveness"] {
		return errors.New("the implemented operations lack getLiveness (health-01)")
	}
	return nil
}

// implemented is the set of implemented operations, computed from the stream
// packages; tests replace it.
var implemented = handlers.Implemented

// buildApp composes the app from the open store and the wake poller; tests
// replace it. The poller is nil when a test's startWake returns a fake.
var buildApp = func(cfg config.Config, db *store.DB, log *slog.Logger, poller wakePoller) (wire.App, error) {
	p, _ := poller.(*wake.Poller)
	return wire.Build(cfg, db, log, p)
}

// deps builds the chain's dependencies from cfg and the app.
func deps(cfg config.Config, log *slog.Logger, app wire.App, class func(error) dialect.Class) httpserver.Deps {
	// Load has checked the issuer; one that fails here leaves the host empty,
	// which allows loopback literals and localhost only.
	issuer, _ := cfg.Issuer()
	return httpserver.Deps{
		IssuerHost:        middleware.IssuerHost(issuer),
		Log:               log,
		Impl:              app.Server,
		Implemented:       app.Implemented,
		Unsupported:       app.Unsupported,
		Auth:              app.Auth,
		StoreClass:        class,
		AuthLookups:       cfg.AuthLookups(),
		AuthLookupWait:    authLookupWait,
		AuthLookupTimeout: authLookupTimeout,
		Limits: httpserver.Limits{
			RequestsPerMinute:   cfg.RateRequestsPerMinute,
			WriteBytesPerMinute: cfg.RateWriteBytesPerMinute,
			AuthPerMinute:       cfg.RateAuthPerMinute,
		},
		TrustedProxies:  cfg.TrustedProxies,
		MaxRequestBytes: cfg.MaxRequestBytes,
		BodyReadTimeout: middleware.DefaultBodyReadTimeout,
		Now:             time.Now,
	}
}

// fail writes one line naming the failed step and returns exitFailure.
//
// A start that fails because the Oracle transport is not TLS prints that
// sentinel's own text and nothing wrapped around it (no host).
func fail(w io.Writer, cmd, step string, err error) int {
	for _, s := range []error{store.ErrSessionNotTLS, store.ErrConnNotTLS} {
		if errors.Is(err, s) {
			err = s
		}
	}
	if err == nil {
		_, _ = fmt.Fprintf(w, "agentmesh-server: %s: %s\n", cmd, step)
	} else {
		_, _ = fmt.Fprintf(w, "agentmesh-server: %s: %s: %v\n", cmd, step, err)
	}
	return exitFailure
}

// unreachable reports an error that means the database could not be
// reached: a lost or refused connection, or the connect deadline.
func unreachable(e dialect.Engine, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if c, ok := dialect.ClassifyGo(err); ok && c == dialect.LostConnection {
		return true
	}
	return store.DialectFor(e).Classify(err) == dialect.LostConnection
}

// oraCode names the Oracle error in err (" (ORA-12514)"), so a wrong service
// name can be told from a stopped database; "" when there is none. It adds no
// driver text, which can hold the host.
func oraCode(err error) string {
	var oe *network.OracleError
	if !errors.As(err, &oe) {
		return ""
	}
	return fmt.Sprintf(" (ORA-%05d)", oe.ErrCode)
}

// connectCause names a wallet or TLS failure of an open, in fixed words: the
// error's own text can hold the host, a path or a credential's name. It is ""
// for any other error. go-ora has no wallet error type, so its wallet errors
// are told by their text.
func connectCause(engine dialect.Engine, err error) string {
	var (
		pe      *fs.PathError
		unknown x509.UnknownAuthorityError
		name    x509.HostnameError
		invalid x509.CertificateInvalidError
		record  tls.RecordHeaderError
	)
	switch {
	case engine == dialect.Oracle && errors.As(err, &pe): // only a wallet file is read during an open
		return "wallet: cannot read a wallet file: " + pe.Err.Error()
	case errors.As(err, &unknown):
		return "TLS: the server certificate is signed by an unknown authority"
	case errors.As(err, &name):
		return "TLS: the server certificate does not match the host name"
	case errors.As(err, &invalid):
		return "TLS: the server certificate is expired or otherwise invalid"
	case errors.As(err, &record):
		return "TLS: the server did not answer with TLS"
	case engine == dialect.Oracle && err != nil && strings.Contains(strings.ToLower(err.Error()), "wallet"):
		return "wallet: the wallet file is not valid"
	}
	return ""
}

// openStore opens the store, describing a failure without host, port or
// connect string.
func openStore(ctx context.Context, cfg config.Config, cmd string, stderr io.Writer) (*store.DB, int) {
	db, err := store.Open(ctx, cfg.Store())
	if err == nil {
		return db, exitOK
	}
	if store.DialectFor(cfg.DBEngine).Classify(err) == dialect.LoginRefused {
		return nil, fail(stderr, cmd, "store refused the database login", err)
	}
	// Before unreachable: a file error's errno reads as a network error.
	if cause := connectCause(cfg.DBEngine, err); cause != "" {
		return nil, fail(stderr, cmd, "store: "+cause, nil)
	}
	if ctx.Err() == nil && unreachable(cfg.DBEngine, err) {
		return nil, fail(stderr, cmd, "store unreachable"+oraCode(err), nil)
	}
	return nil, fail(stderr, cmd, "store", err)
}

// plaintextWarning is the message of the record warnPlaintext writes.
const plaintextWarning = "db_allow_plaintext is on: the Postgres connection may be plain text (development only)"

// warnPlaintext writes one warn record to w when db_allow_plaintext is on. The
// logger's minimum level is warn whatever log_level says, so log_level: error
// cannot hide it. It is called before the first database connection.
func warnPlaintext(w io.Writer, cfg config.Config) {
	if cfg.DBAllowPlaintext {
		middleware.NewLogger(w, slog.LevelWarn).Warn(plaintextWarning)
	}
}

type wakePoller interface {
	Stop()
	StopContext(context.Context) error
}

// startWake and wakeStopTimeout are overridden in tests to exercise serve()'s
// bounded poller-stop wiring. Tests that mutate these package globals must not
// run with t.Parallel().
var (
	startWake = func(ctx context.Context, cfg store.Config, interval time.Duration, log *slog.Logger) (wakePoller, error) {
		return wake.Start(ctx, cfg, interval, log)
	}
	wakeStopTimeout = pollerStopTimeout
)

// stopPoller stops the wake poller within timeout, logging at error level if
// an in-flight driver connect outlasts the bound (visible even at log_level error).
func stopPoller(p interface{ StopContext(context.Context) error }, timeout time.Duration, log *slog.Logger) {
	pctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := p.StopContext(pctx); err != nil && log != nil {
		log.Error("wake poller stop timed out")
	}
}

// serve starts in order, stopping at the first failure: configuration, the
// listener rule, the store, the start checks, the wake poller, the app, the
// start steps, the listener. It serves until ctx ends.
func serve(ctx context.Context, cfgPath string, env []string, stdout, stderr io.Writer) int {
	const cmd = "serve"
	cfg, err := config.Load(cfgPath, env)
	if err != nil {
		return fail(stderr, cmd, "configuration", err)
	}
	if err := checkListenRule(cfg.Listen, cfg.TLS()); err != nil {
		return fail(stderr, cmd, "listener rule", err)
	}
	impl, err := implemented()
	if err != nil {
		return fail(stderr, cmd, "start check", err)
	}
	if err := checkImplemented(impl); err != nil {
		return fail(stderr, cmd, "start check", err)
	}
	log := middleware.NewLogger(stdout, cfg.LogLevel)
	warnPlaintext(stdout, cfg)
	db, code := openStore(ctx, cfg, cmd, stderr)
	if db == nil {
		return code
	}
	defer func() { _ = db.Close() }()
	if err := store.CheckStartup(ctx, db); err != nil {
		if unreachable(cfg.DBEngine, err) {
			return fail(stderr, cmd, "store unreachable"+oraCode(err), nil)
		}
		return fail(stderr, cmd, "start check", err)
	}
	poller, err := startWake(ctx, cfg.Store(), cfg.WakePollInterval, log)
	if err != nil {
		if unreachable(cfg.DBEngine, err) {
			return fail(stderr, cmd, "wake poller: store unreachable"+oraCode(err), nil)
		}
		return fail(stderr, cmd, "wake poller", err)
	}
	var pollerStopped bool
	defer func() {
		if !pollerStopped {
			stopPoller(poller, wakeStopTimeout, log)
		}
	}()
	app, err := buildApp(cfg, db, log, poller)
	if err != nil {
		return fail(stderr, cmd, "handler", err)
	}
	if code := serveApp(ctx, cfg, log, app, db.Class, stderr); code != exitOK {
		return code
	}
	pollerStopped = true
	stopPoller(poller, wakeStopTimeout, log)
	log.Info("stopped")
	return exitOK
}

// serveApp runs the app's start steps in order, then opens the listener and
// serves until ctx ends. A failing step stops the start with its name in the
// message and the listener never opens. When the drain begins it calls
// app.Stop (held watches end) and waits for it before returning. app.Maintain
// runs beside the listener and has returned when serveApp does.
func serveApp(ctx context.Context, cfg config.Config, log *slog.Logger, app wire.App, class func(error) dialect.Class, stderr io.Writer) int {
	const cmd = "serve"
	if err := wire.RunSteps(ctx, app.Steps); err != nil {
		return fail(stderr, cmd, "start", err)
	}
	h, err := httpserver.New(deps(cfg, log, app, class))
	if err != nil {
		return fail(stderr, cmd, "handler", err)
	}
	s, err := newServer(cfg, h, log, headerTimeout)
	if err != nil {
		return fail(stderr, cmd, "listener", err)
	}
	log.Info("serving", slog.String("address", s.Addr().String()), slog.Bool("tls", cfg.TLS()))
	stopped := make(chan struct{})
	go func() { //nolint:gosec // ctx has ended when the drain begins; Stop gets its own bounded context
		defer close(stopped)
		<-s.draining
		if app.Stop != nil {
			sctx, cancel := context.WithTimeout(context.Background(), httpDrainTimeout)
			defer cancel()
			app.Stop(sctx)
		}
	}()
	if app.Maintain != nil {
		// Stopped and waited for before serve closes the database, also when
		// the listener fails and ctx has not ended.
		mctx, cancel := context.WithCancel(ctx)
		maintained := make(chan struct{})
		go func() {
			defer close(maintained)
			app.Maintain(mctx)
		}()
		defer func() {
			cancel()
			<-maintained
		}()
	}
	err = s.Run(ctx)
	<-stopped
	if err != nil {
		return fail(stderr, cmd, "server", err)
	}
	return exitOK
}
