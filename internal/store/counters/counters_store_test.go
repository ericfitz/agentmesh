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

func TestCounters_BumpGapless(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		pools := []*store.DB{env.DB, env.SecondPool(t)}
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

// TestCounters_TaskGraph: task_graph starts at 0; Value reads it, including
// the transaction's own uncommitted bump.
func TestCounters_TaskGraph(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		value := func(q dialect.Queryer, want int64) {
			t.Helper()
			v, err := counters.Value(t.Context(), q, d, counters.TaskGraph)
			if err != nil || v != want {
				t.Errorf("Value = %d, %s, want %d", v, safe(env.DB, err), want)
			}
		}
		value(env.DB.SQL(), 0)
		tx := begin(t, env.DB) // rolled back by the cleanup
		v, err := counters.Bump(t.Context(), tx, d, counters.TaskGraph, time.Second)
		if err != nil || v != 1 {
			t.Fatalf("Bump = %d, %s, want 1", v, safe(env.DB, err))
		}
		value(tx, 1)
		if _, err := counters.Value(t.Context(), tx, d, "other"); !errors.Is(err, counters.ErrUnknownCounter) {
			t.Errorf("Value of an unknown name = %s, want ErrUnknownCounter", safe(env.DB, err))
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

type seqAt struct {
	seq int64
	at  time.Time
}

func nextSeqIn(ctx context.Context, db *store.DB) (seqAt, error) {
	var r seqAt
	err := db.InTx(ctx, func(tx *sql.Tx) error {
		var err error
		r.seq, r.at, err = counters.NextSeq(ctx, tx, db.Dialect(), 1, 30*time.Second)
		return err
	})
	return r, err
}

// TestRule_glossary_09_CreatedAtMonotonic: with last_created_at set 2 seconds
// ahead of the clock by the owner connection, 200 NextSeq calls from two pools
// give, ordered by seq, a created_at that never decreases and is never NULL
// (a zero time).
func TestRule_glossary_09_CreatedAtMonotonic(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ahead := time.Now().UTC().Add(2 * time.Second).Truncate(time.Millisecond)
		set := func(v string) {
			t.Helper()
			if _, err := env.Owner.ExecContext(context.WithoutCancel(t.Context()),
				"UPDATE counters SET last_created_at = "+v+" WHERE name = 'commit_order'"); err != nil { //nolint:gosec // test-built literal
				t.Fatal(safe(env.DB, err))
			}
		}
		set(timeLiteral(env, ahead))
		t.Cleanup(func() { set(env.DB.Dialect().Now()) })
		pools := []*store.DB{env.DB, env.SecondPool(t)}
		var mu sync.Mutex
		var got []seqAt
		var wg sync.WaitGroup
		errs := make(chan error, 200)
		for _, p := range pools {
			for range 100 {
				wg.Go(func() {
					r, err := nextSeqIn(t.Context(), p)
					if err != nil {
						errs <- err
						return
					}
					mu.Lock()
					got = append(got, r)
					mu.Unlock()
				})
			}
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(safe(env.DB, err))
		}
		if len(got) != 200 {
			t.Fatalf("%d calls succeeded, want 200", len(got))
		}
		slices.SortFunc(got, func(a, b seqAt) int { return int(a.seq - b.seq) })
		for i, r := range got {
			if r.at.IsZero() {
				t.Fatalf("seq %d has no created_at", r.seq)
			}
			if r.at.Before(ahead) {
				t.Fatalf("seq %d created_at %v is before the 2 s lead %v", r.seq, r.at, ahead)
			}
			if i > 0 && (r.at.Before(got[i-1].at) || r.seq != got[i-1].seq+1) {
				t.Fatalf("seq %d (%v) after seq %d (%v): created_at decreased or seq skipped", r.seq, r.at, got[i-1].seq, got[i-1].at)
			}
		}
	})
}

// timeLiteral is a UTC time as an SQL literal of the engine.
func timeLiteral(env *storetest.Env, t time.Time) string {
	s := t.Format("2006-01-02 15:04:05.000")
	if env.Engine == dialect.Oracle {
		return "TIMESTAMP '" + s + "'"
	}
	return "TIMESTAMPTZ '" + s + "+00'"
}

// TestCounters_NextSeqReturnsStored: the created_at NextSeq returns equals,
// to the millisecond, the last_created_at then read from the row, and has no
// finer precision.
func TestCounters_NextSeqReturnsStored(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		for range 20 {
			tx := begin(t, env.DB)
			seq, at, err := counters.NextSeq(t.Context(), tx, env.DB.Dialect(), 1, time.Second)
			if err != nil {
				t.Fatal(safe(env.DB, err))
			}
			var stored time.Time
			var value int64
			if err := tx.QueryRowContext(t.Context(), "SELECT last_created_at, value FROM counters WHERE name = 'commit_order'").Scan(&stored, &value); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			if !at.Equal(stored) || at.Nanosecond()%int(time.Millisecond) != 0 || at.Location() != time.UTC {
				t.Fatalf("returned %v, stored %v: want equal, millisecond precision, UTC", at.Format(time.RFC3339Nano), stored.Format(time.RFC3339Nano))
			}
			if seq != value {
				t.Fatalf("returned seq %d, stored %d", seq, value)
			}
			_ = tx.Rollback()
		}
	})
}

// TestCounters_NextSeqRange: NextSeq(n) takes n consecutive seqs; n below 1
// takes none.
func TestCounters_NextSeqRange(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		tx := begin(t, env.DB)
		first, _, err := counters.NextSeq(t.Context(), tx, d, 3, time.Second)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if _, _, err := counters.NextSeq(t.Context(), tx, d, 0, time.Second); err == nil {
			t.Fatal("NextSeq(0) succeeded")
		}
		next, _, err := counters.NextSeq(t.Context(), tx, d, 1, time.Second)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if next != first+3 {
			t.Fatalf("after NextSeq(3) = %d came %d, want %d", first, next, first+3)
		}
	})
}

// TestCounters_NextSeqLockTimeout: a second transaction waiting behind a held
// commit_order row gets a LockTimeout class error within wait plus 2 seconds.
func TestCounters_NextSeqLockTimeout(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		a := begin(t, env.DB)
		if _, _, err := counters.NextSeq(t.Context(), a, d, 1, time.Second); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		b := begin(t, env.DB)
		start := time.Now()
		_, _, err := counters.NextSeq(t.Context(), b, d, 1, time.Second)
		if el := time.Since(start); el > 3*time.Second {
			t.Errorf("the lock wait took %v, want within 3s", el)
		}
		if got := env.DB.Class(err); got != dialect.LockTimeout {
			t.Fatalf("class %v, want LockTimeout (%s)", got, safe(env.DB, err))
		}
	})
}
