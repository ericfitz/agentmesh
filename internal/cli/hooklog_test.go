package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// hookLogPath is where this process's hook failures go (ADR 0022).
func hookLogPath(dataDir string) string {
	return filepath.Join(dataDir, "logs", fmt.Sprintf("hook-%d.log", os.Getpid()))
}

// A hook that succeeds leaves no file and no logs directory.
func TestHookSuccessLeavesNoFile(t *testing.T) {
	e := newTestEnv(t)
	var out strings.Builder
	if code := runHook(t.Context(), e.Environ, &out, func(_ context.Context) hookResult { return hookResult{out: []byte("ok\n")} }); code != 0 || out.String() != "ok\n" {
		t.Fatalf("exit %d out %q", code, out.String())
	}
	if code := runHook(t.Context(), e.Environ, &out, func(_ context.Context) hookResult { return hookResult{} }); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if _, err := os.Stat(filepath.Join(e.DataDir, "logs")); err == nil {
		t.Fatal("a successful hook created the logs directory")
	}
}

// A failure writes one Error record `hook fell open` with stage and err to
// hook-<pid>.log, mode 0600, and the hook still exits 0.
func TestHookFailureWritesHookLog(t *testing.T) {
	e := newTestEnv(t)
	var out strings.Builder
	code := runHook(t.Context(), e.Environ, &out, func(_ context.Context) hookResult {
		return hookResult{stage: "resolve", err: errors.New("no identity resolves\nfor this directory " + strings.Repeat("x", 2000))}
	})
	if code != 0 || out.String() != "" {
		t.Fatalf("exit %d out %q", code, out.String())
	}
	b, err := os.ReadFile(hookLogPath(e.DataDir))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 1 {
		t.Fatalf("%d lines: %q", len(lines), lines)
	}
	var r map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &r); err != nil {
		t.Fatalf("not JSON: %q: %v", lines[0], err)
	}
	msg, _ := r["err"].(string)
	if r["level"] != "ERROR" || r["msg"] != "hook fell open" || r["stage"] != "resolve" || r["kind"] != "hook" ||
		!strings.HasPrefix(msg, "no identity resolves\nfor this directory") || len(msg) != 1000 {
		t.Fatalf("record %v (err length %d)", r, len(msg))
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(hookLogPath(e.DataDir)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v, %v", fi, err)
		}
	}
}

// A second failure within hookLogQuiet writes no second file (issue #80); one
// after the window does. Fails without the throttle (two files).
func TestHookFailureThrottled(t *testing.T) {
	e := newTestEnv(t)
	logs := filepath.Join(e.DataDir, "logs")
	fail := func(_ context.Context) hookResult { return hookResult{stage: "resolve", err: errors.New("down")} }
	count := func() int {
		m, _ := filepath.Glob(filepath.Join(logs, "hook-*.log"))
		return len(m)
	}
	var out strings.Builder
	runHook(t.Context(), e.Environ, &out, fail)
	if count() != 1 {
		t.Fatalf("first failure: %d files", count())
	}
	// Another process's file, fresh: the next failure stays silent.
	other := filepath.Join(logs, "hook-999999.log")
	if err := os.WriteFile(other, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mine := hookLogPath(e.DataDir)
	if err := os.Remove(mine); err != nil {
		t.Fatal(err)
	}
	if code := runHook(t.Context(), e.Environ, &out, fail); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if count() != 1 {
		t.Fatalf("throttled failure wrote a file: %d files", count())
	}
	old := time.Now().Add(-hookLogQuiet - time.Minute)
	if err := os.Chtimes(other, old, old); err != nil {
		t.Fatal(err)
	}
	runHook(t.Context(), e.Environ, &out, fail)
	if count() != 2 {
		t.Fatalf("after the window: %d files", count())
	}
}
