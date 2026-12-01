// Package logfile appends lines to a log file that stays bounded across
// processes (issue #71). When the active file has reached its cap, the writer
// takes a short non-blocking lock, renames x.log to x.log.1 (older files shift
// up; the oldest is replaced) and appends to a fresh x.log, the rename rotation
// a log collector expects. A writer that cannot get the lock just appends, so a
// hook never waits; the size is then briefly over the cap, never unbounded.
//
// Configuration lives here and nowhere else: Options, whose defaults are 1 MiB
// and 2 files in all (the active file and one rotated); the environment
// variables AGENTMESH_LOG_MAX_BYTES and AGENTMESH_LOG_FILES override them for
// every writer (an unset, malformed or non-positive value is ignored; a file
// count above MaxFiles is lowered to it, so a rotation stays inside a hook's
// 500 ms budget).
//
// On Windows a rename of a file another process has open fails; rotate retries
// it for at most renameBudget in all, then gives up and the writer appends to
// the active file, so rotation is skipped (never blocked) while the file is held.
// The active file is moved aside first (as x.log.rotating) so a failed rotation
// loses no history; a rotation that cannot finish leaves x.log.rotating, which
// the next one completes.
//
// The package imports the standard library and internal/filelock only.
package logfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/filelock"
)

const (
	// DefaultMaxBytes is the size at which the active file rotates.
	DefaultMaxBytes int64 = 1 << 20
	// DefaultFiles is the number of files kept: the active one plus one rotated.
	DefaultFiles = 2

	// MaxFiles is the most files kept in all; a larger setting is lowered to it.
	MaxFiles = 10

	// renameBudget is the total sleep a rotation spends retrying renames that
	// Windows refuses because another process holds the file.
	renameBudget = 100 * time.Millisecond

	// pendingSuffix names the active file while a rotation moves it aside.
	pendingSuffix = ".rotating"

	// EnvMaxBytes and EnvFiles override the defaults.
	EnvMaxBytes = "AGENTMESH_LOG_MAX_BYTES"
	EnvFiles    = "AGENTMESH_LOG_FILES"
)

// Options bound a log. The zero value of a field means its default.
type Options struct {
	// MaxBytes is the size at which the active file rotates before the next line.
	MaxBytes int64
	// Files is the number of files kept in all, the active one included (1: the
	// active file is discarded at the cap).
	Files int
}

// FromEnv returns the defaults with the environment's overrides applied.
func FromEnv() Options {
	o := Options{MaxBytes: DefaultMaxBytes, Files: DefaultFiles}
	if n, err := strconv.ParseInt(strings.TrimSpace(os.Getenv(EnvMaxBytes)), 10, 64); err == nil && n > 0 {
		o.MaxBytes = n
	}
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(EnvFiles))); err == nil && n > 0 {
		o.Files = n
	}
	return o.normalized()
}

func (o Options) normalized() Options {
	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultMaxBytes
	}
	if o.Files <= 0 {
		o.Files = DefaultFiles
	}
	if o.Files > MaxFiles {
		o.Files = MaxFiles
	}
	return o
}

// Append adds data to the file at path (created 0600) with the environment's
// options. Callers pass whole lines, each under PIPE_BUF so appends do not
// interleave.
func Append(path string, data []byte) error { return AppendWith(FromEnv(), path, data) }

// AppendWith is Append with explicit options.
func AppendWith(o Options, path string, data []byte) error {
	o = o.normalized()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if st, serr := f.Stat(); serr == nil && st.Size() >= o.MaxBytes {
		_ = f.Close()
		rotate(o, path)
		if f, err = os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err != nil {
			return err
		}
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// rotate shifts the files when path is still over the cap once the lock is
// held. Every failure is ignored: the caller appends to whatever path is.
func rotate(o Options, path string) {
	lf, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return
	}
	defer func() { _ = lf.Close() }() // closing releases the lock
	if ok, err := filelock.TryLock(lf); err != nil || !ok {
		return // another process is rotating, or cannot be told: just append
	}
	// Re-check under the lock: the process that held it may have rotated already.
	if st, err := os.Stat(path); err != nil || st.Size() < o.MaxBytes {
		return
	}
	b := &budget{left: renameBudget}
	last := o.Files - 1 // number of the oldest rotated file kept
	if last == 0 {
		_ = b.do(func() error { return remove(path) })
		return
	}
	// The active file moves aside first, so a refusal (Windows: another process
	// holds it) changes nothing, and the rotated files shift only once it is
	// safe. A shift or the last rename that fails leaves the moved file as
	// path+".rotating", which the next rotation finishes before anything else.
	pending := path + pendingSuffix
	if _, err := os.Stat(pending); err != nil {
		if err := b.rename(path, pending); err != nil {
			return
		}
	}
	for n := last - 1; n >= 1; n-- { // each rename replaces the older file
		if err := b.rename(numbered(path, n), numbered(path, n+1)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return
		}
	}
	_ = b.rename(pending, numbered(path, 1))
}

// Seams for tests.
var (
	rename    = os.Rename
	remove    = os.Remove
	sleep     = time.Sleep
	retryable = isRetryable
)

// budget bounds the time one rotation spends retrying renames.
type budget struct{ left time.Duration }

// rename is os.Rename that, while it fails with a retryable error (Windows:
// another process has the file open), sleeps 10 ms, 20 ms, ... and tries
// again until the budget is spent. It returns the last error.
func (b *budget) rename(oldpath, newpath string) error {
	return b.do(func() error { return rename(oldpath, newpath) })
}

// do runs op, retrying it as rename describes.
func (b *budget) do(op func() error) error {
	err := op()
	for i := 1; err != nil && retryable(err) && b.left > 0; i++ {
		d := time.Duration(i) * 10 * time.Millisecond
		if d > b.left {
			d = b.left
		}
		sleep(d)
		b.left -= d
		err = op()
	}
	return err
}

func numbered(path string, n int) string { return fmt.Sprintf("%s.%d", path, n) }
