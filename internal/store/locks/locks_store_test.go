//go:build store

package locks_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

func safe(s *store.DB, err error) string {
	if err == nil {
		return "<nil>"
	}
	return s.Describe("error", err).Error()
}

// begin starts a transaction that the test's cleanup rolls back. Not
// t.Context(): it ends before the cleanup's rollback (see the store tests).
func begin(t *testing.T, s *store.DB) *sql.Tx {
	t.Helper()
	tx, err := s.SQL().BeginTx(context.WithoutCancel(t.Context()), nil)
	if err != nil {
		t.Fatal(safe(s, err))
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

// lockRow inserts a lock row of a unique name and returns the name.
func lockRow(t *testing.T, env *storetest.Env) string {
	t.Helper()
	name := env.Unique("lk")
	err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT INTO lock_rows (name) VALUES ("+env.DB.Dialect().Placeholder(1)+")", name) //nolint:gosec // a dialect placeholder only; the name is bound
		return err
	})
	if err != nil {
		t.Fatal(safe(env.DB, err))
	}
	return name
}

func TestLocks_Serialize(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d, name := env.DB.Dialect(), lockRow(t, env)
		a := begin(t, env.DB)
		if err := locks.Acquire(t.Context(), a, d, name, time.Second); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		b := begin(t, env.DB)
		done := make(chan error, 1)
		go func() { done <- locks.Acquire(t.Context(), b, d, name, 30*time.Second) }()
		select {
		case err := <-done:
			t.Fatalf("B acquired while A held the lock: %s", safe(env.DB, err))
		case <-time.After(1500 * time.Millisecond):
		}
		if err := a.Commit(); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("B failed after A committed: %s", safe(env.DB, err))
			}
		case <-time.After(10 * time.Second):
			t.Fatal("B did not acquire after A committed")
		}
	})
}

func TestLocks_Timeout(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d, name := env.DB.Dialect(), lockRow(t, env)
		a := begin(t, env.DB)
		if err := locks.Acquire(t.Context(), a, d, name, time.Second); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		b := begin(t, env.DB)
		start := time.Now()
		err := locks.Acquire(t.Context(), b, d, name, time.Second)
		el := time.Since(start)
		t.Logf("the contended Acquire answered in %v", el)
		if el >= 4*time.Second {
			t.Errorf("the lock wait took %v, want under 4s", el)
		}
		if got := env.DB.Class(err); got != dialect.LockTimeout {
			t.Fatalf("class %v, want LockTimeout (%s)", got, safe(env.DB, err))
		}
	})
}

func TestLocks_NoRow(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		tx := begin(t, env.DB)
		err := locks.Acquire(t.Context(), tx, env.DB.Dialect(), env.Unique("nolk"), time.Second)
		if !errors.Is(err, locks.ErrNoLockRow) {
			t.Fatalf("Acquire of an unknown name = %s, want ErrNoLockRow", safe(env.DB, err))
		}
	})
}

func TestLocks_BadWait(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d, name := env.DB.Dialect(), lockRow(t, env)
		a := begin(t, env.DB)
		for _, w := range []time.Duration{0, -time.Second} {
			if err := locks.Acquire(t.Context(), a, d, name, w); !errors.Is(err, dialect.ErrBadWait) {
				t.Fatalf("Acquire(wait %v) = %s, want ErrBadWait", w, safe(env.DB, err))
			}
		}
		// a locked nothing: b locks the row at once.
		b := begin(t, env.DB)
		start := time.Now()
		if err := locks.Acquire(t.Context(), b, d, name, time.Second); err != nil {
			t.Fatalf("the row was locked: %s", safe(env.DB, err))
		}
		if el := time.Since(start); el >= 500*time.Millisecond {
			t.Errorf("the second Acquire took %v; the row looks locked", el)
		}
		// a is still usable: no statement of the refused calls ran.
		var one int
		q := "SELECT 1"
		if d.Engine() == dialect.Oracle {
			q += " FROM dual"
		}
		if err := a.QueryRowContext(t.Context(), q).Scan(&one); err != nil {
			t.Fatalf("a is unusable after the refusals: %s", safe(env.DB, err))
		}
	})
}
