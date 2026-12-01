package diaglog

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func readRecords(t *testing.T, path string) []map[string]any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		out = append(out, m)
	}
	return out
}

func TestOpenWritesJSONLine(t *testing.T) {
	dir := t.TempDir()
	lg, path, closeFn, err := Open(Options{DataDir: dir, Kind: "mcp", Pid: 4242})
	if err != nil {
		t.Fatal(err)
	}
	lg.Info("hello", "k", "v")
	closeFn()
	closeFn() // idempotent
	if want := filepath.Join(dir, "logs", "mcp-4242.log"); path != want {
		t.Fatalf("path = %q, want %q", path, want)
	}
	recs := readRecords(t, path)
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1", len(recs))
	}
	r := recs[0]
	ts, _ := r["time"].(string)
	if !regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$`).MatchString(ts) {
		t.Fatalf("time %q is not UTC millis", ts)
	}
	if r["pid"] != float64(4242) || r["kind"] != "mcp" || r["msg"] != "hello" {
		t.Fatalf("record = %v", r)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("close deleted the file: %v", err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm()&0o077 != 0 && !isWindows() {
		t.Fatalf("file mode %v", fi.Mode())
	}
}

func isWindows() bool { return os.PathSeparator == '\\' }

func TestOpenPathPrecedence(t *testing.T) {
	dir := t.TempDir()
	explicit := filepath.Join(dir, "a", "explicit.log")
	env := filepath.Join(dir, "b", "env.log")
	_, p, c, err := Open(Options{DataDir: dir, Kind: "tui", Pid: 1, Path: explicit, Environ: []string{"AGENTMESH_LOG_FILE=" + env}})
	if err != nil || p != explicit {
		t.Fatalf("Path: %q %v", p, err)
	}
	c()
	_, p, c, err = Open(Options{DataDir: dir, Kind: "tui", Pid: 1, Environ: []string{"X=1", "AGENTMESH_LOG_FILE=" + env}})
	if err != nil || p != env {
		t.Fatalf("env: %q %v", p, err)
	}
	c()
	_, p, c, err = Open(Options{DataDir: dir, Kind: "tui", Pid: 1, Environ: []string{"AGENTMESH_LOG_FILE="}})
	if err != nil || p != filepath.Join(dir, "logs", "tui-1.log") {
		t.Fatalf("default: %q %v", p, err)
	}
	c()
}

func TestTwoProcessesTwoFiles(t *testing.T) {
	dir := t.TempDir()
	l1, p1, c1, err := Open(Options{DataDir: dir, Kind: "mcp", Pid: 10})
	if err != nil {
		t.Fatal(err)
	}
	l2, p2, c2, err := Open(Options{DataDir: dir, Kind: "mcp", Pid: 11})
	if err != nil {
		t.Fatal(err)
	}
	l1.Info("one")
	l2.Info("two")
	c1()
	c2()
	if p1 == p2 {
		t.Fatal("same path")
	}
	if r := readRecords(t, p1); len(r) != 1 || r[0]["msg"] != "one" {
		t.Fatalf("p1 = %v", r)
	}
	if r := readRecords(t, p2); len(r) != 1 || r[0]["msg"] != "two" {
		t.Fatalf("p2 = %v", r)
	}
}

func TestRotationBounded(t *testing.T) {
	old := maxSizeMiB
	maxSizeMiB = 1
	t.Cleanup(func() { maxSizeMiB = old })
	dir := t.TempDir()
	lg, _, closeFn, err := Open(Options{DataDir: dir, Kind: "mcp", Pid: 7})
	if err != nil {
		t.Fatal(err)
	}
	blob := strings.Repeat("x", 4096)
	for i := 0; i < 1500; i++ { // about 6 MiB, several rotations
		lg.Info("fill", "blob", blob)
		if i%100 == 0 {
			time.Sleep(2 * time.Millisecond) // distinct backup timestamps
		}
	}
	closeFn()
	logs := filepath.Join(dir, "logs")
	deadline := time.Now().Add(5 * time.Second)
	for {
		files, err := List(logs)
		if err != nil {
			t.Fatal(err)
		}
		if len(files) <= MaxBackups+1 && len(files) >= 2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("files = %v, want 2..%d", files, MaxBackups+1)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestOpenUnwritablePath(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(blocker, "sub", "x.log")
	lg, _, closeFn, err := Open(Options{DataDir: dir, Kind: "mcp", Pid: 1, Path: bad})
	if err == nil {
		closeFn()
		t.Fatal("want error")
	}
	if lg != nil || closeFn != nil {
		t.Fatal("want nil logger and close on error")
	}
	if !strings.Contains(err.Error(), bad) {
		t.Fatalf("error %q does not name %q", err, bad)
	}
}
