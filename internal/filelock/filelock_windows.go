//go:build windows

package filelock

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// Lock takes an exclusive LockFileEx lock on the first byte of f (a byte
// range may extend past EOF, so an empty lock file works), blocking until
// it is free. Closing f releases it.
func Lock(f *os.File) error {
	h := windows.Handle(f.Fd())
	if h == windows.InvalidHandle {
		return os.ErrClosed
	}
	return windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, new(windows.Overlapped))
}

// TryLock takes the same lock as Lock without blocking and reports whether it
// got it; false with a nil error means another handle holds it.
func TryLock(f *os.File) (bool, error) {
	h := windows.Handle(f.Fd())
	if h == windows.InvalidHandle {
		return false, os.ErrClosed
	}
	err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return false, err
}
