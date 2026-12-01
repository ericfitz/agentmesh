package logfile

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/filelock"
)

func size(t *testing.T, path string) int64 {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Size()
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func TestRotatesAtTheCapAndKeepsTheFileCount(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.log")
	o := Options{MaxBytes: 100, Files: 3}
	line := []byte(strings.Repeat("a", 49) + "\n") // two lines fill the cap
	for i := 0; i < 20; i++ {
		if err := AppendWith(o, p, line); err != nil {
			t.Fatal(err)
		}
	}
	if !exists(p+".1") || !exists(p+".2") {
		t.Fatal("expected x.log.1 and x.log.2")
	}
	if exists(p + ".3") {
		t.Fatal("x.log.3 exists with Files=3")
	}
	for _, f := range []string{p, p + ".1", p + ".2"} {
		if s := size(t, f); s > 100 {
			t.Fatalf("%s is %d bytes, over the cap", f, s)
		}
	}
}

// Files=2 is the default: the active file and one rotated one.
func TestDefaultsAreOneMiBAndTwoFiles(t *testing.T) {
	t.Setenv(EnvMaxBytes, "")
	t.Setenv(EnvFiles, "")
	if o := FromEnv(); o.MaxBytes != 1<<20 || o.Files != 2 {
		t.Fatalf("defaults = %+v", o)
	}
}

func TestEnvOverridesAndRejectsBadValues(t *testing.T) {
	t.Setenv(EnvMaxBytes, "4096")
	t.Setenv(EnvFiles, "5")
	if o := FromEnv(); o.MaxBytes != 4096 || o.Files != 5 {
		t.Fatalf("env = %+v", o)
	}
	for _, bad := range []string{"0", "-3", "abc", "1.5"} {
		t.Setenv(EnvMaxBytes, bad)
		t.Setenv(EnvFiles, bad)
		if o := FromEnv(); o.MaxBytes != DefaultMaxBytes || o.Files != DefaultFiles {
			t.Fatalf("value %q: %+v, want the defaults", bad, o)
		}
	}
}

func TestSingleFileDiscardsTheActiveFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.log")
	o := Options{MaxBytes: 10, Files: 1}
	for i := 0; i < 10; i++ {
		if err := AppendWith(o, p, []byte("0123456789\n")); err != nil {
			t.Fatal(err)
		}
	}
	if exists(p + ".1") {
		t.Fatal("x.log.1 exists with Files=1")
	}
	if s := size(t, p); s > 22 {
		t.Fatalf("size %d", s)
	}
}

