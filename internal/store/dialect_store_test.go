//go:build store

package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// fromDual is the FROM clause a SELECT without a table needs on the engine.
func fromDual(d dialect.Dialect) string {
	if d.Engine() == dialect.Oracle {
		return " FROM dual"
	}
	return ""
}

// insertProbe inserts a probe row named name with n and returns its id.
func insertProbe(t *testing.T, q dialect.Execer, d dialect.Dialect, name string, n int64) int64 {
	t.Helper()
	id, err := d.InsertReturningID(t.Context(), q, "INSERT INTO probe (name, n) VALUES ("+d.Placeholder(1)+", "+d.Placeholder(2)+")", name, n)
	if err != nil {
		t.Fatalf("insert probe %s: %s", name, err) // InsertReturningID's errors are already described
	}
	return id
}

// ownPool opens a runtime store of its own capped at maxOpen connections.
func ownPool(t *testing.T, env *storetest.Env, maxOpen int) *store.DB {
	t.Helper()
	cfg := env.Config
	cfg.MaxOpenConns = maxOpen
	cfg.MaxIdleConns = maxOpen
	db, err := store.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(safe(env.DB, err))
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// killRuntime kills every session of the run's runtime user and drops the
// shared store's idle connections at once and again at the end of the test,
// so neither the test nor a later one gets a killed session: pgx's
// ResetSession pings an idle connection only after it has been idle for a
// second, so a killed one handed out sooner fails with SQLSTATE 57P01.
func killRuntime(t *testing.T, env *storetest.Env) {
	t.Helper()
	if err := env.Admin().KillSessions(t.Context(), env.RuntimeUser); err != nil {
		t.Fatalf("kill sessions: %s", safe(env.DB, err))
	}
	drain := func() {
		env.DB.SQL().SetMaxIdleConns(0)
		env.DB.SQL().SetMaxIdleConns(min(env.Config.MaxIdleConns, env.Config.MaxOpenConns))
	}
	drain()
	t.Cleanup(drain)
}

func wantClass(t *testing.T, env *storetest.Env, err error, want dialect.Class) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want class %v", want)
	}
	if got := env.DB.Class(err); got != want {
		t.Fatalf("class %v, want %v (error %T: %s)", got, want, err, safe(env.DB, err))
	}
}

func TestClassify_Unique(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d, db := env.DB.Dialect(), env.DB.SQL()
		name := env.Unique("uq")
		insertProbe(t, db, d, name, 1)
		ins := "INSERT INTO probe (name) VALUES (" + d.Placeholder(1) + ")" //nolint:gosec // fixed text and a dialect placeholder; values are bound
		_, err := db.ExecContext(t.Context(), ins, name)
		wantClass(t, env, err, dialect.UniqueViolation)
	})
}

func TestClassify_NotNull(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		_, err := env.DB.SQL().ExecContext(t.Context(), "INSERT INTO probe (name, n) VALUES (NULL, "+d.Placeholder(1)+")", 1)
		wantClass(t, env, err, dialect.Constraint)
	})
}

func TestClassify_ForeignKeyParent(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		_, err := env.DB.SQL().ExecContext(t.Context(), "INSERT INTO probe (name, parent_id) VALUES ("+d.Placeholder(1)+", "+d.Placeholder(2)+")",
			env.Unique("fkp"), -1)
		wantClass(t, env, err, dialect.Constraint)
	})
}

func TestClassify_ForeignKeyChild(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d, db := env.DB.Dialect(), env.DB.SQL()
		pid, err := d.InsertReturningID(t.Context(), db, "INSERT INTO probe_parent (name) VALUES ("+d.Placeholder(1)+")", env.Unique("par"))
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		ins := "INSERT INTO probe (name, parent_id) VALUES (" + d.Placeholder(1) + ", " + d.Placeholder(2) + ")" //nolint:gosec // fixed text and dialect placeholders; values are bound
		if _, err := db.ExecContext(t.Context(), ins, env.Unique("fkc"), pid); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		del := "DELETE FROM probe_parent WHERE id = " + d.Placeholder(1) //nolint:gosec // fixed text and a dialect placeholder; values are bound
		_, err = db.ExecContext(t.Context(), del, pid)
		wantClass(t, env, err, dialect.Constraint)
	})
}

