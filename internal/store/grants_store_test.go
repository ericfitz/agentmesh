//go:build store

package store_test

import (
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// runtimeStmt runs st as the runtime user in a transaction of its own that
// is always rolled back, so that no test sees its rows.
func runtimeStmt(t *testing.T, env *storetest.Env, st string, args ...any) error {
	t.Helper()
	ctx := t.Context()
	tx, err := env.DB.SQL().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(safe(env.DB, err))
	}
	defer func() { _ = tx.Rollback() }()
	if strings.HasPrefix(st, "SELECT") {
		var n int
		return tx.QueryRowContext(ctx, st, args...).Scan(&n)
	}
	_, err = tx.ExecContext(ctx, st, args...)
	return err
}

// TestRuntimeGrants: on the schema the harness applied, the runtime user
// reads and writes the product tables, reads schema_version, and nothing
// else of the applier's tables.
func TestRuntimeGrants(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		p := d.Placeholder
		// An identity the server_tokens statements reference, in the same
		// transaction as each of them.
		ident := "INSERT INTO identities (name, kind, admin, created_at) VALUES ('grants', 'agent', " + p(1) + ", " + d.Now() + ")"
		allowed := []struct {
			st   string
			args []any
		}{
			{"SELECT count(*) FROM lock_rows", nil},
			{"INSERT INTO lock_rows (name) VALUES ('grants')", nil},
			{"UPDATE lock_rows SET name = 'x' WHERE name = 'grants'", nil},
			{"DELETE FROM lock_rows WHERE name = 'grants'", nil},
			{"SELECT count(*) FROM counters", nil},
			{"INSERT INTO counters (name, value, last_created_at) VALUES ('grants', 0, " + d.Now() + ")", nil},
			{"UPDATE counters SET value = value + 1 WHERE name = 'watch'", nil},
			{"DELETE FROM counters WHERE name = 'watch'", nil},
			{"SELECT count(*) FROM identities", nil},
			{ident, []any{d.Bool(false)}},
			{"UPDATE identities SET retired_at = " + d.Now() + " WHERE name = 'grants'", nil},
			{"DELETE FROM identities WHERE name = 'grants'", nil},
			{"SELECT count(*) FROM server_tokens", nil},
			{"UPDATE server_tokens SET token_hash = 'x' WHERE id = 0", nil},
			{"DELETE FROM server_tokens WHERE id = 0", nil},
			{"SELECT count(*) FROM schema_version", nil},
		}
		for _, a := range allowed {
			if err := runtimeStmt(t, env, a.st, a.args...); err != nil {
				t.Errorf("runtime %q = %s, want it to work", a.st, safe(env.DB, err))
			}
		}
		// INSERT into server_tokens needs its identity in the same transaction.
		func() {
			ctx := t.Context()
			tx, err := env.DB.SQL().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(safe(env.DB, err))
			}
			defer func() { _ = tx.Rollback() }()
			id, err := d.InsertReturningID(ctx, tx, ident, d.Bool(false))
			if err != nil {
				t.Fatalf("insert the identity: %s", safe(env.DB, err))
			}
			ins := "INSERT INTO server_tokens (token_hash, identity_id, expires_at, created_at) VALUES ('grants', " + //nolint:gosec // dialect placeholders and expressions only; values are bound
				p(1) + ", " + d.Now() + ", " + d.Now() + ")"
			if _, err := tx.ExecContext(ctx, ins, id); err != nil {
				t.Errorf("runtime INSERT INTO server_tokens = %s, want it to work", safe(env.DB, err))
			}
		}()

		denied := []string{
			"INSERT INTO schema_version (id, version) VALUES (2, 0)",
			"UPDATE schema_version SET version = 7",
			"DELETE FROM schema_version",
		}
		for tb, col := range map[string]string{"schema_lease": "holder", "schema_progress": "checksum"} {
			denied = append(denied, "SELECT count(*) FROM "+tb, "UPDATE "+tb+" SET "+col+" = 'x'", "DELETE FROM "+tb)
		}
		denied = append(denied,
			"INSERT INTO schema_lease (id, holder, expires_at) VALUES (2, NULL, "+d.Now()+")",
			"INSERT INTO schema_progress (file_version, checksum, statements_done, completed) VALUES (99, 'x', 0, "+p(1)+")",
			"CREATE TABLE grants_denied (c int)")
		if d.Engine() == dialect.Postgres {
			denied = append(denied, "TRUNCATE lock_rows", "TRUNCATE counters")
		} else {
			denied = append(denied, "TRUNCATE TABLE lock_rows", "TRUNCATE TABLE counters")
		}
		// The owner sees both applier tables, so a denial below is a missing
		// grant, not a missing table (ORA-00942 is class Privilege too).
		for _, tb := range []string{"schema_lease", "schema_progress"} {
			var n int
			if err := env.Owner.QueryRowContext(t.Context(), "SELECT count(*) FROM "+tb).Scan(&n); err != nil { //nolint:gosec // a table name from a fixed list
				t.Fatalf("the owner cannot read %s: %s", tb, safe(env.DB, err))
			}
		}
		for _, st := range denied {
			var args []any
			if strings.Contains(st, p(1)) {
				args = []any{d.Bool(false)}
			}
			err := runtimeStmt(t, env, st, args...)
			if c := env.DB.Class(err); c != dialect.Privilege {
				t.Errorf("runtime %q = %s (class %s), want Privilege", st, safe(env.DB, err), c)
			}
		}
		var v int
		if err := env.Owner.QueryRowContext(t.Context(), "SELECT version FROM schema_version WHERE id = 1").Scan(&v); err != nil || v < 1 {
			t.Errorf("schema_version = %d, %s; want the applied version", v, safe(env.DB, err))
		}
	})
}
