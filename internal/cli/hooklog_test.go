package cli

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// hook.log is bounded (issue #71).
func TestHookLogIsBounded(t *testing.T) {
	t.Setenv("AGENTMESH_LOG_MAX_BYTES", "2000")
	t.Setenv("AGENTMESH_LOG_FILES", "2")
	dir := t.TempDir()
	for i := 0; i < 500; i++ {
		hookLog(dir, "resolve", errors.New("no identity resolves for this directory"))
	}
	p := filepath.Join(dir, "logs", "hook.log")
	if _, err := os.Stat(p + ".1"); err != nil {
		t.Fatalf("hook.log did not rotate: %v", err)
	}
	if _, err := os.Stat(p + ".2"); err == nil {
		t.Fatal("hook.log kept more than 2 files")
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() > 2300 {
		t.Fatalf("hook.log is %d bytes", st.Size())
	}
}
