package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/ericfitz/agentmesh/internal/auth/token"
	"github.com/ericfitz/agentmesh/internal/core"
	"github.com/ericfitz/agentmesh/internal/core/channels"
	"github.com/ericfitz/agentmesh/internal/core/embed"
	"github.com/ericfitz/agentmesh/internal/core/identities"
	"github.com/ericfitz/agentmesh/internal/core/maintenance"
	"github.com/ericfitz/agentmesh/internal/core/notify"
	"github.com/ericfitz/agentmesh/internal/core/signingkeys"
	"github.com/ericfitz/agentmesh/internal/server"
	"github.com/ericfitz/agentmesh/internal/slackapi"
	"github.com/ericfitz/agentmesh/internal/slackbridge"
	"github.com/ericfitz/agentmesh/internal/store"
)

// The Slack bridge serves the server's bridge operations structurally
// (internal/server imports no Slack package).
var _ server.Bridges = (*slackbridge.Service)(nil)

// Config is what Serve needs.
type Config struct {
	Listen      string
	Listener    net.Listener         // non-nil: Serve uses it instead of calling Listen, and closes it
	Store       store.Store          // already open; the caller closes it
	Auth        server.Authenticator // nil: RefuseAll
	Notifier    notify.Notifier      // nil: notify.NewMemory()
	Cfg         *core.Config         // nil: core.Defaults()
	Now         func() time.Time     // nil: time.Now (Decision 49)
	ReadTimeout time.Duration        // 0: 30 s (choice 15)
	Logger      *slog.Logger         // nil: discard
	Ready       func(addr net.Addr)  // called once, when listening

	// Registration is the register handler's mode (Decisions 20 and 72). It
	// is required: Serve refuses "" and any value identities.ParseMode
	// rejects, so a mode is never open by omission.
	Registration identities.Mode
	Issuer       *token.Issuer     // nil: local mode, the token endpoint answers 503
	External     []*token.External // configured external issuers (Decision 57)
	// SigningKeys is the leaf manager (ADR 0019 section 4.6): Serve runs its
	// renewal loop and serves the signing key operations through it; nil: the
	// loop is off and those operations answer unavailable.
	SigningKeys *signingkeys.Manager
	Embedder    core.Embedder // nil: text search only; embed.Install when set
	// Inspector judges content writes before they commit; nil: no inspection.
	Inspector core.Inspector

	// Slack is the Slack Web API and Socket Mode client; nil: the Slack bridge
	// is off and bridge calls answer forbidden. SlackCfg configures the bridge
	// built over it.
	Slack    slackapi.Client
	SlackCfg slackbridge.Config

	// ShutdownDelay is how long, after ctx is done, the server answers health
	// 503 while it keeps serving, before the listener closes (setting
	// shutdown_delay_seconds; 0: none). ShutdownTimeout is how long the drain
	// waits for in-flight requests (setting shutdown_timeout_seconds; 0:
	// DefaultShutdownTimeout). Issue #36, ADR 0010 addendum.
	ShutdownDelay   time.Duration
	ShutdownTimeout time.Duration
	// Abort, when non-nil, is closed by a second shutdown signal: Serve then
	// skips the rest of the delay and the drain, stops maintenance and the
	// Slack bridge (releasing their locks within ForceBound) and returns
	// ErrForcedShutdown.
	Abort <-chan struct{}

	// OnTick, when non-nil, is called after every maintenance Tick from the
	// maintenance goroutine.
	OnTick func(ran bool, report []maintenance.JobResult)

	// WrapHandler, when non-nil, wraps the server's HTTP handler (request
	// spans and metrics: internal/server/telemetry, ADR 0023). Nil: none.
	WrapHandler func(http.Handler) http.Handler
}

const (
	defaultReadTimeout = 30 * time.Second
	// DefaultShutdownTimeout is the drain bound when Config.ShutdownTimeout is
	// 0 (the setting's own default is the same 20 s).
	DefaultShutdownTimeout = 20 * time.Second
	// releaseTimeout bounds the maintenance lock release at shutdown.
	releaseTimeout = 5 * time.Second
	// ForceBound bounds how long a forced shutdown (second signal) waits for
	// maintenance and the Slack bridge to release their locks.
	ForceBound = 7 * time.Second
)

// ErrForcedShutdown is what Serve returns after a second shutdown signal; the
// command exits 1 on it.
var ErrForcedShutdown = errors.New("server: shutdown forced by a second signal")

