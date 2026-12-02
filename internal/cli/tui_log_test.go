package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/client"
	"github.com/ericfitz/agentmesh/internal/procs"
	"github.com/ericfitz/agentmesh/internal/profile"
	"github.com/ericfitz/agentmesh/internal/testkit"
)

// tuiUpAndQuit starts the TUI, waits for its session, quits and returns the
// exit code.
func tuiUpAndQuit(t *testing.T, e *testEnv, args ...string) (*runningTUI, int) {
	t.Helper()
	sam := e.conn(t, "sam")
	r := startTUI(t, e, args...)
	tuiSessionUp(t, sam.Bus, "eric/macmini")
	return r, r.quit(t)
}

func TestTUIOpensDiagnosticLog(t *testing.T) {
	pinTUI(t, 80, 24)
	e := newTestEnv(t)
	r, code := tuiUpAndQuit(t, e, "-identity", "eric")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, r.stderr.String())
	}
	want := filepath.Join(e.DataDir, "logs", fmt.Sprintf("tui-%d.log", os.Getpid()))
	b, err := os.ReadFile(want)
	if err != nil {
		t.Fatalf("diagnostic log: %v", err)
	}
	if !strings.Contains(string(b), `"kind":"tui"`) {
		t.Errorf("log lacks kind tui: %q", b)
	}
}

func TestTUILogFileFlag(t *testing.T) {
	pinTUI(t, 80, 24)
	e := newTestEnv(t)
	path := filepath.Join(t.TempDir(), "mine.log")
	r, code := tuiUpAndQuit(t, e, "-identity", "eric", "-log-file", path)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, r.stderr.String())
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("-log-file path: %v", err)
	}
	def := filepath.Join(e.DataDir, "logs", fmt.Sprintf("tui-%d.log", os.Getpid()))
	if _, err := os.Stat(def); !os.IsNotExist(err) {
		t.Errorf("default log also written: %v", err)
	}
}

func TestTUILogFileUnwritable(t *testing.T) {
	pinTUI(t, 80, 24)
	e := newTestEnv(t)
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(blocker, "sub", "x.log") // a directory component is a file
	r, code := tuiUpAndQuit(t, e, "-identity", "eric", "-log-file", bad)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, r.stderr.String())
	}
	if s := r.stderr.String(); !strings.Contains(s, "agentmesh: tui: log file "+bad+" not writable: ") || !strings.Contains(s, "; continuing without a log") {
		t.Errorf("stderr %q lacks the unwritable-log line", s)
	}
}

func TestTUISweepsStaleLogs(t *testing.T) {
	pinTUI(t, 80, 24)
	e := newTestEnv(t)
	dir := filepath.Join(e.DataDir, "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dead := filepath.Join(dir, "mcp-2147483000.log") // no such process
	own := filepath.Join(dir, fmt.Sprintf("hook-%d.log", os.Getpid()))
	deadFresh := filepath.Join(dir, "hook-2147483002.log") // gone, but younger than 7 days: kept
	for _, p := range []string{dead, own, deadFresh} {
		if err := os.WriteFile(p, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(dead, old, old); err != nil {
		t.Fatal(err)
	}
	if _, code := tuiUpAndQuit(t, e, "-identity", "eric"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Errorf("dead pid's old log not swept: %v", err)
	}
	if _, err := os.Stat(deadFresh); err != nil {
		t.Errorf("dead pid's fresh log removed: %v", err)
	}
	if _, err := os.Stat(own); err != nil {
		t.Errorf("own pid's log removed: %v", err)
	}
}

func TestTUILogFlagUsage(t *testing.T) {
	e := newTestEnv(t)
	var stderr testkit.LockedBuffer
	code := RunTUI(context.Background(), []string{"-log-file"}, e.Environ, strings.NewReader(""), io.Discard, &stderr)
	if code != 2 {
		t.Errorf("missing -log-file value: exit %d", code)
	}
}

// TestClientNilLoggerIsSafe: the TUI hands the client its diagnostic logger
// through Options.Logger; nil (every other caller) must still open.
func TestClientNilLoggerIsSafe(t *testing.T) {
	e := newTestEnv(t)
	o := client.Options{Environ: e.Environ, Identity: "nolog", Logger: nil}
	conn, code := open(context.Background(), o, io.Discard)
	if conn == nil {
		t.Fatalf("open with nil Logger failed: %d", code)
	}
	_ = conn.Close()
}

// openWarnEnv returns an env whose SQLite file exists with mode 0644.
func openWarnEnv(t *testing.T) *testEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix mode bits, so sqlite never warns about the database file's permissions")
	}
	e := newTestEnv(t)
	if _, code := tuiUpAndQuit(t, e, "-identity", "eric", "-log-file", filepath.Join(t.TempDir(), "first.log")); code != 0 {
		t.Fatalf("first run exit %d", code)
	}
	db := filepath.Join(e.DataDir, "agentmesh.sqlite")
	if err := os.Chmod(db, 0o644); err != nil {
		t.Fatal(err)
	}
	return e
}

const openWarning = "readable or writable by other accounts"

func TestTUIOpenWarningOnStderrAndInLog(t *testing.T) {
	pinTUI(t, 80, 24)
	e := openWarnEnv(t)
	path := filepath.Join(t.TempDir(), "w.log")
	r, code := tuiUpAndQuit(t, e, "-identity", "eric", "-log-file", path)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(r.stderr.String(), openWarning) {
		t.Errorf("stderr lacks the open warning: %q", r.stderr.String())
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), openWarning) {
		t.Errorf("log lacks the open warning: %q", b)
	}
}

