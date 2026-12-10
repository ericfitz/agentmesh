//go:build store

package counters_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// The counters are server-wide state: no test here runs in parallel.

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

func read(t *testing.T, env *storetest.Env) (commitOrder, watch int64) {
	t.Helper()
	c, w, err := counters.Read(t.Context(), env.DB.SQL(), env.DB.Dialect())
	if err != nil {
		t.Fatal(safe(env.DB, err))
	}
	return c, w
}

// bump bumps name in a transaction of its own and returns the new value.
func bump(t *testing.T, db *store.DB, name string) int64 {
	t.Helper()
	v, err := bumpIn(t.Context(), db, name)
	if err != nil {
		t.Fatal(safe(db, err))
	}
	return v
}

func bumpIn(ctx context.Context, db *store.DB, name string) (int64, error) {
	var v int64
	err := db.InTx(ctx, func(tx *sql.Tx) error {
		var err error
		v, err = counters.Bump(ctx, tx, db.Dialect(), name, 30*time.Second)
		return err
	})
	return v, err
}

func pool(t *testing.T, env *storetest.Env) *store.DB {
	t.Helper()
	cfg := env.Config
	cfg.MaxOpenConns, cfg.MaxIdleConns = 4, 4
	db, err := store.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(safe(env.DB, err))
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestCounters_BumpGapless(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		pools := []*store.DB{pool(t, env), pool(t, env)}
		var mu sync.Mutex
		var got []int64
		var wg sync.WaitGroup
		errs := make(chan error, 100)
		for _, p := range pools {
			for range 50 {
				wg.Go(func() {
					v, err := bumpIn(t.Context(), p, counters.Watch)
					if err != nil {
						errs <- err
						return
					}
					mu.Lock()
					got = append(got, v)
					mu.Unlock()
				})
			}
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(safe(env.DB, err))
		}
		if len(got) != 100 {
			t.Fatalf("%d bumps succeeded, want 100", len(got))
		}
		slices.Sort(got)
		for i := 1; i < len(got); i++ {
			if got[i] != got[i-1]+1 {
				t.Fatalf("values %d and %d are not consecutive", got[i-1], got[i])
			}
		}
		if _, w := read(t, env); w != got[99] {
			t.Errorf("Read gives watch %d, want the last bump %d", w, got[99])
		}
	})
}

func TestCounters_HeldRowTimesOut(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		a := begin(t, env.DB)
		if _, err := counters.Bump(t.Context(), a, d, counters.CommitOrder, time.Second); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		b := begin(t, env.DB)
		start := time.Now()
		_, err := counters.Bump(t.Context(), b, d, counters.CommitOrder, time.Second)
		el := time.Since(start)
		t.Logf("the contended Bump answered in %v", el)
		if el >= 4*time.Second {
			t.Errorf("the lock wait took %v, want under 4s", el)
		}
		if got := env.DB.Class(err); got != dialect.LockTimeout {
			t.Fatalf("class %v, want LockTimeout (%s)", got, safe(env.DB, err))
		}
	})
}

func TestCounters_Unknown(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		c0, w0 := read(t, env)
		for _, name := range []string{"other", "", "WATCH", "watch "} {
			tx := begin(t, env.DB)
			if _, err := counters.Bump(t.Context(), tx, env.DB.Dialect(), name, time.Second); !errors.Is(err, counters.ErrUnknownCounter) {
				t.Errorf("Bump(%q) = %s, want ErrUnknownCounter", name, safe(env.DB, err))
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(safe(env.DB, err))
			}
		}
		if c, w := read(t, env); c != c0 || w != w0 {
			t.Errorf("counters moved from %d, %d to %d, %d", c0, w0, c, w)
		}
	})
}

func TestCounters_BadWait(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		c0, w0 := read(t, env)
		a := begin(t, env.DB)
		for _, w := range []time.Duration{0, -time.Second} {
			if _, err := counters.Bump(t.Context(), a, d, counters.CommitOrder, w); !errors.Is(err, dialect.ErrBadWait) {
				t.Fatalf("Bump(wait %v) = %s, want ErrBadWait", w, safe(env.DB, err))
			}
		}
		// a locked nothing: b locks the row at once.
		b := begin(t, env.DB)
		start := time.Now()
		if _, err := counters.Bump(t.Context(), b, d, counters.CommitOrder, time.Second); err != nil {
			t.Fatalf("the row was locked: %s", safe(env.DB, err))
		}
		if el := time.Since(start); el >= 500*time.Millisecond {
			t.Errorf("the second Bump took %v; the row looks locked", el)
		}
		if err := a.Commit(); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if err := b.Rollback(); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if c, w := read(t, env); c != c0 || w != w0 {
			t.Errorf("counters moved from %d, %d to %d, %d", c0, w0, c, w)
		}
	})
}

func TestCounters_Read(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		c0, w0 := read(t, env)
		bump(t, env.DB, counters.CommitOrder)
		last := bump(t, env.DB, counters.CommitOrder)
		lastW := bump(t, env.DB, counters.Watch)
		c, w := read(t, env)
		if c != c0+2 || w != w0+1 || c != last || w != lastW {
			t.Errorf("Read = %d, %d after two commit_order bumps and one watch bump from %d, %d (Bump gave %d, %d)",
				c, w, c0, w0, last, lastW)
		}
	})
}

// TestCounters_MissingRowResets: a Bump whose row is missing still runs
// ForUpdate's reset, so the transaction keeps the lock_timeout it had
// (Postgres; Oracle's WAIT has no reset).
func TestCounters_MissingRowResets(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		if d.Engine() != dialect.Postgres {
			t.Skip("Oracle's WAIT covers one statement: there is no reset")
		}
		tx := begin(t, env.DB) // rolled back by the cleanup, restoring the row
		for _, st := range []string{"SET LOCAL lock_timeout = '7s'", "DELETE FROM counters WHERE name = 'watch'"} {
			if _, err := tx.ExecContext(t.Context(), st); err != nil {
				t.Fatal(safe(env.DB, err))
			}
		}
		if _, err := counters.Bump(t.Context(), tx, d, counters.Watch, time.Second); err == nil {
			t.Fatal("Bump of a missing row succeeded")
		}
		var got string
		if err := tx.QueryRowContext(t.Context(), "SELECT current_setting('lock_timeout')").Scan(&got); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if got != "7s" {
			t.Errorf("lock_timeout after the failed Bump = %q, want %q", got, "7s")
		}
	})
}