// httpServer builds the http.Server with choice 15's values. WriteTimeout is
// 0: the watch handler's own deadline bounds a long-poll. net/http's own
// errors go to the Logger at error level (or nowhere, like the core's).
func httpServer(c Config, h http.Handler) *http.Server {
	rt := c.ReadTimeout
	if rt == 0 {
		rt = defaultReadTimeout
	}
	log := c.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &http.Server{
		Handler:           h,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelError),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       rt,
		WriteTimeout:      0,
		IdleTimeout:       120 * time.Second,
	}
}

// Serve runs the server until ctx is done. Start-up order (choice 14):
// core.New, EnsureGeneral, the maintenance goroutine, Listen (unless
// Config.Listener is set), Ready, http.Server.
//
// Shutdown (issue #36, ADR 0010 addendum): once ctx is done, health answers
// 503 "shutting down" for Config.ShutdownDelay while everything else serves;
// then open watches end with 204, maintenance and the Slack bridge stop (they
// release their locks) and the listener closes; the drain waits up to
// Config.ShutdownTimeout. Serve returns nil after a clean drain and after the
// maintenance goroutine has returned, the Shutdown error after a drain that
// timed out, and ErrForcedShutdown after Config.Abort closed.
//
// State (Definition of Done D): a second start over the same store finds the
// migrations at their version and general present, so it writes nothing; two
// servers over one Postgres serialize maintenance on the Store lock; two over
// one SQLite file are unsupported (their notifiers cannot see each other); a
// start after a crash finds the lease expired after twice the interval.
func Serve(ctx context.Context, c Config) error {
	if c.Listener != nil {
		// http.Server.Serve closes it once serving; this covers the early
		// returns before that, and a second Close is harmless.
		defer func() { _ = c.Listener.Close() }()
	}
	if c.Store == nil {
		return errors.New("server: a Store is required")
	}
	if _, err := identities.ParseMode(string(c.Registration)); err != nil {
		return fmt.Errorf("server: registration mode: %w", err)
	}
	cfg := core.Defaults()
	if c.Cfg != nil {
		cfg = *c.Cfg
	}
	copts := core.Options{Now: c.Now, Notifier: c.Notifier, Embedder: c.Embedder, Inspector: c.Inspector, Logger: c.Logger}
	if c.SigningKeys != nil { // never a typed nil in the interface
		copts.Trust = c.SigningKeys
		copts.Signer = c.SigningKeys // the server signs human messages (ADR 0019 spec 2)
	}
	cr, err := core.New(c.Store, cfg, copts)
	if err != nil {
		return err
	}
	embed.Install(cr)
	if c.SigningKeys != nil {
		// A change of this process's trust material reloads its issuer and tells
		// the serving core's watchers (a doorbell hint, sequence number 0). The
		// callback runs under the manager's locks: it only invalidates and
		// publishes, both idempotent and non-blocking.
		iss := c.Issuer
		c.SigningKeys.SetOnChange(func() {
			if iss != nil {
				iss.Invalidate()
			}
			cr.Publish(notify.Hint{})
		})
	}
	if err := (channels.Service{Core: cr}).EnsureGeneral(ctx); err != nil {
		return fmt.Errorf("server: creating the general channel: %w", err)
	}

	// Only invalid_auth fails start-up (a wrong token is an operator error);
	// a Slack that cannot be reached leaves the bridge not ready, and Run
	// below retries.
	var bridges server.Bridges
	var br *slackbridge.Service
	if c.Slack != nil {
		scfg := c.SlackCfg
		if scfg.Logger == nil {
			scfg.Logger = c.Logger
		}
		if br, err = slackbridge.New(ctx, cr, c.Slack, scfg); err != nil {
			return fmt.Errorf("server: Slack bridge (slack_bot_token_file, slack_archive_after_done_hours, slack_max_message_chars): %w", err)
		}
		bridges = br
	}

	// mctx is not derived from ctx: the first signal must not stop maintenance
	// during the delay, and the drain stops it explicitly (stopBackground).
	mctx, stopMaint := context.WithCancel(context.WithoutCancel(ctx))
	var wg sync.WaitGroup
	defer stopBackground(cr.Log, stopMaint, &wg, 0)
	m := maintenance.New(cr)
	if br != nil {
		m.Archiver = br
		// The runner competes for the slack-bridge lock beside maintenance and
		// releases it (bounded by its own timeout) when mctx ends; Serve's wait
		// group holds shutdown until then.
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := br.Run(mctx); err != nil {
				cr.Log.Error("slack bridge", "err", err)
			}
		}()
	}
	if c.SigningKeys != nil {
		t := c.SigningKeys.Trust()
		m.Trust = &t
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.SigningKeys.Run(mctx, cr.Notifier())
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		// After the loop has returned no Tick can renew the lock, so the
		// release cannot race one. The deadline is bounded because the
		// caller closes the Store next.
		defer func() {
			rctx, rcancel := context.WithTimeout(context.Background(), releaseTimeout)
			defer rcancel()
			if err := m.Release(rctx); err != nil {
				cr.Log.Error("maintenance lock release", "err", err)
			}
		}()
		t := time.NewTicker(time.Duration(cfg.MaintenanceIntervalSeconds) * time.Second)
		defer t.Stop()
		for {
			select {
			case <-mctx.Done():
				return
			case <-t.C:
				ran, report := m.Tick(mctx)
				logTick(cr.Log, ran, report)
				if c.OnTick != nil {
					c.OnTick(ran, report)
				}
			}
		}
	}()

	ln := c.Listener
	if ln == nil {
		var err error
		if ln, err = Listen(c.Listen); err != nil {
			return fmt.Errorf("server: listen: %w", err)
		}
	}
	if c.Ready != nil {
		c.Ready(ln.Addr())
	}
	drain := server.NewDrain()
	opts := server.Options{Auth: c.Auth, Logger: c.Logger, Registration: c.Registration, Issuer: c.Issuer, External: c.External, Bridges: bridges, Drain: drain}
	// Only a non-nil service: a typed-nil interface would panic instead of
	// answering unavailable.
	if c.SigningKeys != nil {
		opts.SigningKeys = c.SigningKeys
	}
	handler := server.New(cr, opts)
	if c.WrapHandler != nil {
		handler = c.WrapHandler(handler)
	}
	srv := httpServer(c, handler)

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	return shutdown(c, cr.Log, srv, drain, errc, stopMaint, &wg)
}

