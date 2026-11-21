package atomicfile

import (
	"errors"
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
