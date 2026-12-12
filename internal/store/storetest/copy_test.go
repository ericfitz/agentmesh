package storetest

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestWithCopyLock_MissingDir: a lock that cannot be created for any reason
// but contention fails at once, naming it.
func TestWithCopyLock_MissingDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "no-such-local")
	start := time.Now()
	err := WithCopyLock(dir, func() error { t.Error("ran without the lock"); return nil })
	if err == nil || !strings.Contains(err.Error(), "test-db.json.lock") || time.Since(start) > 2*time.Second {
		t.Errorf("err %v after %v", err, time.Since(start))
	}
}
