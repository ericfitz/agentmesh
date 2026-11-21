package atomicfile

import (
	"errors"
	"syscall"
)

// errorSharingViolation is ERROR_SHARING_VIOLATION; package syscall exports no
// name for it.
const errorSharingViolation syscall.Errno = 32

// isRetryable reports whether a rename or an open failed because another
// process has the file open: ERROR_ACCESS_DENIED or ERROR_SHARING_VIOLATION.
func isRetryable(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return errno == syscall.ERROR_ACCESS_DENIED || errno == errorSharingViolation
}
