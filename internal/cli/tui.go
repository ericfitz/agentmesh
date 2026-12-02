package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ericfitz/agentmesh/internal/client"
	"github.com/ericfitz/agentmesh/internal/diaglog"
	"github.com/ericfitz/agentmesh/internal/procs"
	"github.com/ericfitz/agentmesh/internal/profile"
	"github.com/ericfitz/agentmesh/internal/tui"
)

// testOpenBrowser is nil in production. When set, tui and login -human open
// the sign-in URL through it instead of the system browser.
var testOpenBrowser func(string) error

// testTUIOptions is nil in production. RunTUI applies it last, so a test can
// pin Width and Height (a buffer-backed Output never gets a WindowSizeMsg)
// exactly as testClientOptions pins the Conn.
var testTUIOptions func(*tui.Options)

// testTUITable is nil in production (procs.System). A test sets it to decide
// which pids the diagnostic log sweep sees as dead.
var testTUITable procs.Table

// RunTUI is `agentmesh tui [-profile P] [-identity I] [-log-file PATH]`. Ported from v1
// main.go's tui case at 906dec8, without -config and -as: the identity is
// chosen by Decision 71 like every command. It runs the TUI over the Bus of
// client.Open (local or server mode) and runs the maintenance loop in local
// mode. Exit 0 on a clean quit, 1 with `agentmesh: <err>` on stderr, 2 on a
// usage or resolution error.
func RunTUI(ctx context.Context, args []string, environ []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := newFlagSet("tui", stderr)
	o := client.Options{Environ: environ, Maintenance: true}
	client.Flags(fs, &o)
	logFile := fs.String("log-file", "", "diagnostic log file (default: AGENTMESH_LOG_FILE, then <data dir>/logs/tui-<pid>.log)")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "agentmesh tui: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	// Decision 11: on a local profile with no identity chosen, the TUI is the
	// OS login name; on a server profile it is the human who signs in through
	// the profile's corporate provider (spec 5.3), and the agent identity
	// selection does not apply.
	sel, err := client.SelectProfile(o)
	if err != nil {
		fail(stderr, err)
		return 2
	}
	human := sel.Profile.Mode == profile.ModeServer
	if human {
		if o.Identity != "" {
			_, _ = fmt.Fprintln(stderr, "agentmesh tui: -identity does not apply on a server profile: the identity comes from sign-in")
			return 2
		}
		o.HumanSignIn = true
		o.HumanOpenBrowser = testOpenBrowser
		o.HumanAnnounce = func(u string) { _, _ = fmt.Fprintf(stderr, "agentmesh tui: sign in at %s\n", u) }
	} else {
		o.FallbackIdentity = osUserName()
	}
	o.HumanIdentity = true
	table := procs.System
	if testTUITable != nil {
		table = testTUITable
	}
	log, closeLog, defaultLog := openTUILog(o.Environ, *logFile, stderr, table)
	defer closeLog()
	notice, noticeUp := gatedNotice(stderr)
	// The SQLite open warning reached stderr before the log existed; keep that
	// and record it in the log too (Warn and above, until the screen is up).
	tee := &stderrTee{inner: log.Handler(), w: slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}), up: new(atomic.Bool)}
	o.Logger = slog.New(tee)
	screenUp := func() { noticeUp(); tee.up.Store(true) }
	o.Notice = notice
	conn, code := open(ctx, o, stderr)
	if conn == nil {
		// A start that failed before the screen leaves no per-pid log behind (issue
		// #76 item 10): the error is on stderr. A file the user named stays.
		closeLog()
		if defaultLog != "" {
			_ = os.Remove(defaultLog)
		}
		return code
	}
	screenUp() // trust notices after this point reach the diagnostic log only
	defer func() { _ = conn.Close() }()
	if conn.Human != nil {
		// The screen belongs to the TUI from here on: a sign-in that a 401
		// triggers later is not announced (docs/tui.md).
		conn.Human.SetAnnounce(nil)
	}

	r := conn.Resolved
	configPath := filepath.Join(r.ConfigDir, "config.json")
	cfg, err := profile.Load(configPath)
	if err != nil {
		return fail(stderr, err)
	}
	opts := tui.Options{
		Bus:      conn.Bus,
		Identity: r.Identity,
		// RootThumbprint is "" on a local profile and with no pin.
		RootThumbprint: conn.RootThumbprint(),
		Hint:           hostHint(),
		Input:          stdin,
		Output:         stdout,
		Stderr:         stderr,
		Host: tui.Host{
			ConfigPath:    configPath,
			Describe:      describe(r),
			SaveRailWidth: func(w int) error { return profile.SetTUIRailWidth(configPath, w) },
			ReloadConfig: func() error {
				_, err := profile.Load(configPath)
				return err
			},
		},
	}
	if cfg.TUI != nil {
		opts.Settings = tuiSettings(*cfg.TUI)
		opts.Host.RailWidth = cfg.TUI.RailWidth
	}
	// pending Eric: Milestone 8 item 2. Other live sessions of this identity share
	// its subscriptions and acked mark. Listed before this TUI opens its own.
	if ids, err := conn.Bus.Identities(ctx); err == nil {
		for _, id := range ids {
			if id.Name == r.Identity && len(id.Sessions) > 0 {
				w := fmt.Sprintf("agentmesh tui: identity %s has %d other live session(s); subscriptions and acks are shared with them", r.Identity, len(id.Sessions))
				if !human {
					w += " (pass -identity for a separate name)"
				}
				_, _ = fmt.Fprintln(stderr, w)
				opts.Host.Warnings = append(opts.Host.Warnings, w)
			}
		}
	}
	if testTUIOptions != nil {
		testTUIOptions(&opts)
	}
	if err := tui.Run(ctx, opts); err != nil {
		return fail(stderr, err)
	}
	return 0
}