// Second run and leftovers: a stale x.log.1 from an earlier run is replaced by
// the next rotation, and a stray x.log.lock (no process holds it) does not stop
// a rotation.
func TestLeftoverRotatedFileAndStrayLock(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x.log")
	if err := os.WriteFile(p+".1", []byte("stale\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p+".lock", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.Repeat("b", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	o := Options{MaxBytes: 100, Files: 2}
	if err := AppendWith(o, p, []byte("fresh\n")); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p + ".1")
	if strings.Contains(string(b), "stale") || len(b) != 100 {
		t.Fatalf("x.log.1 = %q, want the old active file", b)
	}
	if b, _ := os.ReadFile(p); string(b) != "fresh\n" {
		t.Fatalf("x.log = %q", b)
	}
}

// A writer that cannot get the lock appends without rotating and does not wait.
func TestLockHeldMeansAppendNoRotate(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.log")
	if err := os.WriteFile(p, []byte(strings.Repeat("c", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	lf, err := os.OpenFile(p+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lf.Close() }()
	if ok, err := filelock.TryLock(lf); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := AppendWith(Options{MaxBytes: 100, Files: 2}, p, []byte("x\n")); err != nil {
		t.Fatal(err)
	}
	if exists(p+".1") || size(t, p) != 102 {
		t.Fatal("rotated or lost the line while the lock was held")
	}
}

// A writer that lost the race re-checks the size under the lock and does not
// rotate a file another process just rotated.
func TestNoSecondRotationWhenAlreadyRotated(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.log")
	o := Options{MaxBytes: 100, Files: 3}
	if err := os.WriteFile(p, []byte("small\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rotate(o, p) // the file is under the cap now
	if exists(p + ".1") {
		t.Fatal("rotated a file under the cap")
	}
}

const helperEnv = "LOGFILE_TEST_HELPER"

// TestHelperProcess is the child of TestConcurrentProcessesAndGoroutines.
func TestHelperProcess(t *testing.T) {
	dir := os.Getenv(helperEnv)
	if dir == "" {
		t.Skip("child only")
	}
	id := os.Getenv("LOGFILE_TEST_ID")
	runWriters(filepath.Join(dir, "x.log"), Options{MaxBytes: 2000, Files: 2}, id, 4, 400)
}

func runWriters(p string, o Options, id string, goroutines, n int) {
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < n; i++ {
				_ = AppendWith(o, p, []byte(fmt.Sprintf("w%s-%d-%d %s\n", id, g, i, strings.Repeat("z", 40))))
			}
		}()
	}
	wg.Wait()
}

// Several processes and goroutines write through rotations: every surviving
// line is whole, and the files stay bounded.
func TestConcurrentProcessesAndGoroutines(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x.log")
	var cmds []*exec.Cmd
	for i := 0; i < 3; i++ {
		c := exec.Command(os.Args[0], "-test.run=TestHelperProcess$")
		c.Env = append(os.Environ(), helperEnv+"="+dir, fmt.Sprintf("LOGFILE_TEST_ID=p%d", i))
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, c)
	}
	o := Options{MaxBytes: 2000, Files: 2}
	runWriters(p, o, "main", 4, 400)
	for _, c := range cmds {
		if err := c.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		name := e.Name()
		if name == "x.log.lock" {
			continue
		}
		if name != "x.log" && name != "x.log.1" && !(runtime.GOOS == "windows" && name == "x.log.rotating") {
			t.Fatalf("unexpected file %s", name)
		}
		// 16 writers; a lost lock race can overshoot by at most one line each.
		// On Windows a rename of a file the other writers hold open fails and
		// rotation is skipped (documented), so the size is not bounded there:
		// only the whole-line check below applies.
		limit := o.MaxBytes + 16*60 + 60
		if s := size(t, filepath.Join(dir, name)); runtime.GOOS != "windows" && s > limit {
			t.Fatalf("%s is %d bytes, limit %d", name, s, limit)
		}
		f, _ := os.Open(filepath.Join(dir, name))
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			l := sc.Text()
			if !strings.HasPrefix(l, "w") || !strings.HasSuffix(l, strings.Repeat("z", 40)) {
				t.Fatalf("torn line in %s: %q", name, l)
			}
		}
		_ = f.Close()
	}
}

func TestFilesAreCapped(t *testing.T) {
	t.Setenv(EnvFiles, "500")
	if o := FromEnv(); o.Files != MaxFiles {
		t.Fatalf("Files = %d, want %d", o.Files, MaxFiles)
	}
	p := filepath.Join(t.TempDir(), "x.log")
	o := Options{MaxBytes: 10, Files: 1000}
	for i := 0; i < 100; i++ {
		if err := AppendWith(o, p, []byte("0123456789\n")); err != nil {
			t.Fatal(err)
		}
	}
	if !exists(p+".9") || exists(p+".10") {
		t.Fatalf("want rotated files .1 to .%d only", MaxFiles-1)
	}
}

func fakeRename(t *testing.T, fail func(n int) error) (calls *int, slept *time.Duration) {
	t.Helper()
	oldR, oldS, oldT := rename, sleep, retryable
	t.Cleanup(func() { rename, sleep, retryable = oldR, oldS, oldT })
	calls, slept = new(int), new(time.Duration)
	rename = func(string, string) error { *calls++; return fail(*calls) }
	sleep = func(d time.Duration) { *slept += d }
	retryable = func(err error) bool { return err == errBusy }
	return calls, slept
}

var errBusy = errors.New("sharing violation")

// A rename refused twice because another process holds the file succeeds on
// the third try.
func TestRenameRetriesAHeldFile(t *testing.T) {
	calls, slept := fakeRename(t, func(n int) error {
		if n < 3 {
			return errBusy
		}
		return nil
	})
	b := &budget{left: renameBudget}
	if err := b.rename("a", "b"); err != nil || *calls != 3 || *slept != 30*time.Millisecond {
		t.Fatalf("err %v, calls %d, slept %v", err, *calls, *slept)
	}
}

// A file that stays held gives up inside the budget, shared by all renames of
// one rotation, and a non-retryable error is not retried.
func TestRenameBudgetIsBounded(t *testing.T) {
	calls, slept := fakeRename(t, func(int) error { return errBusy })
	b := &budget{left: renameBudget}
	for i := 0; i < 5; i++ {
		if err := b.rename("a", "b"); err != errBusy {
			t.Fatalf("err %v", err)
		}
	}
	if *slept != renameBudget || renameBudget >= 300*time.Millisecond {
		t.Fatalf("slept %v, budget %v", *slept, renameBudget)
	}
	if *calls > 10 {
		t.Fatalf("%d rename calls", *calls)
	}
	other := errors.New("no such file")
	c2, _ := fakeRename(t, func(int) error { return other })
	if err := (&budget{left: renameBudget}).rename("a", "b"); err != other || *c2 != 1 {
		t.Fatalf("err %v, calls %d", err, *c2)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

// failingRename makes the renames for which fail returns true answer a
// non-retryable error, and restores os.Rename when the test ends.
func failingRename(t *testing.T, fail func(oldpath, newpath string) bool) {
	t.Helper()
	old := rename
	t.Cleanup(func() { rename = old })
	rename = func(o, n string) error {
		if fail(o, n) {
			return errors.New("denied")
		}
		return os.Rename(o, n)
	}
}

// A rotation whose first rename (the active file) fails changes nothing, and
// one whose shift fails loses no history and finishes on the next rotation
// (review finding 8: the old order deleted the oldest file first).
func TestFailedRotationLosesNothing(t *testing.T) {
	o := Options{MaxBytes: 10, Files: 3}
	setup := func(t *testing.T) string {
		p := filepath.Join(t.TempDir(), "x.log")
		write(t, p, "active-active\n")
		write(t, p+".1", "one\n")
		write(t, p+".2", "two\n")
		return p
	}
	t.Run("active rename refused", func(t *testing.T) {
		p := setup(t)
		failingRename(t, func(o, n string) bool { return o == p })
		rotate(o, p)
		if read(t, p) != "active-active\n" || read(t, p+".1") != "one\n" || read(t, p+".2") != "two\n" || exists(p+".rotating") {
			t.Fatalf("history changed: %q %q %q", read(t, p), read(t, p+".1"), read(t, p+".2"))
		}
	})
	t.Run("shift refused then finished", func(t *testing.T) {
		p := setup(t)
		failingRename(t, func(o, n string) bool { return o == p+".1" })
		rotate(o, p)
		if read(t, p+".1") != "one\n" || read(t, p+".2") != "two\n" || read(t, p+".rotating") != "active-active\n" {
			t.Fatalf("history lost: %q %q %q", read(t, p+".1"), read(t, p+".2"), read(t, p+".rotating"))
		}
		rename = os.Rename
		write(t, p, "newer-newer-newer\n") // a writer recreated the active file
		rotate(o, p)
		if read(t, p+".1") != "active-active\n" || read(t, p+".2") != "one\n" || exists(p+".rotating") {
			t.Fatalf("not finished: %q %q rotating=%v", read(t, p+".1"), read(t, p+".2"), exists(p+".rotating"))
		}
		if read(t, p) != "newer-newer-newer\n" {
			t.Fatalf("active file touched: %q", read(t, p))
		}
	})
	t.Run("last rename refused", func(t *testing.T) {
		p := setup(t)
		failingRename(t, func(o, n string) bool { return n == p+".1" })
		rotate(o, p)
		// The shift already replaced .2 (.1 moved there), which is the rotation's
		// ordinary loss of the oldest file; the active file is kept as .rotating.
		if exists(p + ".1") {
			t.Fatalf(".1 should have moved to .2: %q", read(t, p+".1"))
		}
		if read(t, p+".rotating") != "active-active\n" || read(t, p+".2") != "one\n" {
			t.Fatalf("rotating %q, .2 %q", read(t, p+".rotating"), read(t, p+".2"))
		}
	})
}

// With Files=1 the removal of the active file is retried like the renames.
func TestSingleFileRemoveIsRetried(t *testing.T) {
	_, slept := fakeRename(t, func(int) error { return nil })
	oldRemove := remove
	t.Cleanup(func() { remove = oldRemove })
	calls := 0
	remove = func(string) error {
		calls++
		if calls < 3 {
			return errBusy
		}
		return nil
	}
	p := filepath.Join(t.TempDir(), "x.log")
	write(t, p, "0123456789\n")
	rotate(Options{MaxBytes: 5, Files: 1}, p)
	if calls != 3 || *slept != 30*time.Millisecond {
		t.Fatalf("remove calls %d, slept %v", calls, *slept)
	}
}