func TestClassify_TooLong(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		// probe.name holds 100 bytes on both engines; 101 is the first too long.
		_, err := env.DB.SQL().ExecContext(t.Context(), "INSERT INTO probe (name) VALUES ("+d.Placeholder(1)+")", strings.Repeat("x", 101))
		t.Logf("101 bytes gave %s", safe(env.DB, err))
		wantClass(t, env, err, dialect.Constraint)
	})
}

func TestClassify_Privilege(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		_, err := env.DB.SQL().ExecContext(t.Context(), "CREATE TABLE classify_priv (c int)")
		wantClass(t, env, err, dialect.Privilege)
	})
}

// lockRow locks row id in tx with ForUpdate(wait): the setup, the SELECT and
// the reset, which always runs after the SELECT. It returns the first error.
func lockRow(ctx context.Context, tx *sql.Tx, d dialect.Dialect, id int64, wait time.Duration) error {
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
	serr := tx.QueryRowContext(ctx, "SELECT id FROM probe WHERE id = "+d.Placeholder(1)+suffix, id).Scan(&got)
	if reset != "" {
		if _, err := tx.ExecContext(ctx, reset); err != nil && serr == nil {
			return err
		}
	}
	return serr
}

func begin(t *testing.T, s *store.DB) *sql.Tx {
	t.Helper()
	// Not t.Context(): it ends before the cleanup's rollback, and go-ora runs
	// a rollback under the transaction's ended ctx with a break that the
	// server answers on the pooled session's next call (ORA-01013).
	tx, err := s.SQL().BeginTx(context.WithoutCancel(t.Context()), nil)
	if err != nil {
		t.Fatal(safe(s, err))
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func TestClassify_LockTimeout(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d, db := env.DB.Dialect(), env.DB.SQL()
		id := insertProbe(t, db, d, env.Unique("lt"), 1)
		a := begin(t, env.DB)
		if err := lockRow(t.Context(), a, d, id, time.Second); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		b := begin(t, env.DB)
		start := time.Now()
		err := lockRow(t.Context(), b, d, id, time.Second)
		if el := time.Since(start); el >= 4*time.Second {
			t.Errorf("the lock wait took %v", el)
		}
		wantClass(t, env, err, dialect.LockTimeout)
		if d.Engine() == dialect.Postgres {
			_, err := b.ExecContext(t.Context(), "SELECT 1")
			wantClass(t, env, err, dialect.TxAborted)
		}
	})
}

// deadlockPair runs two transactions that update rows r1 and r2 in opposite
// order with plain UPDATEs; each rolls back on error so the other can go on,
// and commits otherwise. It returns both errors.
func deadlockPair(t *testing.T, env *storetest.Env) (error, error) {
	d, db := env.DB.Dialect(), env.DB.SQL()
	r1 := insertProbe(t, db, d, env.Unique("dl"), 1)
	r2 := insertProbe(t, db, d, env.Unique("dl"), 1)
	upd := "UPDATE probe SET n = n + 1 WHERE id = " + d.Placeholder(1) //nolint:gosec // dialect text only; values are bound
	tx1, tx2 := begin(t, env.DB), begin(t, env.DB)
	if _, err := tx1.ExecContext(t.Context(), upd, r1); err != nil {
		t.Fatal(safe(env.DB, err))
	}
	if _, err := tx2.ExecContext(t.Context(), upd, r2); err != nil {
		t.Fatal(safe(env.DB, err))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, c := range []struct {
		tx  *sql.Tx
		row int64
	}{{tx1, r2}, {tx2, r1}} {
		wg.Go(func() {
			_, err := c.tx.ExecContext(ctx, upd, c.row)
			if err != nil {
				_ = c.tx.Rollback()
			} else {
				err = c.tx.Commit()
			}
			errs[i] = err
		})
	}
	wg.Wait()
	return errs[0], errs[1]
}

func TestClassify_Deadlock(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		e1, e2 := deadlockPair(t, env)
		c1, c2 := env.DB.Class(e1), env.DB.Class(e2)
		switch {
		case e1 == nil && c2 == dialect.Deadlock, e2 == nil && c1 == dialect.Deadlock:
		default:
			t.Fatalf("want exactly one Deadlock and one success: %v (%s), %v (%s)", c1, safe(env.DB, e1), c2, safe(env.DB, e2))
		}
	})
}

