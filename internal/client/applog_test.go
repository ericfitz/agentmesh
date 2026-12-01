package client

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// provenance.log and trust.log are bounded (issue #71): written through
// logfile, they rotate at the cap and keep the configured file count.
func TestLogsAreBounded(t *testing.T) {
	t.Setenv("AGENTMESH_LOG_MAX_BYTES", "2000")
	t.Setenv("AGENTMESH_LOG_FILES", "2")
	for _, name := range []string{"provenance.log", "trust.log"} {
		dir := t.TempDir()
		for i := 0; i < 500; i++ {
			appendLog(dir, name, "line "+strings.Repeat("y", 80))
		}
		p := filepath.Join(dir, "logs", name)
		if _, err := os.Stat(p + ".1"); err != nil {
			t.Fatalf("%s did not rotate: %v", name, err)
		}
		if _, err := os.Stat(p + ".2"); err == nil {
			t.Fatalf("%s kept more than 2 files", name)
		}
		for _, f := range []string{p, p + ".1"} {
			if st, _ := os.Stat(f); st.Size() > 2200 {
				t.Fatalf("%s is %d bytes", f, st.Size())
			}
		}
	}
}
