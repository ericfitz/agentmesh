package atomicfile

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func written(t *testing.T) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "f")
	if err := Write(f, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestReadReturnsContent(t *testing.T) {
	b, err := Read(written(t))
	if err != nil || string(b) != "content" {
		t.Fatalf("Read = %q, %v", b, err)
	}
}

func TestOpenReturnsReadableFile(t *testing.T) {
	f, err := Open(written(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != 7 {
		t.Fatalf("Stat = %v, %v", st, err)
	}
	b, err := io.ReadAll(f)
	if err != nil || string(b) != "content" {
		t.Fatalf("ReadAll = %q, %v", b, err)
	}
}

func TestReadMissingFile(t *testing.T) {
	sleeps := 0
	swap(t, &sleep, func(time.Duration) { sleeps++ })
	p := filepath.Join(t.TempDir(), "missing")
	_, err := Read(p)
	var pe *fs.PathError
	if !errors.Is(err, fs.ErrNotExist) || !errors.As(err, &pe) || pe.Op != "open" || pe.Path != p {
		t.Fatalf("Read err = %#v", err)
	}
	if _, err := Open(p); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Open err = %v", err)
	}
	if sleeps != 0 {
		t.Fatalf("%d sleeps", sleeps)
	}
}

func TestReadRetriesOpenThenSucceeds(t *testing.T) {
	p := written(t)
	var slept []time.Duration
	swap(t, &sleep, func(d time.Duration) { slept = append(slept, d) })
	swap(t, &retryable, func(error) bool { return true })
	calls := 0
	swap(t, &open, func(name string) (*os.File, error) {
		calls++
		if calls <= 3 {
			return nil, errSentinel
		}
		return os.Open(name)
	})
	b, err := Read(p)
	if err != nil || string(b) != "content" {
		t.Fatalf("Read = %q, %v", b, err)
	}
	want := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 30 * time.Millisecond}
	if calls != 4 || len(slept) != 3 || slept[0] != want[0] || slept[1] != want[1] || slept[2] != want[2] {
		t.Fatalf("calls %d sleeps %v", calls, slept)
	}
}

func TestReadGivesUpAfterFiveRetries(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	denied := &fs.PathError{Op: "open", Path: p, Err: fs.ErrPermission}
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"Read", func() error { _, err := Read(p); return err }},
		{"Open", func() error { _, err := Open(p); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var slept []time.Duration
			swap(t, &sleep, func(d time.Duration) { slept = append(slept, d) })
			swap(t, &retryable, func(error) bool { return true })
			calls := 0
			swap(t, &open, func(string) (*os.File, error) { calls++; return nil, denied })
			err := tc.call()
			if err != error(denied) || !errors.Is(err, fs.ErrPermission) {
				t.Fatalf("err = %#v", err)
			}
			if calls != 6 || len(slept) != 5 {
				t.Fatalf("calls %d sleeps %v", calls, slept)
			}
			for i, d := range slept {
				if d != time.Duration(i+1)*10*time.Millisecond {
					t.Fatalf("sleeps %v", slept)
				}
			}
		})
	}
}

func TestReadDoesNotRetryOtherErrors(t *testing.T) {
	sleeps := 0
	swap(t, &sleep, func(time.Duration) { sleeps++ })
	swap(t, &retryable, func(error) bool { return false })
	calls := 0
	swap(t, &open, func(string) (*os.File, error) { calls++; return nil, errSentinel })
	_, err := Read("x")
	if !errors.Is(err, errSentinel) || calls != 1 || sleeps != 0 {
		t.Fatalf("err %v calls %d sleeps %d", err, calls, sleeps)
	}
}
