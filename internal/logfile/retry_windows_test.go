package logfile

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// openNoShare opens path with CreateFile and a share mode that excludes
// FILE_SHARE_DELETE, which is what makes a rename of the file fail while the
// handle is open (os.Open shares delete, so it cannot provoke the error).
func openNoShare(t *testing.T, path string) syscall.Handle {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// A real rename of a file held open without FILE_SHARE_DELETE fails with an
// error isRetryable recognizes, and a rotation with the file held skips
// without losing history (runs only in the Windows test VM).
func TestIsRetryableOnARealHeldFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x.log")
	if err := os.WriteFile(p, []byte("0123456789\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := openNoShare(t, p)
	err := os.Rename(p, p+".moved")
	if err == nil {
		_ = syscall.CloseHandle(h)
		t.Fatal("rename of a held file succeeded")
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) || (errno != syscall.ERROR_ACCESS_DENIED && errno != errorSharingViolation) {
		_ = syscall.CloseHandle(h)
		t.Fatalf("error %v (%T), want ERROR_ACCESS_DENIED or ERROR_SHARING_VIOLATION", err, err)
	}
	if !isRetryable(err) {
		_ = syscall.CloseHandle(h)
		t.Fatalf("isRetryable(%v) = false", err)
	}
	if isRetryable(os.ErrNotExist) {
		t.Fatal("isRetryable accepted a missing file")
	}
	// Rotation with the file held skips, nothing is lost.
	rotate(Options{MaxBytes: 5, Files: 2}, p)
	if exists(p+".1") || exists(p+".rotating") || !exists(p) {
		t.Fatalf("held file was moved: .1=%v rotating=%v active=%v", exists(p+".1"), exists(p+".rotating"), exists(p))
	}
	if err := syscall.CloseHandle(h); err != nil {
		t.Fatal(err)
	}
	rotate(Options{MaxBytes: 5, Files: 2}, p)
	if !exists(p+".1") || exists(p) {
		t.Fatal("rotation did not run once the file was released")
	}
}
