//go:build store

package store_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // the store run's zone needs no host zoneinfo

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// probeExists reports whether a probe row named name exists, read through
// db (another session than the writer's).
func probeExists(t *testing.T, env *storetest.Env, name string) bool {
	t.Helper()
	d := env.DB.Dialect()
	var n int
	if err := env.DB.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM probe WHERE name = "+d.Placeholder(1), name).Scan(&n); err != nil { //nolint:gosec // dialect text only
		t.Fatal(safe(env.DB, err))
	}
	return n > 0
}

// TestTx_DiscardDoesNotCommit: a session closed with a transaction open (the
// driver's Close, a logoff without a rollback) must not commit it.
func TestTx_DiscardDoesNotCommit(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		own := ownPool(t, env, 1)
		d := own.Dialect()
		name := env.Unique("dnc")
		conn, err := own.SQL().Conn(t.Context())
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		// On the driver connection itself: begin, insert, then the driver's
		// Close with the transaction open (database/sql's own discard path).
		var werr error
		_ = conn.Raw(func(dc any) error {
			ctx := t.Context()
			if _, werr = dc.(driver.ConnBeginTx).BeginTx(ctx, driver.TxOptions{}); werr != nil {
				return driver.ErrBadConn
			}
			_, werr = dc.(driver.ExecerContext).ExecContext(ctx, "INSERT INTO probe (name) VALUES ("+d.Placeholder(1)+")",
				[]driver.NamedValue{{Ordinal: 1, Value: name}})
			if werr == nil {
				// Its error is expected once the socket is closed first.
				_ = dc.(driver.Conn).Close()
			}
			return driver.ErrBadConn
		})
		_ = conn.Close()
		if werr != nil {
			t.Fatal(safe(env.DB, werr))
		}
		if probeExists(t, env, name) {
			t.Fatal("the row of a transaction whose session was closed is visible: Close committed it")
		}
	})
}

// TestInTx_ExpiredInsideFnDoesNotCommit: ctx ends inside fn after a write and
// fn returns ctx's error; the row must not be committed and the pool stays
// usable.
func TestInTx_ExpiredInsideFnDoesNotCommit(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		own := ownPool(t, env, 1)
		d := own.Dialect()
		name := env.Unique("exp")
		wait := 200 * time.Millisecond
		if env.Engine == dialect.Oracle {
			wait = 1500 * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		defer cancel()
		inserted := false
		err := own.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, "INSERT INTO probe (name) VALUES ("+d.Placeholder(1)+")", name); err != nil { //nolint:gosec // dialect text only
				return err
			}
			inserted = true
			<-ctx.Done()
			return ctx.Err()
		})
		if !inserted {
			t.Fatalf("context expired before INSERT completed: %s", safe(env.DB, err))
		}
		if err == nil {
			t.Fatal("InTx succeeded after ctx ended")
		}
		if probeExists(t, env, name) {
			t.Fatal("the row of an expired transaction is visible")
		}
		if _, err := sessionID(t.Context(), own); err != nil {
			t.Fatalf("the pool is not usable after the expiry: %s", safe(env.DB, err))
		}
	})
}

// TestInTx_CommitAfterCtxEnded: fn writes, then ctx ends (expired, or
// canceled inside fn) and fn returns nil. The commit runs on an ended ctx:
// InTx fails, the row is not committed, the pool stays usable. Run it with
// -race too.
func TestInTx_CommitAfterCtxEnded(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		for _, mode := range []string{"expired", "canceled"} {
			t.Run(mode, func(t *testing.T) {
				own := ownPool(t, env, 1)
				d := own.Dialect()
				name := env.Unique("cae")
				var ctx context.Context
				var cancel context.CancelFunc
				if mode == "expired" {
					wait := 200 * time.Millisecond
					if env.Engine == dialect.Oracle {
						wait = 1500 * time.Millisecond
					}
					ctx, cancel = context.WithTimeout(t.Context(), wait)
				} else {
					ctx, cancel = context.WithCancel(t.Context())
				}
				defer cancel()
				inserted := false
				err := own.InTx(ctx, func(tx *sql.Tx) error {
					if _, err := tx.ExecContext(ctx, "INSERT INTO probe (name) VALUES ("+d.Placeholder(1)+")", name); err != nil { //nolint:gosec // dialect text only
						return err
					}
					inserted = true
					if mode == "canceled" {
						cancel()
					}
					<-ctx.Done()
					return nil
				})
				if !inserted {
					t.Fatalf("context ended before INSERT completed: %s", safe(env.DB, err))
				}
				if err == nil {
					t.Fatal("InTx committed on an ended ctx")
				}
				t.Logf("InTx: %s", safe(env.DB, err))
				if probeExists(t, env, name) {
					t.Fatal("the row is visible after a commit on an ended ctx")
				}
				if _, err := sessionID(t.Context(), own); err != nil {
					t.Fatalf("the pool is not usable afterwards: %s", safe(env.DB, err))
				}
			})
		}
	})
}

