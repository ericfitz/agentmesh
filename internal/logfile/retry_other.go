//go:build !windows

package logfile

// isRetryable is always false off Windows: only Windows refuses to rename an
// open file.
func isRetryable(error) bool { return false }
