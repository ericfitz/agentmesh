package middleware_test

import (
	"os/exec"
	"strings"
	"testing"
)

// TestMiddleware_NoStoreImport (regression for #26): the request layer links
// neither the token store nor a database driver.
func TestMiddleware_NoStoreImport(t *testing.T) {
	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", "github.com/ericfitz/agentmesh/internal/middleware").Output() //nolint:gosec // fixed arguments
	if err != nil {
		t.Fatal(err)
	}
	for dep := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		for _, bad := range []string{"internal/store/tokens", "jackc/pgx", "sijms/go-ora", "lib/pq"} {
			if strings.Contains(dep, bad) {
				t.Errorf("internal/middleware depends on %s", dep)
			}
		}
	}
}