// TestInTx_KilledSessionLeavesPool: the session is killed inside InTx (as an
// ORA-02396 idle kill would end it: the idle limit cannot be shortened by the
// test admin, so the admin kills the session). The attempt fails
// LostConnection, the session leaves the pool, and the retry runs on a new
// session and commits.
func TestInTx_KilledSessionLeavesPool(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		own := ownPool(t, env, 1)
		d := own.Dialect()
		name := env.Unique("kil")
		sidQ := "SELECT pg_backend_pid()::text"
		if d.Engine() == dialect.Oracle {
			sidQ = "SELECT SYS_CONTEXT('USERENV','SESSIONID') FROM dual"
		}
		var sessions []string
		attempts := 0
		err := own.InTx(t.Context(), func(tx *sql.Tx) error {
			attempts++
			var sid string
			if err := tx.QueryRowContext(t.Context(), sidQ).Scan(&sid); err != nil {
				return err
			}
			sessions = append(sessions, sid)
			if attempts == 1 {
				killRuntime(t, env)
			}
			_, err := tx.ExecContext(t.Context(), "INSERT INTO probe (name) VALUES ("+d.Placeholder(1)+")", name) //nolint:gosec // dialect text only
			return err
		})
		if err != nil {
			t.Fatalf("InTx = %s after %d attempts, want a retry that commits", safe(env.DB, err), attempts)
		}
		if attempts != 2 || sessions[0] == sessions[1] {
			t.Fatalf("attempts %d on sessions %v, want 2 on two sessions", attempts, sessions)
		}
		if !probeExists(t, env, name) {
			t.Fatal("the retried attempt's row is missing")
		}
		if _, err := sessionID(t.Context(), own); err != nil {
			t.Fatalf("the pool kept the killed session: %s", safe(env.DB, err))
		}
	})
}

// TestInSerializableTx_Isolation: a row committed by another session after
// the transaction's first read is not seen by its second read.
func TestInSerializableTx_Isolation(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		own := ownPool(t, env, 1)
		d := own.Dialect()
		tag := env.Unique("ser")
		count := func(q interface {
			QueryRowContext(context.Context, string, ...any) *sql.Row
		}) (int, error) {
			var n int
			err := q.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM probe WHERE name LIKE "+d.Placeholder(1), tag+"%").Scan(&n) //nolint:gosec // dialect text only
			return n, err
		}
		calls := 0
		err := own.InSerializableTx(t.Context(), func(tx *sql.Tx) error {
			calls++
			before, err := count(tx)
			if err != nil {
				return err
			}
			insertProbe(t, env.DB.SQL(), d, tag+"_x", 1)
			after, err := count(tx)
			if err != nil {
				return err
			}
			if before != after {
				t.Errorf("the second read saw %d rows, the first %d: not serializable", after, before)
			}
			return nil
		})
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if calls != 1 {
			t.Errorf("fn ran %d times", calls)
		}
	})
}

