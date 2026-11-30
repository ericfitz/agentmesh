package fileacl

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
)

// ReadOwnerOnly reads a regular file that only its owner can read or write:
// Unix mode 0600 or narrower, CheckOwnerOnly on Windows (where a mode means
// nothing). On Unix the check runs on the open file descriptor, so the bytes
// read are those of the file that was checked (no gap between a stat by path
// and the read); on Windows CheckOwnerOnly checks by path. A symlink is followed and the target is checked. what names the
// content in the refusal ("a private key"); the error names the path and the
// fix.
func ReadOwnerOnly(path, what string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err // the *PathError already names the path
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if runtime.GOOS == "windows" {
		if err := CheckOwnerOnly(path); err != nil {
			if errors.Is(err, ErrExposed) {
				return nil, fmt.Errorf("%s: %w; restrict it with: %s", path, err, WindowsFix(path))
			}
			return nil, fmt.Errorf("check %s: %w", path, err)
		}
	} else if perm := fi.Mode().Perm(); perm&^0o600 != 0 {
		return nil, fmt.Errorf("%s has mode %#o, which other accounts can read or write, and holds %s; chmod 600 %s", path, perm, what, path)
	}
	return io.ReadAll(f)
}
