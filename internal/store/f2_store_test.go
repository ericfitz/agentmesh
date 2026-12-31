//go:build store

package store_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// TestDialect_ForUpdateLeavesChildInserts: a row locked through ForUpdate on
// one pool does not block an INSERT of a row that references it on another
// (Postgres's FOR UPDATE would; FOR NO KEY UPDATE does not, as on Oracle),
// and a second ForUpdate on the same row still ends in a LockTimeout.
func TestDialect_ForUpdateLeavesChildInserts(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		scratch(t, env, "fu_child",
			"(id bigint PRIMARY KEY, identity_id bigint NOT NULL REFERENCES identities (id))",
			"(id NUMBER(19) PRIMARY KEY, identity_id NUMBER(19) NOT NULL REFERENCES identities (id))")
		id := storetest.SeedIdentity(t, env, env.Unique("fu"), access.Agent, false)
		d := env.DB.Dialect()
		lock := func(ctx context.Context, tx *sql.Tx, wait time.Duration) error {
			setup, suffix, reset, err := d.ForUpdate(wait)
			if err != nil {
				return err
			}
			if setup != "" {
				if _, err := tx.ExecContext(ctx, setup); err != nil {
					return err
				}
			}
			var got int64
			serr := tx.QueryRowContext(ctx, "SELECT id FROM identities WHERE id = "+d.Placeholder(1)+suffix, id).Scan(&got)
			if reset != "" && serr == nil {
				if _, err := tx.ExecContext(ctx, reset); err != nil {
					return err
				}
			}
			return serr
		}
		holder := begin(t, env.DB)
		if err := lock(t.Context(), holder, 5*time.Second); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		other := env.SecondPool(t)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		start := time.Now()
		err := other.InTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "INSERT INTO fu_child (id, identity_id) VALUES (1, "+d.Placeholder(1)+")", id) //nolint:gosec // dialect placeholder; values are bound
			return err
		})
		if err != nil {
			t.Fatalf("child insert behind the lock: %s (after %v)", safe(other, err), time.Since(start))
		}
		wait := 200 * time.Millisecond
		if env.Engine == dialect.Oracle {
			wait = time.Second
		}
		err = other.InTx(t.Context(), func(tx *sql.Tx) error { return lock(t.Context(), tx, wait) })
		if other.Class(err) != dialect.LockTimeout {
			t.Fatalf("second ForUpdate: class %v, want LockTimeout (%s)", other.Class(err), safe(other, err))
		}
	})
}

// TestClassify_ConstraintGaps (regression for #27): a restrict violation, a
// NOT NULL violation and a numeric overflow classify as Constraint; a
// canceled context is Other.
func TestClassify_ConstraintGaps(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		scratch(t, env, "cg_parent", "(id bigint PRIMARY KEY)", "(id NUMBER(19) PRIMARY KEY)")
		scratch(t, env, "cg_child",
			"(id bigint PRIMARY KEY, pid bigint NOT NULL REFERENCES cg_parent (id) ON DELETE RESTRICT, small numeric(3) , nn bigint NOT NULL DEFAULT 1)",
			"(id NUMBER(19) PRIMARY KEY, pid NUMBER(19) NOT NULL REFERENCES cg_parent (id), small NUMBER(3), nn NUMBER(19) DEFAULT 1 NOT NULL)")
		db := env.DB.SQL()
		ctx := t.Context()
		for _, st := range []string{"INSERT INTO cg_parent (id) VALUES (1)", "INSERT INTO cg_child (id, pid) VALUES (1, 1)"} {
			if _, err := db.ExecContext(ctx, st); err != nil {
				t.Fatal(safe(env.DB, err))
			}
		}
		for name, st := range map[string]string{
			"restrict violation": "DELETE FROM cg_parent WHERE id = 1",
			"not null":           "UPDATE cg_child SET nn = NULL WHERE id = 1",
			"numeric overflow":   "UPDATE cg_child SET small = 99999 WHERE id = 1",
		} {
			_, err := db.ExecContext(ctx, st)
			if got := env.DB.Class(err); got != dialect.Constraint {
				t.Errorf("%s: class %v, want Constraint (%s)", name, got, safe(env.DB, err))
			}
		}
		if got := env.DB.Class(context.Canceled); got != dialect.Other {
			t.Errorf("canceled context: class %v, want Other", got)
		}
		if env.Engine == dialect.Postgres {
			scratch(t, env, "cg_excl", "(r int4range, EXCLUDE USING gist (r WITH &&))", "")
			for i, st := range []string{"INSERT INTO cg_excl VALUES ('[1,5)')", "INSERT INTO cg_excl VALUES ('[3,8)')"} {
				_, err := db.ExecContext(ctx, st)
				if i == 1 && env.DB.Class(err) != dialect.Constraint {
					t.Errorf("exclusion violation: class %v, want Constraint (%s)", env.DB.Class(err), safe(env.DB, err))
				}
			}
		}
	})
}

// TestStore_SerializationAtCommit (regression for #27): two serializable
// transactions that conflict at COMMIT report a retryable Serialization
// class, not ErrCommitUnknown. On Oracle the same conflict arrives at the
// statement (ORA-08177) and is covered by part 1's TestClassify_Serialization.
func TestStore_SerializationAtCommit(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Postgres {
			t.Skip("Oracle reports the conflict at the statement; part 1 covers it")
		}
		scratch(t, env, "ser_probe", "(grp int NOT NULL, n int NOT NULL)", "")
		other := env.SecondPool(t)
		attempts := 0
		err := env.DB.InSerializableTx(t.Context(), func(tx *sql.Tx) error {
			attempts++
			ctx := t.Context()
			var n int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM ser_probe WHERE grp = 1").Scan(&n); err != nil {
				return err
			}
			// The winner reads what this attempt will write, writes what this
			// attempt read, and commits before this attempt does.
			w, err := other.SQL().BeginTx(context.WithoutCancel(ctx), nil)
			if err != nil {
				return err
			}
			defer func() { _ = w.Rollback() }()
			for _, st := range []string{
				"SET TRANSACTION ISOLATION LEVEL SERIALIZABLE",
				"SELECT count(*) FROM ser_probe WHERE grp = 2",
				"INSERT INTO ser_probe VALUES (1, 1)",
			} {
				if _, err := w.ExecContext(ctx, st); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO ser_probe VALUES (2, 1)"); err != nil {
				return err
			}
			return w.Commit()
		})
		if errors.Is(err, store.ErrCommitUnknown) {
			t.Fatalf("a serialization failure at COMMIT is reported as unknown (%d attempts): %s", attempts, safe(env.DB, err))
		}
		if env.DB.Class(err) != dialect.Serialization {
			t.Fatalf("class %v after %d attempts, want Serialization (%s)", env.DB.Class(err), attempts, safe(env.DB, err))
		}
	})
}