// TestInSerializableTx_LeakedTransaction (Oracle): a pooled session that
// holds an open transaction (a SELECT FOR UPDATE outside a transaction)
// makes SET TRANSACTION fail with ORA-01453; the attempt is rolled back and
// the session is pooled clean, so the next call succeeds on it.
func TestInSerializableTx_LeakedTransaction(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("Oracle only: Postgres has no transaction outside BEGIN")
		}
		own := ownPool(t, env, 1)
		d := own.Dialect()
		id := insertProbe(t, env.DB.SQL(), d, env.Unique("lk"), 1)
		before, err := sessionID(t.Context(), own)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if err := drain(t.Context(), own.SQL(), "SELECT id FROM probe WHERE id = :1 FOR UPDATE", id); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		err = own.InSerializableTx(t.Context(), func(*sql.Tx) error { return nil })
		if err == nil {
			t.Fatal("SET TRANSACTION succeeded on a session with an open transaction: the test proves nothing")
		}
		if got := safe(env.DB, err); !containsAll(got, "store: set transaction", "ORA-01453") {
			t.Fatalf("InSerializableTx = %s, want a set transaction error with ORA-01453", got)
		}
		if err := own.InSerializableTx(t.Context(), func(*sql.Tx) error { return nil }); err != nil {
			t.Fatalf("the next InSerializableTx: %s", safe(env.DB, err))
		}
		after, err := sessionID(t.Context(), own)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if after != before {
			t.Errorf("the session was replaced (%s to %s), want it pooled clean", before, after)
		}
		// The lock is gone: another session can take it at once.
		if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), "SELECT id FROM probe WHERE id = :1 FOR UPDATE NOWAIT", id)
			return err
		}); err != nil {
			t.Fatalf("the leaked transaction's lock is still held: %s", safe(env.DB, err))
		}
	})
}

// storeZone is the zone the Makefile's store run sets as TZ for the whole
// store test process: non-UTC and without daylight saving time.
const storeZone = "Asia/Kolkata"

// TestSession_TimeZone: the store run's process zone is non-UTC (it fails,
// not skips, otherwise: run it through make store-test, which sets
// TZ=Asia/Kolkata). go-ora sets an Oracle session's time zone at login to the
// process's local offset, and the session setup sets it back to UTC.
// Nothing writes time.Local.
func TestSession_TimeZone(t *testing.T) {
	if _, off := time.Now().Zone(); off == 0 {
		t.Fatalf("the process zone is UTC: run the store suite with TZ=%s (make store-test sets it)", storeZone)
	}
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("Oracle only")
		}
		var tz string
		if err := env.DB.SQL().QueryRowContext(t.Context(), "SELECT SESSIONTIMEZONE FROM dual").Scan(&tz); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if tz != "+00:00" {
			t.Errorf("SESSIONTIMEZONE = %q in a process zone of %s, want +00:00", tz, time.Local)
		}
	})
}

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}

// TestInTx_ExpiredMidStatementDoesNotCommit: ctx ends while fn's statement
// waits on a row lock another session holds, after fn's first write. The
// write must not be committed by any close of the session.
func TestInTx_ExpiredMidStatementDoesNotCommit(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		own := ownPool(t, env, 1)
		d := own.Dialect()
		locked := insertProbe(t, env.DB.SQL(), d, env.Unique("lkd"), 1)
		name := env.Unique("mid")
		holder, err := env.DB.SQL().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if _, err := holder.ExecContext(t.Context(), "UPDATE probe SET n = 2 WHERE id = "+d.Placeholder(1), locked); err != nil { //nolint:gosec // dialect text only
			_ = holder.Rollback()
			t.Fatal(safe(env.DB, err))
		}
		wait := 200 * time.Millisecond
		if env.Engine == dialect.Oracle {
			wait = 1500 * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		defer cancel()
		inserted := false
		err = own.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, "INSERT INTO probe (name) VALUES ("+d.Placeholder(1)+")", name); err != nil { //nolint:gosec // dialect text only
				return err
			}
			inserted = true
			_, err := tx.ExecContext(ctx, "UPDATE probe SET n = 3 WHERE id = "+d.Placeholder(1), locked) //nolint:gosec // dialect text only
			return err
		})
		_ = holder.Rollback()
		if !inserted {
			t.Fatalf("context expired before INSERT completed: %s", safe(env.DB, err))
		}
		if err == nil {
			t.Fatal("InTx succeeded through a held lock")
		}
		t.Logf("InTx: %s", safe(env.DB, err))
		// Let any close of the session finish before the read.
		own.SQL().SetMaxIdleConns(0)
		if probeExists(t, env, name) {
			t.Fatal("the write before the expired statement is visible: a close committed it")
		}
	})
}

