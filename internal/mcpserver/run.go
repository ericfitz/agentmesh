package mcpserver

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ericfitz/agentmesh/internal/diaglog"
	"github.com/ericfitz/agentmesh/internal/procs"
	"github.com/ericfitz/agentmesh/internal/profile"
	"github.com/ericfitz/agentmesh/internal/sessionstate"
	"github.com/ericfitz/agentmesh/internal/version"
)

// Run serves stdio until the harness closes the connection or a signal
// arrives. It never writes stdout (the protocol owns it) or stderr; every
// diagnostic goes to the per-process diagnostic log (internal/diaglog; the
// file stays after a clean exit, the sweep at the next start removes it once
// its pid is dead).
//
// Order: the log file (never fatal), the harness lookup (done by NewServer: ErrGone or an
// error is logged and the harness reference stays zero), Sweep of the state
// files whose server and harness are both dead, the server, then the Conn
// close. The state files are left in place (choice 10).
func Run(ctx context.Context, o Options) error {
	self := o.Self
	if self == 0 {
		self = os.Getpid()
		o.Self = self
	}
	dataDir := o.DataDir
	if dataDir == "" {
		d, err := profile.DataDir(o.Client.Environ)
		if err != nil {
			return err
		}
		dataDir = d
	}
	if o.Log == nil {
		log, path, closeLog, err := diaglog.Open(diaglog.Options{
			DataDir: dataDir, Kind: "mcp", Pid: self, Path: o.LogFile, Environ: o.Client.Environ,
		})
		if err != nil {
			// An unwritable log never stops the server: it runs without one
			// (nothing may reach stdout or stderr).
			log = slog.New(slog.DiscardHandler)
		} else {
			defer closeLog()
			o.logPath = path
		}
		o.Log = log
	}
	log := o.Log
	if o.Table == nil {
		o.Table = procs.System
	}
	o.Client.Maintenance = true // the local-mode maintenance tick; server mode ignores it

	if n, err := sessionstate.Sweep(dataDir, o.Table); err != nil {
		log.Warn("sweeping the session state files failed", "err", err)
	} else if n > 0 {
		log.Info("swept session state files", "removed", n)
	}

	// The diagnostic logs of dead processes and old backups go too. Only a
	// definite procs.ErrGone makes a pid dead: a table that cannot tell leaves
	// the file (ADR 0022 decision 3), and the process's own pid is alive.
	alive := func(pid int) bool {
		if pid == self {
			return true
		}
		_, err := o.Table.StartTime(pid)
		return !errors.Is(err, procs.ErrGone)
	}
	if n, err := diaglog.Sweep(filepath.Join(dataDir, "logs"), alive, time.Now()); err != nil {
		log.Warn("sweeping the diagnostic logs failed", "err", err)
	} else if n > 0 {
		log.Info("swept diagnostic logs", "removed", n)
	}

	// SIGTERM, SIGINT and SIGHUP end the run through ctx so the Conn closes;
	// a harness that only closes stdin gets there too.
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer stop()

	srv, closeServer, err := NewServer(ctx, o)
	if err != nil {
		return err
	}
	log.Info(o.Edition.Serve()+" started", "version", version.Version, "data", dataDir)
	err = srv.Run(ctx, &mcp.StdioTransport{})
	if cerr := closeServer(); cerr != nil {
		log.Warn("closing the bus failed", "err", cerr)
	}
	if ctx.Err() != nil {
		return nil // a signal is an orderly end
	}
	if err != nil {
		log.Error("server run failed", "err", err)
	}
	return err
}