func TestClassify_Serialization(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d, db := env.DB.Dialect(), env.DB.SQL()
		id := insertProbe(t, db, d, env.Unique("ser"), 1)
		sel := "SELECT n FROM probe WHERE id = " + d.Placeholder(1)
		upd := "UPDATE probe SET n = n + 1 WHERE id = " + d.Placeholder(1) //nolint:gosec // dialect text only; values are bound
		read := func(tx *sql.Tx) error {
			var n int64
			return tx.QueryRowContext(t.Context(), sel, id).Scan(&n)
		}
		// Both transactions read (taking their snapshots) before the first
		// writer commits; the second writer's UPDATE then fails.
		// secondRead is closed exactly once on every path, and the helper
		// also stops when the test's context ends, so it never hangs or
		// leaves a session in an open transaction.
		secondRead := make(chan struct{})
		var once sync.Once
		releaseFirst := func() { once.Do(func() { close(secondRead) }) }
		defer releaseFirst()
		firstDone := make(chan error, 1)
		go func() {
			firstDone <- env.DB.InSerializableTx(t.Context(), func(tx *sql.Tx) error {
				if err := read(tx); err != nil {
					return err
				}
				select {
				case <-secondRead:
				case <-t.Context().Done():
					return t.Context().Err()
				}
				_, err := tx.ExecContext(t.Context(), upd, id)
				return err
			})
		}()
		var firstAttempt error
		calls := 0
		err := env.DB.InSerializableTx(t.Context(), func(tx *sql.Tx) error {
			calls++
			if err := read(tx); err != nil {
				releaseFirst()
				return err
			}
			if calls == 1 {
				releaseFirst()
				if ferr := <-firstDone; ferr != nil {
					return fmt.Errorf("the first writer failed: %s", safe(env.DB, ferr))
				}
			}
			_, err := tx.ExecContext(t.Context(), upd, id)
			if calls == 1 {
				firstAttempt = err // recorded before InSerializableTx retries it
			}
			return err
		})
		wantClass(t, env, firstAttempt, dialect.Serialization)
		if err != nil || calls != 2 {
			t.Fatalf("the retry: %s, fn ran %d times; want success on the second attempt", safe(env.DB, err), calls)
		}
	})
}

func TestClassify_LostConnection(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		own := ownPool(t, env, 1)
		tx := begin(t, own)
		if _, err := tx.ExecContext(t.Context(), "SELECT 1"+fromDual(own.Dialect())); err != nil { //nolint:gosec // dialect text only; values are bound
			t.Fatal(safe(env.DB, err))
		}
		killRuntime(t, env)
		_, err := tx.ExecContext(t.Context(), "SELECT 1"+fromDual(own.Dialect())) //nolint:gosec // dialect text only; values are bound
		t.Logf("the kill returned %T: %s", err, safe(env.DB, err))
		wantClass(t, env, err, dialect.LostConnection)
	})
}

func TestUpsert(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d, db := env.DB.Dialect(), env.DB.SQL()
		stmt := d.Upsert("probe", []string{"name"}, []string{"n"})
		count := func(name string) (rows, n int64) {
			t.Helper()
			if err := db.QueryRowContext(t.Context(), "SELECT count(*), max(n) FROM probe WHERE name = "+d.Placeholder(1), name).Scan(&rows, &n); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			return rows, n
		}
		name := env.Unique("up")
		for _, n := range []int64{1, 2} {
			if _, err := store.ExecUpsert(t.Context(), db, d, stmt, name, n); err != nil {
				t.Fatal(safe(env.DB, err))
			}
		}
		if rows, n := count(name); rows != 1 || n != 2 {
			t.Fatalf("after two upserts: %d rows, n = %d; want 1 row, n = 2", rows, n)
		}

		second := env.SecondPool(t)
		for i := range 20 {
			name := env.Unique("upc")
			start := make(chan struct{})
			errs := make([]error, 2)
			var wg sync.WaitGroup
			for j, p := range []*sql.DB{db, second.SQL()} {
				wg.Go(func() {
					<-start
					_, errs[j] = store.ExecUpsert(t.Context(), p, d, stmt, name, int64(j))
				})
			}
			close(start)
			wg.Wait()
			if err := errors.Join(errs...); err != nil {
				t.Fatalf("round %d: %s", i+1, safe(env.DB, err))
			}
			if rows, _ := count(name); rows != 1 {
				t.Fatalf("round %d: %d rows, want 1", i+1, rows)
			}
		}
	})
}

