package cmd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/ericfitz/agentmesh/internal/server/config"
)

// The server's rotation limits (ADR 0022): a log file rotates at 100 MiB,
// keeps 5 backups for at most 30 days and is not compressed.
const (
	logFileMaxMiB     = 100
	logFileMaxBackups = 5
	logFileMaxAgeDays = 30
)

// openLogWriter makes the rotating writer for path. A variable so a test can
// observe the Close at shutdown.
var openLogWriter = func(path string) io.WriteCloser {
	return &lumberjack.Logger{
		Filename:   path,
		MaxSize:    logFileMaxMiB,
		MaxBackups: logFileMaxBackups,
		MaxAge:     logFileMaxAgeDays,
	}
}

// newLogger is the server's JSON logger at cfg's log level (ADR 0022): JSON
// lines on stdout, or, with log_file set, only in that file. The returned
// function closes the file writer (a no-op for stdout) and is safe to call
// twice. An unwritable file is an error naming it; the caller exits 2.
func newLogger(cfg config.Config, stdout io.Writer) (*slog.Logger, func(), error) {
	w, closeFn := stdout, func() {}
	if cfg.LogFile != "" {
		path, err := filepath.Abs(cfg.LogFile)
		if err != nil {
			return nil, nil, fmt.Errorf("log_file %q is not writable: %w", cfg.LogFile, err)
		}
		if err := probeLogFile(path); err != nil {
			return nil, nil, fmt.Errorf("log_file %q is not writable: %w", cfg.LogFile, err)
		}
		lw := openLogWriter(path)
		w, closeFn = lw, func() { _ = lw.Close() }
	}
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: logLevel(cfg.LogLevel), ReplaceAttr: startupLevels})
	return slog.New(startupHandler{h}), closeFn, nil
}

// The start-up records (the listening line and the unset-issuer notice) are
// written at any log_level: they carry one of these two levels, which
// startupHandler always enables and the handler prints as INFO and WARN.
const (
	levelStartupInfo slog.Level = 1000 + iota
	levelStartupWarn
)

// startupHandler enables the two start-up levels whatever log_level says; the
// embedded handler does the rest (it is embedded, not called, so no route
// site is added for TestNoRoutesOutsideTheDocument).
type startupHandler struct{ slog.Handler }

func (h startupHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return l == levelStartupInfo || l == levelStartupWarn || h.Handler.Enabled(ctx, l)
}

func (h startupHandler) WithAttrs(a []slog.Attr) slog.Handler {
	return startupHandler{h.Handler.WithAttrs(a)}
}

func (h startupHandler) WithGroup(n string) slog.Handler {
	return startupHandler{h.Handler.WithGroup(n)}
}

// startupLevels is utcMillis plus the names of the two start-up levels.
func startupLevels(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && a.Key == slog.LevelKey {
		switch a.Value.Any() {
		case levelStartupInfo:
			a.Value = slog.StringValue(slog.LevelInfo.String())
		case levelStartupWarn:
			a.Value = slog.StringValue(slog.LevelWarn.String())
		}
		return a
	}
	return utcMillis(groups, a)
}

// probeLogFile creates the directory (0700) and, when it is missing, the file
// (0600) now, because lumberjack opens lazily and a bad path must fail the
// start, not the first record. An existing file keeps its mode (an operator
// may set 0640 for a log shipper) and its content (a restart appends).
func probeLogFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// utcMillis writes the time as UTC RFC 3339 with milliseconds, the format of
// the client's diagnostic logs (internal/diaglog).
func utcMillis(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
		a.Value = slog.StringValue(a.Value.Time().UTC().Format("2006-01-02T15:04:05.000Z07:00"))
	}
	return a
}
