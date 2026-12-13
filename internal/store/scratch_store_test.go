//go:build store

package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// scratch creates a table of the test's own as the owner, grants the runtime
// role the four DML rights and drops it at cleanup. pg and ora are the
// definitions' text after the table name, in parentheses.
func scratch(t *testing.T, env *storetest.Env, name, pg, ora string) {
	t.Helper()
	ctx := t.Context()
	create, grant := "CREATE TABLE "+name+" "+pg, `GRANT SELECT, INSERT, UPDATE, DELETE ON `+name+` TO "`+env.RuntimeRole+`"`
	if env.Engine == dialect.Oracle {
		create, grant = "CREATE TABLE "+name+" "+ora, `GRANT SELECT, INSERT, UPDATE, DELETE ON `+name+` TO "`+strings.ToUpper(env.RuntimeRole)+`"`
	}
	for _, st := range []string{create, grant} {
		if _, err := env.Owner.ExecContext(ctx, st); err != nil {
			t.Fatalf("scratch table %s: %s", name, safe(env.DB, err))
		}
	}
	t.Cleanup(func() {
		drop := "DROP TABLE " + name //nolint:gosec // a test-chosen table name
		if env.Engine == dialect.Oracle {
			drop += " PURGE"
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
		defer cancel()
		if _, err := env.Owner.ExecContext(ctx, drop); err != nil {
			t.Errorf("drop scratch table %s: %s", name, safe(env.DB, err))
		}
	})
}