// openTUILog opens the TUI's per-process diagnostic log (kind "tui") and
// sweeps the logs of dead processes. It runs before the screen comes up, so an
// unwritable path prints one line on stderr and the TUI continues with a
// discard logger; the sweep reports through the log only. The third result is
// the default per-pid path when that is the file in use, else "" (a named file,
// or no log).
func openTUILog(environ []string, path string, stderr io.Writer, table procs.Table) (*slog.Logger, func(), string) {
	dataDir, err := profile.DataDir(environ)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agentmesh: tui: log file not writable: %v; continuing without a log\n", err)
		return slog.New(slog.DiscardHandler), func() {}, ""
	}
	self := os.Getpid()
	log, opened, closeLog, err := diaglog.Open(diaglog.Options{DataDir: dataDir, Kind: "tui", Pid: self, Path: path, Environ: environ})
	if err != nil {
		shown := path
		if shown == "" {
			shown = filepath.Join(dataDir, "logs", fmt.Sprintf("tui-%d.log", self))
		}
		_, _ = fmt.Fprintf(stderr, "agentmesh: tui: log file %s not writable: %v; continuing without a log\n", shown, err)
		log, closeLog = slog.New(slog.DiscardHandler), func() {}
	} else {
		log.Info("tui started", "log", opened)
	}
	// Only a definite procs.ErrGone makes a pid dead: a table that cannot tell
	// leaves the file (ADR 0022 plan ruling 3), and our own pid is alive.
	alive := procs.AliveFunc(table, self)
	if n, err := diaglog.Sweep(filepath.Join(dataDir, "logs"), alive, time.Now()); err != nil {
		log.Warn("sweeping the diagnostic logs failed", "err", err)
	} else if n > 0 {
		log.Info("swept diagnostic logs", "removed", n)
	}
	own := ""
	if def := filepath.Join(dataDir, "logs", fmt.Sprintf("tui-%d.log", self)); err == nil && opened == def {
		own = opened
	}
	return log, closeLog, own
}

// stderrTee passes every record to the log and, until the screen is up, also
// writes Warn and above to stderr, so the SQLite open warning is both shown
// before the screen and recorded.
type stderrTee struct {
	inner slog.Handler
	w     slog.Handler
	up    *atomic.Bool
}

func (h *stderrTee) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l) || (!h.up.Load() && h.w.Enabled(ctx, l))
}

func (h *stderrTee) Handle(ctx context.Context, r slog.Record) error {
	var err error
	if h.inner.Enabled(ctx, r.Level) {
		err = h.inner.Handle(ctx, r.Clone())
	}
	if !h.up.Load() && h.w.Enabled(ctx, r.Level) && !recordShown(r) {
		_ = h.w.Handle(ctx, r)
	}
	return err
}

// recordShown is true for a record that carries client.AttrShown: the user
// already saw its text as a notice or an error, so stderr gets it once.
func recordShown(r slog.Record) bool {
	shown := false
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == client.AttrShown {
			shown = true
			return false
		}
		return true
	})
	return shown
}

func (h *stderrTee) WithAttrs(a []slog.Attr) slog.Handler {
	return &stderrTee{inner: h.inner.WithAttrs(a), w: h.w.WithAttrs(a), up: h.up}
}

func (h *stderrTee) WithGroup(n string) slog.Handler {
	return &stderrTee{inner: h.inner.WithGroup(n), w: h.w.WithGroup(n), up: h.up}
}

// describe is the health overlay's mode line.
func describe(r client.Resolved) string {
	if r.Profile.Mode == profile.ModeServer {
		return "server · " + r.Profile.Server
	}
	return "local · " + profile.SQLitePath(r.Profile, r.DataDir)
}

// tuiSettings maps the config file's tui object to the TUI's own Settings
// (internal/tui imports neither internal/profile nor internal/client).
func tuiSettings(s profile.TUISettings) tui.Settings {
	out := tui.Settings{Theme: s.Theme, Icons: s.Icons, IconMap: s.IconMap, RailWidth: s.RailWidth}
	for _, t := range s.Themes {
		out.Themes = append(out.Themes, tui.ColorTheme(t))
	}
	return out
}

// gatedNotice is a trust Notice that writes to stderr until up is called; the
// TUI owns the screen from then on, and the lines that follow (a refused CRL)
// reach the diagnostic log only.
func gatedNotice(stderr io.Writer) (notice func(line string), up func()) {
	var mu sync.Mutex
	on := false
	return func(line string) {
			mu.Lock()
			defer mu.Unlock()
			if !on {
				_, _ = fmt.Fprintf(stderr, "agentmesh: %s\n", line)
			}
		}, func() {
			mu.Lock()
			on = true
			mu.Unlock()
		}
}