func TestNowPlus(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		var a, b time.Time
		q := "SELECT " + d.Now() + ", " + d.NowPlusMillis(d.Placeholder(1)) + fromDual(d)
		if err := env.DB.SQL().QueryRowContext(t.Context(), q, 1500).Scan(&a, &b); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if diff := b.Sub(a); diff < 1500*time.Millisecond || diff > 1510*time.Millisecond {
			t.Errorf("NowPlusMillis(1500) - Now = %v, want 1500 to 1510 ms", diff)
		}
	})
}

func TestForUpdate_TimeoutEndsWithTheLock(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d, db := env.DB.Dialect(), env.DB.SQL()
		r1 := insertProbe(t, db, d, env.Unique("fu"), 1)
		r2 := insertProbe(t, db, d, env.Unique("fu"), 1)
		upd := "UPDATE probe SET n = n + 1 WHERE id = " + d.Placeholder(1) //nolint:gosec // dialect text only; values are bound
		other := begin(t, env.DB)
		if _, err := other.ExecContext(t.Context(), upd, r2); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		tx := begin(t, env.DB)
		if err := lockRow(t.Context(), tx, d, r1, time.Second); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		done := make(chan error, 1)
		go func() {
			_, err := tx.ExecContext(t.Context(), upd, r2)
			done <- err
		}()
		select {
		case err := <-done:
			t.Fatalf("the UPDATE did not wait for the other session's lock: %s", safe(env.DB, err))
		case <-time.After(2500 * time.Millisecond):
		}
		if err := other.Commit(); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("the UPDATE failed once the lock was free: %s", safe(env.DB, err))
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the UPDATE did not complete after the other session committed")
		}
	})
}

func sessionID(ctx context.Context, db *store.DB) (string, error) {
	q := "SELECT pg_backend_pid()::text"
	if db.Dialect().Engine() == dialect.Oracle {
		// SESSIONID, not SID: Oracle reuses a SID for a new session.
		q = "SELECT SYS_CONTEXT('USERENV','SESSIONID') FROM dual"
	}
	var id string
	err := db.SQL().QueryRowContext(ctx, q).Scan(&id)
	return id, err
}

func TestPool_DiscardsDeadConnection(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		own := ownPool(t, env, 1)
		before, err := sessionID(t.Context(), own)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		killRuntime(t, env)
		failures := 0
		var after string
		for range 2 {
			after, err = sessionID(t.Context(), own)
			if err == nil {
				break
			}
			failures++
			wantClass(t, env, err, dialect.LostConnection)
		}
		if err != nil {
			t.Fatalf("%d statements failed after the kill; the pool kept the dead connection: %s", failures, safe(env.DB, err))
		}
		if after == before {
			t.Errorf("the statement after the kill ran on the killed session %s", before)
		}
		t.Logf("%d statement(s) failed after the kill", failures)
	})
}

func TestKeysetPaging(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d, db := env.DB.Dialect(), env.DB.SQL()
		prefix := env.Unique("ks")
		type key struct{ n, id int64 }
		var want []key
		for i := range 25 {
			n := int64(100 + i)
			if i < 10 {
				n = 50
			}
			id := insertProbe(t, db, d, prefix+"_"+string(rune('a'+i)), n)
			want = append(want, key{n, id})
		}
		slices.SortFunc(want, func(a, b key) int {
			if a.n != b.n {
				return int(a.n - b.n)
			}
			return int(a.id - b.id)
		})
		like := prefix + "%"
		first := "SELECT n, id FROM probe WHERE name LIKE " + d.Placeholder(1) + " ORDER BY n, id" + d.Limit(d.Placeholder(2)) //nolint:gosec // dialect text only; values are bound
		next := "SELECT n, id FROM probe WHERE name LIKE " + d.Placeholder(1) + " AND " +                                      //nolint:gosec // dialect text only; values are bound
			d.KeysetAfter("n", "id", d.Placeholder(2), d.Placeholder(3), d.Placeholder(4)) + " ORDER BY n, id" + d.Limit(d.Placeholder(5))
		var got []key
		for page := 0; ; page++ {
			if page > 10 {
				t.Fatal("paging did not end")
			}
			var rows *sql.Rows
			var err error
			if len(got) == 0 {
				rows, err = db.QueryContext(t.Context(), first, like, 7)
			} else {
				last := got[len(got)-1]
				rows, err = db.QueryContext(t.Context(), next, like, last.n, last.n, last.id, 7)
			}
			if err != nil {
				t.Fatal(safe(env.DB, err))
			}
			count := 0
			for rows.Next() {
				var k key
				if err := rows.Scan(&k.n, &k.id); err != nil {
					t.Fatal(safe(env.DB, err))
				}
				got = append(got, k)
				count++
			}
			if err := rows.Err(); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			_ = rows.Close()
			if count > 7 {
				t.Fatalf("page %d has %d rows, limit 7", page+1, count)
			}
			if count < 7 {
				break
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("paged rows\n got %v\nwant %v", got, want)
		}
	})
}

