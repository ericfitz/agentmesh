package atomicfile

import (
	"errors"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// swap sets *seam to value and restores it when the test ends.
func swap[T any](t *testing.T, seam *T, value T) {
	t.Helper()
	old := *seam
	*seam = value
	t.Cleanup(func() { *seam = old })
}

// temps lists the entries of dir whose name contains ".tmp-".
func temps(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp-") {
			out = append(out, e.Name())
		}
	}
	return out
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var errSentinel = errors.New("sentinel")

func TestWriteCreatesAndReplaces(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	if err := Write(f, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Write(f, []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, f); got != "two" {
		t.Fatalf("content %q", got)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatalf("entries %d, want 1", len(ents))
	}
	if runtime.GOOS != "windows" {
		st, _ := os.Stat(f)
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v", st.Mode().Perm())
		}
	}
}

func TestWriteSetsMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix modes")
	}
	f := filepath.Join(t.TempDir(), "f")
	if err := Write(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(f)
	if st.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
}

func TestWriteTempName(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "f.json")
	var from string
	swap(t, &rename, func(a, b string) error {
		from = a
		return os.Rename(a, b)
	})
	if err := Write(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(from) != dir {
		t.Fatalf("temp dir %q, want %q", filepath.Dir(from), dir)
	}
	if !regexp.MustCompile(`^f\.json\.tmp-[0-9a-f]{16}$`).MatchString(filepath.Base(from)) {
		t.Fatalf("temp name %q", filepath.Base(from))
	}
}

func TestWriteRetriesRenameThenSucceeds(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	calls := 0
	var sleeps []time.Duration
	swap(t, &retryable, func(error) bool { return true })
	swap(t, &sleep, func(d time.Duration) { sleeps = append(sleeps, d) })
	swap(t, &rename, func(a, b string) error {
		calls++
		if calls <= 3 {
			return errSentinel
		}
		return os.Rename(a, b)
	})
	if err := Write(f, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if calls != 4 {
		t.Fatalf("rename calls %d", calls)
	}
	want := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 30 * time.Millisecond}
	if len(sleeps) != 3 || sleeps[0] != want[0] || sleeps[1] != want[1] || sleeps[2] != want[2] {
		t.Fatalf("sleeps %v", sleeps)
	}
	if readFile(t, f) != "data" || len(temps(t, dir)) != 0 {
		t.Fatal("content or temp wrong")
	}
}

func TestWriteGivesUpAfterFiveRetries(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	if err := os.WriteFile(f, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	var sleeps []time.Duration
	swap(t, &retryable, func(error) bool { return true })
	swap(t, &sleep, func(d time.Duration) { sleeps = append(sleeps, d) })
	swap(t, &rename, func(a, b string) error { calls++; return errSentinel })
	err := Write(f, []byte("new"), 0o600)
	if !errors.Is(err, errSentinel) {
		t.Fatalf("err %v", err)
	}
	if calls != 6 {
		t.Fatalf("rename calls %d", calls)
	}
	if len(sleeps) != 5 {
		t.Fatalf("sleeps %v", sleeps)
	}
	for i, d := range sleeps {
		if d != time.Duration(10*(i+1))*time.Millisecond {
			t.Fatalf("sleeps %v", sleeps)
		}
	}
	if readFile(t, f) != "old" || len(temps(t, dir)) != 0 {
		t.Fatal("content or temp wrong")
	}
}

func TestWriteDoesNotRetryOtherErrors(t *testing.T) {
	dir := t.TempDir()
	calls, slept := 0, 0
	swap(t, &retryable, func(error) bool { return false })
	swap(t, &sleep, func(time.Duration) { slept++ })
	swap(t, &rename, func(a, b string) error { calls++; return errSentinel })
	if err := Write(filepath.Join(dir, "f"), []byte("x"), 0o600); !errors.Is(err, errSentinel) {
		t.Fatalf("err %v", err)
	}
	if calls != 1 || slept != 0 || len(temps(t, dir)) != 0 {
		t.Fatalf("calls %d slept %d temps %v", calls, slept, temps(t, dir))
	}
}

func TestWriteMissingDirectory(t *testing.T) {
	err := Write(filepath.Join(t.TempDir(), "nope", "f"), []byte("x"), 0o600)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err %v", err)
	}
}

func TestWriteOverNonEmptyDirectory(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "d")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(target, "child")
	if err := os.WriteFile(child, []byte("c"), 0o600); err != nil {
		t.Fatal(err)
	}
	swap(t, &sleep, func(time.Duration) {})
	if err := Write(target, []byte("x"), 0o600); err == nil {
		t.Fatal("want an error")
	}
	if len(temps(t, dir)) != 0 {
		t.Fatalf("temps %v", temps(t, dir))
	}
	if _, err := os.Stat(child); err != nil {
		t.Fatal(err)
	}
}

func TestRetryableOffWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows has its own test")
	}
	if isRetryable(&os.LinkError{Err: errors.New("x")}) || isRetryable(nil) {
		t.Fatal("must be false")
	}
	if isRetryable(&os.LinkError{Err: syscall.EACCES}) {
		t.Fatal("must be false")
	}
}

func TestImportsStandardLibraryOnly(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 5 {
		t.Fatalf("parsed only %v", files)
	}
	sawWindows := false
	fset := token.NewFileSet()
	for _, name := range files {
		if name == "retry_windows.go" {
			sawWindows = true
		}
		f, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			first, _, _ := strings.Cut(p, "/")
			if strings.Contains(first, ".") {
				t.Errorf("%s imports %s", name, p)
			}
		}
	}
	if !sawWindows {
		t.Fatal("retry_windows.go not parsed")
	}
}