func TestTUIOpenWarningWithUnwritableLog(t *testing.T) {
	pinTUI(t, 80, 24)
	e := openWarnEnv(t)
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, code := tuiUpAndQuit(t, e, "-identity", "eric", "-log-file", filepath.Join(blocker, "x.log"))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(r.stderr.String(), openWarning) {
		t.Errorf("stderr lacks the open warning: %q", r.stderr.String())
	}
}

type undecidedTable struct{}

func (undecidedTable) Parent(int) (int, error)  { return 0, errors.New("unsupported") }
func (undecidedTable) Comm(int) (string, error) { return "", errors.New("unsupported") }
func (undecidedTable) StartTime(pid int) (int64, error) {
	if pid == 2147483000 {
		return 0, procs.ErrGone
	}
	return 0, errors.New("process table unsupported")
}

// A table that cannot tell leaves a file; only ErrGone sweeps it.
func TestTUISweepKeepsUndecidedPid(t *testing.T) {
	pinTUI(t, 80, 24)
	prev := testTUITable
	testTUITable = undecidedTable{}
	t.Cleanup(func() { testTUITable = prev })
	e := newTestEnv(t)
	dir := filepath.Join(e.DataDir, "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dead := filepath.Join(dir, "mcp-2147483000.log")
	unknown := filepath.Join(dir, "mcp-2147483001.log")
	old := time.Now().Add(-8 * 24 * time.Hour)
	for _, p := range []string{dead, unknown} {
		if err := os.WriteFile(p, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if _, code := tuiUpAndQuit(t, e, "-identity", "eric"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Errorf("gone pid's old log not swept: %v", err)
	}
	if _, err := os.Stat(unknown); err != nil {
		t.Errorf("undecided pid's log removed: %v", err)
	}
}

// TestTUIFailedStartRemovesItsLog (issue #76 item 10): a start that fails
// before the screen leaves no tui-<pid>.log in the logs directory; a file named
// with -log-file stays.
func TestTUIFailedStartRemovesItsLog(t *testing.T) {
	pinTUI(t, 80, 24)
	e := newTestEnv(t)
	e.writeProfile(t, profile.Profile{Name: "lab", Mode: profile.ModeServer, Server: "http://127.0.0.1:1"}) // no oidc: the open fails
	def := filepath.Join(e.DataDir, "logs", fmt.Sprintf("tui-%d.log", os.Getpid()))
	var errb testkit.LockedBuffer
	if code := RunTUI(context.Background(), []string{"-profile", "lab"}, e.Environ, strings.NewReader(""), io.Discard, &errb); code != 2 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	if _, err := os.Stat(def); !os.IsNotExist(err) {
		t.Errorf("the failed start left %s: %v", def, err)
	}

	named := filepath.Join(t.TempDir(), "mine.log")
	errb = testkit.LockedBuffer{}
	if code := RunTUI(context.Background(), []string{"-profile", "lab", "-log-file", named}, e.Environ, strings.NewReader(""), io.Discard, &errb); code != 2 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	if _, err := os.Stat(named); err != nil {
		t.Errorf("a named log file was removed: %v", err)
	}
}