// TestOra_LimitWithForUpdate: this ADB accepts the row-limiting clause with
// FOR UPDATE (older releases give ORA-02014); for Task 10.
func TestOra_LimitWithForUpdate(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("Oracle only")
		}
		err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
			return drain(t.Context(), tx, "SELECT id FROM probe ORDER BY id FETCH FIRST 1 ROWS ONLY FOR UPDATE")
		})
		// Older releases answer ORA-02014; this ADB accepts it (for Task 10).
		if err != nil {
			t.Fatalf("FETCH FIRST with FOR UPDATE: %s, want it accepted on this ADB", safe(env.DB, err))
		}
	})
}

// TestOra_KillErrorShapes: per path (Exec, Query, Commit), a statement on a
// killed session returns driver.ErrBadConn, class LostConnection (the task 5
// review's checklist item 2).
func TestOra_KillErrorShapes(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("Oracle only")
		}
		for _, path := range []string{"exec", "query", "commit"} {
			own := ownPool(t, env, 1)
			conn, err := own.SQL().Conn(t.Context())
			if err != nil {
				t.Fatal(safe(env.DB, err))
			}
			tx, err := conn.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(safe(env.DB, err))
			}
			if _, err := tx.ExecContext(t.Context(), "INSERT INTO probe (name) VALUES (:1)", env.Unique("ks")); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			killRuntime(t, env)
			switch path {
			case "exec":
				_, err = tx.ExecContext(t.Context(), "UPDATE probe SET n = 1 WHERE id = 0")
			case "query":
				var n int
				err = tx.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM probe").Scan(&n)
			case "commit":
				err = tx.Commit()
			}
			if c := own.Class(err); c != dialect.LostConnection {
				t.Errorf("%s on a killed session: %s, class %v, want LostConnection", path, safe(env.DB, err), c)
			}
			if !errors.Is(err, driver.ErrBadConn) {
				t.Errorf("%s on a killed session: %s, want driver.ErrBadConn (the shape recorded on the first run)", path, safe(env.DB, err))
			}
			_ = tx.Rollback()
			_ = conn.Close()
		}
	})
}

// drain runs a query and reads its rows to the end.
func drain(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, query string, args ...any) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() { //nolint:revive // the rows are only drained
	}
	return rows.Err()
}

// TestPlainCall_CtxEndNotReused: a plain statement (no InTx) whose ctx ends
// while it waits on a lock leaves its session unusable for reuse on Oracle
// (a break may be pending): the pool's next call runs on another session and
// does not get ORA-01013.
func TestPlainCall_CtxEndNotReused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		own := ownPool(t, env, 1)
		d := own.Dialect()
		locked := insertProbe(t, env.DB.SQL(), d, env.Unique("pc"), 1)
		before, err := sessionID(t.Context(), own)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		holder, err := env.DB.SQL().BeginTx(context.WithoutCancel(t.Context()), nil)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		defer func() { _ = holder.Rollback() }()
		if _, err := holder.ExecContext(t.Context(), "UPDATE probe SET n = 2 WHERE id = "+d.Placeholder(1), locked); err != nil { //nolint:gosec // dialect text only
			t.Fatal(safe(env.DB, err))
		}
		wait := 200 * time.Millisecond
		if env.Engine == dialect.Oracle {
			wait = 400 * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		defer cancel()
		if _, err := own.SQL().ExecContext(ctx, "UPDATE probe SET n = 3 WHERE id = "+d.Placeholder(1), locked); err == nil { //nolint:gosec // dialect text only
			t.Fatal("the update went through a held lock")
		}
		_ = holder.Rollback()
		after, err := sessionID(t.Context(), own)
		if err != nil {
			t.Fatalf("the next call: %s", safe(env.DB, err))
		}
		if env.Engine == dialect.Oracle && after == before {
			t.Errorf("the next call reused session %s after its ctx ended", before)
		}
	})
}

// TestPool_CloseIdleSession: closing a pool with an idle session returns nil
// (on Oracle the socket-first close's closed-transport error is dropped).
func TestPool_CloseIdleSession(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		cfg := env.Config
		cfg.MaxOpenConns, cfg.MaxIdleConns = 1, 1
		db, err := store.Open(t.Context(), cfg)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if _, err := sessionID(t.Context(), db); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if idle := db.SQL().Stats().Idle; idle != 1 {
			t.Fatalf("%d idle sessions, want 1", idle)
		}
		if err := db.Close(); err != nil {
			t.Errorf("Close: %s", safe(env.DB, err))
		}
	})
}
