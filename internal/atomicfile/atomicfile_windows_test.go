package atomicfile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestRetryableErrnos(t *testing.T) {
	if !isRetryable(&os.LinkError{Err: syscall.ERROR_ACCESS_DENIED}) {
		t.Error("access denied must retry")
	}
	if !isRetryable(&os.LinkError{Err: syscall.Errno(32)}) {
		t.Error("sharing violation must retry")
	}
	if isRetryable(&os.LinkError{Err: syscall.ERROR_FILE_NOT_FOUND}) || isRetryable(errors.New("x")) {
		t.Error("other errors must not retry")
	}
	if !isRetryable(&fs.PathError{Op: "open", Err: syscall.ERROR_ACCESS_DENIED}) || !isRetryable(&fs.PathError{Op: "open", Err: syscall.Errno(32)}) {
		t.Error("a refused open must retry")
	}
	if isRetryable(&fs.PathError{Op: "open", Err: syscall.ERROR_FILE_NOT_FOUND}) {
		t.Error("a missing file must not retry")
	}
}

func TestWriteWhileReaderHoldsFileBriefly(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	if err := Write(f, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := os.Open(f)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(40 * time.Millisecond)
		_ = r.Close()
	}()
	if err := Write(f, []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}
	if readFile(t, f) != "two" || len(temps(t, dir)) != 0 {
		t.Fatal("content or temp wrong")
	}
}

func TestWriteFailsWhileReaderHoldsFile(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	if err := Write(f, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := os.Open(f)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	start := time.Now()
	err = Write(f, []byte("two"), 0o600)
	took := time.Since(start)
	if err == nil || !isRetryable(err) {
		t.Fatalf("err %v", err)
	}
	if took < 140*time.Millisecond || took >= 2*time.Second {
		t.Fatalf("took %v", took)
	}
	if readFile(t, f) != "one" || len(temps(t, dir)) != 0 {
		t.Fatal("content or temp wrong")
	}
}

// holdExclusive opens path with no sharing, so every other open fails with
// ERROR_SHARING_VIOLATION until the handle is closed.
func holdExclusive(t *testing.T, path string) syscall.Handle {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestReadWhileFileHeldBriefly(t *testing.T) {
	f := filepath.Join(t.TempDir(), "f")
	if err := Write(f, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := holdExclusive(t, f)
	go func() {
		time.Sleep(40 * time.Millisecond)
		_ = syscall.CloseHandle(h)
	}()
	b, err := Read(f)
	if err != nil || string(b) != "one" {
		t.Fatalf("Read = %q, %v", b, err)
	}
}

func TestReadFailsWhileFileHeldExclusively(t *testing.T) {
	f := filepath.Join(t.TempDir(), "f")
	if err := Write(f, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := holdExclusive(t, f)
	defer func() { _ = syscall.CloseHandle(h) }()
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"Read", func() error { _, err := Read(f); return err }},
		{"Open", func() error { _, err := Open(f); return err }},
	} {
		start := time.Now()
		err := tc.call()
		took := time.Since(start)
		var errno syscall.Errno
		if !errors.As(err, &errno) || errno != syscall.Errno(32) {
			t.Fatalf("%s: err %v, want ERROR_SHARING_VIOLATION", tc.name, err)
		}
		if took < 140*time.Millisecond || took >= 2*time.Second {
			t.Fatalf("%s: took %v", tc.name, took)
		}
	}
}