// shutdown is Serve's end: the delay, then the drain (see Serve). A second
// signal (c.Abort) at any point skips what is left.
func shutdown(c Config, log *slog.Logger, srv *http.Server, drain *server.Drain, errc <-chan error, stopMaint context.CancelFunc, wg *sync.WaitGroup) error {
	forced := func() error {
		_ = srv.Close()
		stopBackground(log, stopMaint, wg, ForceBound)
		return ErrForcedShutdown
	}
	log.Info("shutting down", "delay", c.ShutdownDelay.String())
	drain.NotReady()
	if c.ShutdownDelay > 0 {
		t := time.NewTimer(c.ShutdownDelay)
		defer t.Stop()
		select {
		case <-t.C:
		case <-c.Abort:
			return forced()
		case err := <-errc:
			return err // the server failed during the delay
		}
	}
	timeout := c.ShutdownTimeout
	if timeout <= 0 {
		timeout = DefaultShutdownTimeout
	}
	sctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	drain.EndLongPolls()
	// Maintenance and the bridge release their locks now, so another replica
	// takes them over without waiting for the lease; the listener closes in
	// parallel.
	done := make(chan error, 1)
	go func() { done <- srv.Shutdown(sctx) }()
	bg := make(chan struct{})
	go func() { stopBackground(log, stopMaint, wg, 0); close(bg) }()
	select {
	case err := <-done:
		if err != nil {
			_ = srv.Close()
			return err
		}
	case <-c.Abort:
		return forced()
	}
	select {
	case <-bg:
	case <-c.Abort:
		return forced()
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// stopBackground stops maintenance, the Slack bridge and the signing-key loop
// and waits for them to return (they release their locks on the way out). A
// bound above 0 limits the wait; it is logged when it passes. A second call
// is harmless.
func stopBackground(log *slog.Logger, stop context.CancelFunc, wg *sync.WaitGroup, bound time.Duration) {
	stop()
	if bound <= 0 {
		wg.Wait()
		return
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(bound):
		log.Error("background jobs did not stop in time; their locks are left to expire", "bound", bound.String())
	}
}

// logTick writes the Debug line of one maintenance tick.
func logTick(log *slog.Logger, ran bool, report []maintenance.JobResult) {
	counts := make(map[string]int, len(report))
	for _, r := range report {
		counts[r.Name] = r.N
	}
	log.Debug("maintenance tick", "ran", ran, "jobs", len(report), "counts", counts)
}
