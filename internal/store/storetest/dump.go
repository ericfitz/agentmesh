package storetest

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime/pprof"
	"testing"
)

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// DumpGoroutines writes every goroutine's stack to
// <test name>.goroutines.txt in the run's output directory (AGENTMESH_TEST_OUT,
// which make sets to .local/test-out/<engine>, so the key scan covers the file
// and the halves of the gate never share it), or, with that unset, in
// .local/test-out under the repository root (found from the working
// directory), and logs the path: a watchdog calls it when a
// call that should have ended has not, so the stuck frame is on record.
func DumpGoroutines(t *testing.T) {
	t.Helper()
	dir, err := OutDir()
	if err != nil {
		t.Logf("DumpGoroutines: %v", err)
		return
	}
	if wd, err := os.Getwd(); dir == "" && err == nil {
		for d := wd; ; d = filepath.Dir(d) {
			if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
				dir = filepath.Join(d, ".local", "test-out")
				break
			}
			if d == filepath.Dir(d) {
				break
			}
		}
	}
	if dir == "" {
		t.Log("DumpGoroutines: no repository root found")
		return
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Logf("DumpGoroutines: %v", err)
		return
	}
	path := filepath.Join(dir, unsafeName.ReplaceAllString(t.Name(), "_")+".goroutines.txt")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // a path under the repository's own test output
	if err != nil {
		t.Logf("DumpGoroutines: %v", err)
		return
	}
	defer func() { _ = f.Close() }()
	if err := pprof.Lookup("goroutine").WriteTo(f, 2); err != nil {
		t.Logf("DumpGoroutines: %v", err)
		return
	}
	t.Logf("goroutine dump written to %s", path)
}
