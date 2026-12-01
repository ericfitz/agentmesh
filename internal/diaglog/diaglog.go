// Package diaglog builds the client's diagnostic logger: one JSON slog file
// per process under <data dir>/logs, rotated by lumberjack (ADR 0022). It
// imports the standard library and lumberjack only.
package diaglog

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"

	"gopkg.in/natefinch/lumberjack.v2"
)

// Client rotation constants (ADR 0022 plan ruling 1): not settings.
const (
	MaxSizeMiB = 5
	MaxBackups = 2
	MaxAgeDays = 7
)

// EnvLogFile names the log file explicitly.
const EnvLogFile = "AGENTMESH_LOG_FILE"

// maxSizeMiB is the rotation size; tests lower it (lumberjack counts whole MiB).
var maxSizeMiB = MaxSizeMiB

// kinds is the one set of file kinds, shared by Open's check and Sweep's pattern.
const kinds = "mcp|tui|hook"

var kindRe = regexp.MustCompile(`^(` + kinds + `)$`)

// Options selects the log file. Several processes sharing one explicit Path
// (or AGENTMESH_LOG_FILE) are unsupported: lumberjack rotates by rename and is
// not safe for multiple writer processes.
type Options struct {
	DataDir string
	Kind    string // mcp, tui or hook
	Pid     int
	Path    string   // explicit path (the -log-file flag), wins over Environ
	Environ []string // KEY=VALUE entries; AGENTMESH_LOG_FILE is read from it
}

// Open resolves the path (Path, else AGENTMESH_LOG_FILE in Environ, else
// <DataDir>/logs/<Kind>-<Pid>.log), creates its directory (0700) and the file
// (0600 on create, then enforced with a chmod except on Windows; on the default
// path the logs directory is chmodded 0700, on an explicit path only the file,
// never the user's directory), and returns a JSON logger carrying pid and kind, the path and a
// close func that closes the writer and keeps the file. On error the path is
// named and the logger and close func are nil.
func Open(o Options) (*slog.Logger, string, func(), error) {
	path := o.Path
	if path == "" {
		path = envValue(o.Environ, EnvLogFile)
	}
	defaultPath := path == ""
	if !defaultPath {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, "", nil, fmt.Errorf("diaglog: resolve log file path %s: %w", path, err)
		}
		path = abs
	}
	if defaultPath {
		if !kindRe.MatchString(o.Kind) {
			return nil, "", nil, fmt.Errorf("diaglog: kind %q is not one of %s", o.Kind, kinds)
		}
		if o.Pid <= 0 {
			return nil, "", nil, fmt.Errorf("diaglog: pid %d is not positive", o.Pid)
		}
		path = filepath.Join(o.DataDir, "logs", fmt.Sprintf("%s-%d.log", o.Kind, o.Pid))
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, "", nil, fmt.Errorf("diaglog: create log directory for %s: %w", path, err)
	}
	// lumberjack opens lazily; create the file now so an unwritable path fails here.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, "", nil, fmt.Errorf("diaglog: open log file %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return nil, "", nil, fmt.Errorf("diaglog: open log file %s: %w", path, err)
	}
	if runtime.GOOS != "windows" {
		if defaultPath {
			if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
				return nil, "", nil, fmt.Errorf("diaglog: restrict log directory of %s: %w", path, err)
			}
		}
		if err := os.Chmod(path, 0o600); err != nil {
			return nil, "", nil, fmt.Errorf("diaglog: restrict log file %s: %w", path, err)
		}
	}
	w := &lumberjack.Logger{
		Filename:   path,
		MaxSize:    maxSizeMiB,
		MaxBackups: MaxBackups,
		MaxAge:     MaxAgeDays,
	}
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo, ReplaceAttr: utcMillis})
	var once sync.Once
	closeFn := func() { once.Do(func() { _ = w.Close() }) }
	return slog.New(h).With("pid", o.Pid, "kind", o.Kind), path, closeFn, nil
}

// envValue returns the last non-empty value of key in environ.
func envValue(environ []string, key string) string {
	for i := len(environ) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(environ[i], key+"="); ok && v != "" {
			return v
		}
	}
	return ""
}

// utcMillis rewrites the top-level time attribute as UTC RFC3339 with
// millisecond precision, e.g. 2026-09-09T17:04:05.123Z (v1 logfile.go; moved
// from internal/mcpserver/run.go).
func utcMillis(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
		a.Value = slog.StringValue(a.Value.Time().UTC().Format("2006-01-02T15:04:05.000Z07:00"))
	}
	return a
}
