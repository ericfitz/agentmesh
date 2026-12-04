//go:build !windows

package e2e_test

import (
	"strings"
	"testing"
)

// TestClientHasNoServerCommand: the client binary no longer carries `server`
// (ADR 0030 Decision 6); the server is the agentmesh-server binary.
func TestClientHasNoServerCommand(t *testing.T) {
	r := run(fx.homeA, "server", "-listen", "127.0.0.1:0")
	if r.code != 2 || !strings.Contains(r.err, `unknown command "server"`) {
		t.Fatalf("exit %d, stdout %q, stderr %q", r.code, r.stdout, r.err)
	}
}
