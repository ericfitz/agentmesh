// Package atomicfile replaces a file through a temporary file in the same
// directory and reads a file that is replaced that way. It imports the
// standard library only (ADR 0021).
package atomicfile

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Seams for the tests of this package.
var (
	rename    = os.Rename
	open      = os.Open
	sleep     = time.Sleep
	retryable = isRetryable
)

// maxRetries is the number of renames or opens tried again; retry n waits n*10 ms, 150
// ms in all (internal/sessionstate chose the bound to fit the hooks' 500 ms
// budget).
const maxRetries = 5

// Write replaces path with data: it creates "<path>.tmp-<16 lowercase hex>"
// (O_CREATE|O_EXCL|O_WRONLY, 0600), sets perm with Chmod (errors.ErrUnsupported
// is ignored), writes, syncs, closes and renames over path. On Windows a rename
// refused with ERROR_ACCESS_DENIED (5) or ERROR_SHARING_VIOLATION (32) is tried
// again up to 5 times, after 10, 20, 30, 40 and 50 ms (150 ms in all). The
// temporary file is removed on every error. The error is the failing call's
// own (*fs.PathError or *os.LinkError), unwrapped: callers add their prefix.
// The directory must exist.
func Write(path string, data []byte, perm fs.FileMode) error {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := filepath.Clean(path) + ".tmp-" + hex.EncodeToString(rnd[:])
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	fail := func(err error) error {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Chmod(perm); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return fail(err)
	}
	if _, err := f.Write(data); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := retry(func() error { return rename(tmp, path) }); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// retry runs op and, while it fails with a retryable error, runs it again up
// to maxRetries more times, sleeping n*10 ms before retry n. It returns the
// last attempt's own error.
func retry(op func() error) error {
	err := op()
	for i := 1; err != nil && i <= maxRetries && retryable(err); i++ {
		sleep(time.Duration(i) * 10 * time.Millisecond)
		err = op()
	}
	return err
}

// Open is os.Open with the retry of Write: on Windows an open refused with
// ERROR_ACCESS_DENIED (5) or ERROR_SHARING_VIOLATION (32) is tried again up to
// 5 times, after 10, 20, 30, 40 and 50 ms. The error is the failing call's own
// (*fs.PathError), unwrapped. Use it for a reader that must check the file it
// opened (type, mode, size) before reading.
func Open(path string) (*os.File, error) {
	var f *os.File
	err := retry(func() error {
		var err error
		f, err = open(path)
		return err
	})
	if err != nil {
		return nil, err
	}
	return f, nil
}

// Read is os.ReadFile through Open. A failure of the read itself is not
// retried: errors 5 and 32 come from the open.
func Read(path string) ([]byte, error) {
	f, err := Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}