func TestInsertReturningID(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d, db := env.DB.Dialect(), env.DB.SQL()
		names := []string{env.Unique("ir"), env.Unique("ir")}
		ids := []int64{insertProbe(t, db, d, names[0], 1), insertProbe(t, db, d, names[1], 1)}
		if ids[0] == ids[1] {
			t.Fatalf("both inserts returned id %d", ids[0])
		}
		for i, name := range names {
			var stored int64
			if err := db.QueryRowContext(t.Context(), "SELECT id FROM probe WHERE name = "+d.Placeholder(1), name).Scan(&stored); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			if stored != ids[i] {
				t.Errorf("insert %d returned id %d, stored %d", i+1, ids[i], stored)
			}
		}
	})
}

func TestBool(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d, db := env.DB.Dialect(), env.DB.SQL()
		for _, b := range []bool{true, false} {
			name := env.Unique("bool")
			if _, err := db.ExecContext(t.Context(), "INSERT INTO probe (name, flag) VALUES ("+d.Placeholder(1)+", "+d.Placeholder(2)+")", name, d.Bool(b)); err != nil { //nolint:gosec // dialect text only; values are bound
				t.Fatal(safe(env.DB, err))
			}
			var got bool
			if err := db.QueryRowContext(t.Context(), "SELECT flag FROM probe WHERE name = "+d.Placeholder(1), name).Scan(&got); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			if got != b {
				t.Errorf("flag %v read back as %v", b, got)
			}
		}
	})
}

func TestInTx_RetriesDeadlock(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d, db := env.DB.Dialect(), env.DB.SQL()
		r1 := insertProbe(t, db, d, env.Unique("itd"), 1)
		r2 := insertProbe(t, db, d, env.Unique("itd"), 1)
		upd := "UPDATE probe SET n = n + 1 WHERE id = " + d.Placeholder(1) //nolint:gosec // dialect text only; values are bound
		other := begin(t, env.DB)
		if _, err := other.ExecContext(t.Context(), upd, r2); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		waiting := make(chan struct{})
		otherDone := make(chan error, 1)
		go func() {
			<-waiting
			// fn's UPDATE of r2 starts waiting first, so it is the first to
			// look for the deadlock and the one the engine picks to fail.
			time.Sleep(300 * time.Millisecond)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			if _, err := other.ExecContext(ctx, upd, r1); err != nil {
				_ = other.Rollback()
				otherDone <- err
				return
			}
			otherDone <- other.Commit()
		}()
		var calls atomic.Int32
		var otherAt time.Duration
		start := time.Now()
		err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			if calls.Add(1) == 1 {
				if _, err := tx.ExecContext(t.Context(), upd, r1); err != nil {
					return err
				}
				close(waiting)
				_, err := tx.ExecContext(t.Context(), upd, r2)
				return err
			}
			// The retry waits for the other session to commit.
			select {
			case oerr := <-otherDone:
				otherAt = time.Since(start)
				otherDone <- oerr
			case <-time.After(5 * time.Second):
				return errors.New("the other session did not commit within 5 s of the deadlock")
			}
			for _, r := range []int64{r1, r2} {
				if _, err := tx.ExecContext(t.Context(), upd, r); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("InTx: %s", safe(env.DB, err))
		}
		if n := calls.Load(); n != 2 {
			t.Fatalf("fn ran %d times, want 2", n)
		}
		if oerr := <-otherDone; oerr != nil {
			t.Fatalf("the other session failed: %s", safe(env.DB, oerr))
		}
		t.Logf("the other session committed %v after the start", otherAt)
	})
}

