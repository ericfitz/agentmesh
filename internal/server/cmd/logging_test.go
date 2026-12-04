package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// logRun runs the server through run with a stub serve function, logs one
// record through the Config's Logger and returns the exit code and the three
// outputs. extra are further flags.
func logRun(t *testing.T, environ []string, extra ...string) (code int, out, errs string) {
	t.Helper()
	var o, e bytes.Buffer
	serve := func(_ context.Context, c Config) error {
		c.Logger.Warn("lease trouble", "attempt", 3)
		return nil
	}
	args := append([]string{"-listen", "127.0.0.1:0", "-sqlite", filepath.Join(t.TempDir(), "ab.db")}, extra...)
	code = run(context.Background(), withTrust(t, environ, args), environ, &o, &e, serve)
	return code, o.String(), e.String()
}

var logTimeRE = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$`)

func decodeRecord(t *testing.T, line string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("not a JSON record: %q: %v", line, err)
	}
	return m
}

func TestServerLogsJSONToStdout(t *testing.T) {
	code, out, errs := logRun(t, nil)
	if code != 0 || errs != "" {
		t.Fatalf("exit %d, stderr %q", code, errs)
	}
	m := decodeRecord(t, strings.TrimSpace(out))
	if m["msg"] != "lease trouble" || m["level"] != "WARN" || m["attempt"] != float64(3) {
		t.Fatalf("record %v", m)
	}
	if ts, _ := m["time"].(string); !logTimeRE.MatchString(ts) {
		t.Fatalf("time %q is not UTC RFC 3339 with milliseconds", m["time"])
	}
}

func TestServerLogFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "server.log")
	code, out, errs := logRun(t, nil, "-log-file", path)
	if code != 0 || errs != "" {
		t.Fatalf("exit %d, stderr %q", code, errs)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if m := decodeRecord(t, strings.TrimSpace(string(b))); m["msg"] != "lease trouble" {
		t.Fatalf("record %v", m)
	}
	if out != "" {
		t.Fatalf("stdout %q, want empty with log_file set", out)
	}
	if runtime.GOOS != "windows" {
		fi, _ := os.Stat(path)
		di, _ := os.Stat(filepath.Dir(path))
		if fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
			t.Fatalf("file %v, directory %v, want 0600 and 0700", fi.Mode().Perm(), di.Mode().Perm())
		}
	}
}

func TestServerStdoutEmptyWhenLogFileSet(t *testing.T) {
	// The environment variable form; a warning at start (cfg.Warnings) is a
	// log record too, so it must reach the file and not stdout.
	path := filepath.Join(t.TempDir(), "s.log")
	code, out, errs := logRun(t, []string{"AGENTMESH_SERVER_LOG_FILE=" + path, "AGENTMESH_SERVER_LOG_LEVEL=debug"})
	if code != 0 || out != "" || errs != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errs)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "lease trouble") {
		t.Fatalf("file %q lacks the record", b)
	}
}

func TestServerLogFileUnwritableExits2(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory modes")
	}
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(blocker, "sub", "server.log") // a file where a directory must be
	code, out, errs := logRun(t, nil, "-log-file", path)
	if code != 2 {
		t.Fatalf("exit %d, want 2 (stderr %q)", code, errs)
	}
	if want := `agentmesh-server: log_file "` + path + `" is not writable: `; !strings.Contains(errs, want) {
		t.Fatalf("stderr %q lacks %q", errs, want)
	}
	if out != "" {
		t.Fatalf("stdout %q", out)
	}
}

type spyWriter struct {
	io.WriteCloser
	closed *int
}

func (s spyWriter) Close() error { *s.closed++; return s.WriteCloser.Close() }

func TestServerLogFileClosedOnShutdown(t *testing.T) {
	closed := 0
	orig := openLogWriter
	t.Cleanup(func() { openLogWriter = orig })
	openLogWriter = func(path string) io.WriteCloser { return spyWriter{orig(path), &closed} }
	if code, _, errs := logRun(t, nil, "-log-file", filepath.Join(t.TempDir(), "c.log")); code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if closed != 1 {
		t.Fatalf("log writer closed %d times after run returned, want 1", closed)
	}
}

func TestServerLogFileRelativePathAbsolutized(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	var gotPath string
	orig := openLogWriter
	t.Cleanup(func() { openLogWriter = orig })
	openLogWriter = func(path string) io.WriteCloser { gotPath = path; return orig(path) }
	if code, _, errs := logRun(t, nil, "-log-file", "rel/server.log"); code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	want, _ := filepath.EvalSymlinks(dir)
	got, _ := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(gotPath)))
	if !filepath.IsAbs(gotPath) || got != want || filepath.Base(gotPath) != "server.log" {
		t.Fatalf("writer path %q, want %s/rel/server.log", gotPath, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "rel", "server.log")); err != nil {
		t.Fatal(err)
	}
}

func TestServerLogFileKeepsExistingModeAndAppends(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes")
	}
	path := filepath.Join(t.TempDir(), "s.log")
	if err := os.WriteFile(path, []byte("earlier\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := logRun(t, nil, "-log-file", path); code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v, want the existing 0640 kept", fi.Mode().Perm())
	}
}

func TestServerLogFileAppendsOnSecondRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.log")
	for range 2 {
		if code, _, errs := logRun(t, nil, "-log-file", path); code != 0 {
			t.Fatalf("exit %d: %s", code, errs)
		}
	}
	b, _ := os.ReadFile(path)
	if n := strings.Count(string(b), "lease trouble"); n != 2 {
		t.Fatalf("file holds %d records after two starts, want 2: %q", n, b)
	}
}

// TestStartupRecordsAreJSONAndReachLogFile pins that the listening line and the
// unset-issuer notice are JSON log records: they go to log_file (and so not to
// stdout) and are written at any log_level (issue #76 item 8).
func TestStartupRecordsAreJSONAndReachLogFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.log")
	var o, e bytes.Buffer
	serve := func(_ context.Context, c Config) error {
		c.Ready(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 4242})
		return nil
	}
	args := []string{"-listen", "0.0.0.0:0", "-sqlite", filepath.Join(t.TempDir(), "ab.db"),
		"-log-file", path, "-set", "log_level=error"}
	code := run(context.Background(), withTrust(t, nil, args), nil, &o, &e, serve)
	if code != 0 || o.Len() != 0 || e.Len() != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, o.String(), e.String())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var notice, listening map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		m := decodeRecord(t, line)
		msg, _ := m["msg"].(string)
		switch {
		case strings.HasPrefix(msg, "issuer is unset: clients will see http://0.0.0.0:"):
			notice = m
		case strings.HasPrefix(msg, "agentmesh server listening on 127.0.0.1:4242 ("):
			listening = m
		}
	}
	if notice == nil || notice["level"] != "WARN" || notice["issuer"] == "" {
		t.Fatalf("issuer notice record: %v in %q", notice, b)
	}
	if listening == nil || listening["level"] != "INFO" || listening["address"] != "127.0.0.1:4242" ||
		listening["engine"] != "sqlite" || listening["registration"] != "enrollment" ||
		listening["leaf"] == "" || listening["leaf_not_after"] == "" {
		t.Fatalf("listening record: %v in %q", listening, b)
	}
}

// TestLogFileSetPrecedence (issue #76 item 10): -set log_file=X beats the
// -log-file flag (whatever the order on the command line) and the
// environment, and -set log_file= (empty) sends the records back to stdout.
func TestLogFileSetPrecedence(t *testing.T) {
	dir := t.TempDir()
	flagPath, setPath, envPath := filepath.Join(dir, "flag.log"), filepath.Join(dir, "set.log"), filepath.Join(dir, "env.log")

	code, out, errs := logRun(t, []string{"AGENTMESH_SERVER_LOG_FILE=" + envPath}, "-set", "log_file="+setPath, "-log-file", flagPath)
	if code != 0 || out != "" || errs != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errs)
	}
	if b, err := os.ReadFile(setPath); err != nil || !strings.Contains(string(b), "lease trouble") {
		t.Fatalf("-set path: %q, %v", b, err)
	}
	for _, p := range []string{flagPath, envPath} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s was opened although -set log_file won: %v", p, err)
		}
	}

	code, out, errs = logRun(t, []string{"AGENTMESH_SERVER_LOG_FILE=" + envPath}, "-log-file", flagPath, "-set", "log_file=")
	if code != 0 || errs != "" || !strings.Contains(out, "lease trouble") {
		t.Fatalf("empty -set: exit %d, stdout %q, stderr %q", code, out, errs)
	}
	for _, p := range []string{flagPath, envPath} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s was opened although -set log_file= cleared it: %v", p, err)
		}
	}
}
