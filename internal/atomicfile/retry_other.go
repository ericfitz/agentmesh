//go:build !windows

package atomicfile

// isRetryable is always false off Windows: only Windows refuses to replace an
// open file.
func isRetryable(error) bool { return false }