func TestInTx_LockTimeoutNotRetried(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d, db := env.DB.Dialect(), env.DB.SQL()
		id := insertProbe(t, db, d, env.Unique("itl"), 1)
		holder := begin(t, env.DB)
		if err := lockRow(t.Context(), holder, d, id, time.Second); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		calls := 0
		err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			calls++
			return lockRow(t.Context(), tx, d, id, time.Second)
		})
		wantClass(t, env, err, dialect.LockTimeout)
		if calls != 1 {
			t.Fatalf("fn ran %d times, want 1", calls)
		}
	})
}

func TestInTx_CommitUnknown(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		own := ownPool(t, env, 1)
		d := own.Dialect()
		id := insertProbe(t, env.DB.SQL(), d, env.Unique("itc"), 1)
		calls := 0
		err := own.InTx(t.Context(), func(tx *sql.Tx) error {
			calls++
			if _, err := tx.ExecContext(t.Context(), "UPDATE probe SET n = n + 1 WHERE id = "+d.Placeholder(1), id); err != nil { //nolint:gosec // dialect text only; values are bound
				return err
			}
			killRuntime(t, env)
			return nil
		})
		if !errors.Is(err, store.ErrCommitUnknown) {
			t.Fatalf("InTx = %s, want ErrCommitUnknown", safe(env.DB, err))
		}
		if c := own.Class(err); c != dialect.LostConnection {
			t.Errorf("the commit's class is %v, want LostConnection", c)
		}
		// The text carries a code or redacted Go text, never a server message.
		if strings.Contains(err.Error(), "terminating connection") || strings.Contains(err.Error(), "ORA-00028:") {
			t.Error("the error carries the server message")
		}
		if calls != 1 {
			t.Fatalf("fn ran %d times, want 1", calls)
		}
		t.Logf("the commit failed: %s", safe(env.DB, err))
	})
}

// fatalRecorder records what a test helper would print.
type fatalRecorder struct{ out string }

func (r *fatalRecorder) Fatal(args ...any) { r.out += fmt.Sprint(args...) }

func TestSafe_HidesScannedValues(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		const secret = "SECRET-col-5d" //nolint:gosec // a synthetic marker, not a credential
		var n int64
		err := env.DB.SQL().QueryRowContext(t.Context(), "SELECT '"+secret+"'"+fromDual(env.DB.Dialect())).Scan(&n)
		if err == nil || !strings.Contains(err.Error(), secret) {
			t.Fatal("the scan error does not hold the column value: the test proves nothing")
		}
		rec := &fatalRecorder{}
		rec.Fatal(safe(env.DB, err)) // as the tests above call t.Fatal(safe(env.DB, err))
		if rec.out == "" || strings.Contains(rec.out, secret) {
			t.Fatalf("the helper printed %q", strings.ReplaceAll(rec.out, secret, "<secret>"))
		}
	})
}

// TestForUpdate_ResetRestoresLockTimeout: on Postgres, ForUpdate's reset puts
// back the lock_timeout in effect before its setup, whether the session or
// the transaction set it, not the server default (issue #14).
func TestForUpdate_ResetRestoresLockTimeout(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d, db := env.DB.Dialect(), env.DB.SQL()
		if d.Engine() != dialect.Postgres {
			t.Skip("Oracle's WAIT covers one statement: there is no reset")
		}
		id := insertProbe(t, db, d, env.Unique("rt"), 1)
		for _, c := range []struct{ name, set, want string }{
			{"transaction", "SET LOCAL lock_timeout = '7s'", "7s"},
			{"session", "SET lock_timeout = '9s'", "9s"},
		} {
			t.Run(c.name, func(t *testing.T) {
				// begin's cleanup rolls back, which undoes a session SET too.
				tx := begin(t, env.DB)
				if _, err := tx.ExecContext(t.Context(), c.set); err != nil {
					t.Fatal(safe(env.DB, err))
				}
				for range 2 {
					if err := lockRow(t.Context(), tx, d, id, time.Second); err != nil {
						t.Fatal(safe(env.DB, err))
					}
					var got string
					if err := tx.QueryRowContext(t.Context(), "SELECT current_setting('lock_timeout')").Scan(&got); err != nil {
						t.Fatal(safe(env.DB, err))
					}
					if got != c.want {
						t.Errorf("lock_timeout after the reset = %q, want %q", got, c.want)
					}
				}
			})
		}
	})
}
