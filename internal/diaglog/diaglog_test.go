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
			if !isWindows() {
				for _, f := range files {
					if fi, err := os.Stat(f); err == nil && fi.Mode().Perm() != 0o600 {
						t.Fatalf("%s mode %v", f, fi.Mode().Perm())
					}
				}
			}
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

func TestOpenRejectsBadKindAndPid(t *testing.T) {
	dir := t.TempDir()
	cases := []Options{
		{Kind: "../x", Pid: 1}, {Kind: "", Pid: 1}, {Kind: "foo", Pid: 1}, {Kind: "MCP", Pid: 1},
		{Kind: "mcp", Pid: 0}, {Kind: "mcp", Pid: -5},
	}
	for _, o := range cases {
		o.DataDir = dir
		lg, _, c, err := Open(o)
		if err == nil {
			c()
			t.Fatalf("%+v accepted", o)
		}
		if lg != nil || c != nil {
			t.Fatalf("%+v: want nil logger and close", o)
		}
		if o.Pid <= 0 && !strings.Contains(err.Error(), "pid") {
			t.Fatalf("%+v: error %q does not name pid", o, err)
		}
		if o.Pid > 0 && !strings.Contains(err.Error(), "kind") {
			t.Fatalf("%+v: error %q does not name kind", o, err)
		}
	}
	// an explicit Path skips both checks
	_, _, c, err := Open(Options{Kind: "", Pid: 0, Path: filepath.Join(dir, "x", "own.log")})
	if err != nil {
		t.Fatal(err)
	}
	c()
}

func TestOpenTightensModes(t *testing.T) {
	if isWindows() {
		t.Skip("modes are not enforced on Windows")
	}
	data := t.TempDir()
	logs := filepath.Join(data, "logs")
	if err := os.Mkdir(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(logs, "mcp-9.log")
	if err := os.WriteFile(file, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, c, err := Open(Options{DataDir: data, Kind: "mcp", Pid: 9})
	if err != nil {
		t.Fatal(err)
	}
	c()
	if fi, _ := os.Stat(logs); fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(file); fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v", fi.Mode().Perm())
	}
	// explicit path: neither the user's directory nor the existing file is chmodded
	udir := filepath.Join(data, "user")
	if err := os.Mkdir(udir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(udir, 0o755); err != nil {
		t.Fatal(err)
	}
	ufile := filepath.Join(udir, "own.log")
	if err := os.WriteFile(ufile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ufile, 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, c, err = Open(Options{Path: ufile})
	if err != nil {
		t.Fatal(err)
	}
	c()
	if fi, _ := os.Stat(udir); fi.Mode().Perm() != 0o755 {
		t.Fatalf("user dir mode changed to %v", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(ufile); fi.Mode().Perm() != 0o644 {
		t.Fatalf("existing explicit file mode changed to %v, want 0644 kept", fi.Mode().Perm())
	}
}

// TestOpenExplicitTargetModes (issue #76 item 2): a new explicit file is
// created 0600; a symlink to an existing file leaves the target's mode alone;
// /dev/null is not touched.
func TestOpenExplicitTargetModes(t *testing.T) {
	if isWindows() {
		t.Skip("modes are not enforced on Windows")
	}
	dir := t.TempDir()
	fresh := filepath.Join(dir, "fresh.log")
	_, _, c, err := Open(Options{Path: fresh})
	if err != nil {
		t.Fatal(err)
	}
	c()
	if fi, _ := os.Stat(fresh); fi.Mode().Perm() != 0o600 {
		t.Fatalf("new explicit file mode %v, want 0600", fi.Mode().Perm())
	}

	target := filepath.Join(dir, "target.log")
	if err := os.WriteFile(target, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o640); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.log")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	_, _, c, err = Open(Options{Path: link})
	if err != nil {
		t.Fatal(err)
	}
	c()
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o640 {
		t.Fatalf("symlink target mode changed to %v, want 0640", fi.Mode().Perm())
	}

	before, err := os.Stat(os.DevNull)
	if err != nil {
		t.Skip(err)
	}
	_, _, c, err = Open(Options{Path: os.DevNull})
	if err != nil {
		t.Fatal(err)
	}
	c()
	after, _ := os.Stat(os.DevNull)
	if after.Mode() != before.Mode() {
		t.Fatalf("%s mode changed from %v to %v", os.DevNull, before.Mode(), after.Mode())
	}
}

func TestOpenAbsolutizesExplicitPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for name, o := range map[string]Options{
		"flag": {Kind: "mcp", Pid: 1, Path: filepath.Join("rel", "a.log")},
		"env":  {Kind: "mcp", Pid: 1, Environ: []string{"AGENTMESH_LOG_FILE=" + filepath.Join("rel", "b.log")}},
	} {
		_, path, closeFn, err := Open(o)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		closeFn()
		if !filepath.IsAbs(path) {
			t.Errorf("%s: returned path %q is not absolute", name, path)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
