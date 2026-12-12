package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sijms/go-ora/v2/network"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
	"github.com/ericfitz/agentmesh/internal/store/pg"
)

// fakeExecer records ExecContext calls and answers from errs in turn.
type fakeExecer struct {
	errs  []error
	calls []string
	args  [][]any
}

func (f *fakeExecer) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, errors.New("not used")
}
func (f *fakeExecer) QueryRowContext(context.Context, string, ...any) *sql.Row { return nil }
func (f *fakeExecer) ExecContext(_ context.Context, q string, args ...any) (sql.Result, error) {
	f.calls = append(f.calls, q)
	f.args = append(f.args, args)
	var err error
	if len(f.errs) > 0 {
		err, f.errs = f.errs[0], f.errs[1:]
	}
	return nil, err
}

func TestExecUpsert_SecondTryOnOracleOnly(t *testing.T) {
	oraDup := fmt.Errorf("x: %w", network.NewOracleError(1))
	f := &fakeExecer{errs: []error{oraDup, nil}}
	if _, err := ExecUpsert(t.Context(), f, ora.Dialect{}, "MERGE", 1); err != nil || len(f.calls) != 2 {
		t.Errorf("Oracle: err %v, %d calls; want nil, 2", err, len(f.calls))
	}
	f = &fakeExecer{errs: []error{oraDup, oraDup, nil}}
	if _, err := ExecUpsert(t.Context(), f, ora.Dialect{}, "MERGE", 1); err == nil || len(f.calls) != 2 {
		t.Errorf("Oracle, two violations: err %v, %d calls; want the error, 2", err, len(f.calls))
	}
	f = &fakeExecer{errs: []error{fmt.Errorf("x: %w", network.NewOracleError(1400)), nil}}
	if _, err := ExecUpsert(t.Context(), f, ora.Dialect{}, "MERGE", 1); err == nil || len(f.calls) != 1 {
		t.Errorf("Oracle, other error: err %v, %d calls; want the error, 1", err, len(f.calls))
	}
	f = &fakeExecer{errs: []error{fmt.Errorf("x: %w", &pgconn.PgError{Code: "23505"}), nil}}
	if _, err := ExecUpsert(t.Context(), f, pg.Dialect{}, "INSERT", 1); err == nil || len(f.calls) != 1 {
		t.Errorf("Postgres: err %v, %d calls; want the error, 1", err, len(f.calls))
	}
}

func TestOraInsertReturningID_OutBindLast(t *testing.T) {
	f := &fakeExecer{}
	if _, err := (ora.Dialect{}).InsertReturningID(t.Context(), f, "INSERT INTO probe (name, n) VALUES (:1, :2)", "a", 1); err != nil {
		t.Fatal(err)
	}
	if want := "INSERT INTO probe (name, n) VALUES (:1, :2) RETURNING id INTO :3"; len(f.calls) != 1 || f.calls[0] != want {
		t.Fatalf("statement %q, want %q", f.calls, want)
	}
	a := f.args[0]
	if len(a) != 3 || a[0] != "a" || a[1] != 1 {
		t.Fatalf("args %v", a)
	}
	if out, ok := a[2].(sql.Out); !ok || out.In {
		t.Fatalf("the last arg is %T, want an output sql.Out", a[2])
	} else if _, ok := out.Dest.(*int64); !ok {
		t.Fatalf("the out bind's Dest is %T, want *int64", out.Dest)
	}
}

// txDriver is a fake driver whose transactions commit with commitErr and
// roll back with rollbackErr; it counts the sessions it opens.
type txDriver struct {
	commitErr, rollbackErr error
	rollbackDelay          time.Duration
	connects, closes       atomic.Int32
	// plain makes the sessions neither SessionResetter nor Validator, as
	// pgx's and go-ora's are not: database/sql then discards a session
	// itself after a rollback on ctx end.
	plain bool
}

// plainConn is a txConn without ResetSession and IsValid.
type plainConn struct{ d *txDriver }

func (c plainConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not used") }
func (c plainConn) Close() error                        { c.d.closes.Add(1); return nil }
func (c plainConn) Begin() (driver.Tx, error)           { return txTx(c), nil }

type txConn struct{ d *txDriver }
type txTx struct{ d *txDriver }

func (d *txDriver) Connect(context.Context) (driver.Conn, error) {
	d.connects.Add(1)
	if d.plain {
		return plainConn{d}, nil
	}
	return txConn{d}, nil
}
func (d *txDriver) Driver() driver.Driver            { return nil }
func (c txConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not used") }
func (c txConn) Close() error                        { c.d.closes.Add(1); return nil }

// ResetSession and IsValid make database/sql keep the session after a
// rollback on ctx end, as it does for pgx's connection.
func (c txConn) ResetSession(context.Context) error { return nil }
func (c txConn) IsValid() bool                      { return true }
func (c txConn) Begin() (driver.Tx, error)          { return txTx(c), nil }
func (t txTx) Commit() error                        { return t.d.commitErr }
func (t txTx) Rollback() error {
	time.Sleep(t.d.rollbackDelay)
	return t.d.rollbackErr
}

func fakeDBWith(t *testing.T, drv *txDriver, maxOpen int) *DB {
	db := sql.OpenDB(drv)
	db.SetMaxOpenConns(maxOpen)
	t.Cleanup(func() { _ = db.Close() })
	return &DB{db: db, d: pg.Dialect{}}
}

func fakeDB(t *testing.T, commitErr error) *DB {
	return fakeDBWith(t, &txDriver{commitErr: commitErr}, 0)
}

func TestInTx_Attempts(t *testing.T) {
	pgE := func(code string) error {
		return fmt.Errorf("x: %w", &pgconn.PgError{Code: code, Message: "server text"})
	}
	for _, c := range []struct {
		name  string
		err   error
		calls int
	}{
		{"serialization", pgE("40001"), 3},
		{"deadlock", pgE("40P01"), 3},
		{"lost connection", pgE("57P01"), 3},
		{"lock timeout", pgE("55P03"), 1},
		{"unique", pgE("23505"), 1},
		{"Go error", errors.New("x"), 1},
	} {
		calls := 0
		err := fakeDB(t, nil).InTx(t.Context(), func(*sql.Tx) error { calls++; return c.err })
		if !errors.Is(err, c.err) || calls != c.calls {
			t.Errorf("%s: err %v, fn ran %d times; want %d", c.name, err, calls, c.calls)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	err := fakeDB(t, nil).InTx(ctx, func(*sql.Tx) error { calls++; cancel(); return pgE("40001") })
	if err == nil || calls != 1 {
		t.Errorf("ended context: err %v, fn ran %d times; want 1", err, calls)
	}
}

func TestInTx_CommitFailureNotRetried(t *testing.T) {
	cause := fmt.Errorf("x: %w", &pgconn.PgError{Code: "57P01", Message: "terminating connection SECRET"})
	calls := 0
	db := fakeDB(t, cause)
	err := db.InTx(t.Context(), func(*sql.Tx) error { calls++; return nil })
	if !errors.Is(err, ErrCommitUnknown) || calls != 1 {
		t.Fatalf("err %v, fn ran %d times; want ErrCommitUnknown, 1", err, calls)
	}
	if db.Class(err) != dialect.LostConnection {
		t.Errorf("class %v, want LostConnection", db.Class(err))
	}
	if strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), "SQLSTATE 57P01") {
		t.Errorf("error text %q: want the code, not the server message", err)
	}
}

func TestInTx_RollbackFailureNotRetried(t *testing.T) {
	drv := &txDriver{rollbackErr: errors.New("rollback broke")}
	db := fakeDBWith(t, drv, 0)
	ser := fmt.Errorf("x: %w", &pgconn.PgError{Code: "40001", Message: "SECRET-fn-text"})
	calls := 0
	err := db.InTx(t.Context(), func(*sql.Tx) error { calls++; return ser })
	if calls != 1 || !errors.Is(err, ser) || !strings.Contains(err.Error(), "the rollback after an error of class Serialization failed, not retried") {
		t.Fatalf("err %q, fn ran %d times; want the rollback failure, 1", err, calls)
	}
	if strings.Contains(err.Error(), "rollback broke") || strings.Contains(err.Error(), "SECRET-fn-text") {
		t.Errorf("error text %q holds the driver's rollback text", err)
	}
	drv.rollbackErr = nil
	if err := db.InTx(t.Context(), func(*sql.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if n := drv.connects.Load(); n != 2 {
		t.Errorf("%d sessions opened, want 2: the session whose rollback failed was reused", n)
	}
}

func TestInTx_LostSessionRetriedDespiteRollbackFailure(t *testing.T) {
	drv := &txDriver{rollbackErr: errors.New("conn closed")}
	db := fakeDBWith(t, drv, 0)
	calls := 0
	_ = db.InTx(t.Context(), func(*sql.Tx) error {
		calls++
		return fmt.Errorf("x: %w", &pgconn.PgError{Code: "57P01", Severity: "FATAL"})
	})
	if calls != 3 {
		t.Fatalf("fn ran %d times, want 3", calls)
	}
	if n := drv.connects.Load(); n != 3 {
		t.Errorf("%d sessions opened, want 3 (each lost one discarded)", n)
	}
}

func TestInTx_PanicLeavesPoolUsable(t *testing.T) {
	db := fakeDBWith(t, &txDriver{}, 1)
	func() {
		defer func() {
			if recover() != "boom" {
				t.Error("the panic was not re-raised")
			}
		}()
		_ = db.InTx(t.Context(), func(*sql.Tx) error { panic("boom") })
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := db.InTx(ctx, func(*sql.Tx) error { return nil }); err != nil {
		t.Fatalf("the one-session pool is not usable after the panic: %v", err)
	}
}

func TestInTx_PausesBetweenAttempts(t *testing.T) {
	db := fakeDB(t, nil)
	start := time.Now()
	_ = db.InTx(t.Context(), func(*sql.Tx) error { return fmt.Errorf("x: %w", &pgconn.PgError{Code: "40001"}) })
	if el := time.Since(start); el < 20*time.Millisecond {
		t.Errorf("3 attempts took %v, want at least two 10 ms pauses", el)
	}
}

func TestErrors_Described(t *testing.T) {
	const secret = "SECRET-value-91c2"
	const endpoint = "db-host-7f.example.internal:1521"
	server := fmt.Errorf("x: %w", &pgconn.PgError{Code: "40P01", Message: "deadlock on " + secret})
	transport := fmt.Errorf("x: %w", &net.OpError{Op: "read", Net: "tcp", Addr: fakeAddr(endpoint), Err: errors.New("reset by " + secret)})
	mine := errors.New("my own error")
	check := func(name string, err, cause error, want dialect.Class, d dialect.Dialect) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
		if msg := err.Error(); strings.Contains(msg, secret) || strings.Contains(msg, endpoint) || strings.Contains(msg, "db-host") {
			t.Errorf("%s: error text %q holds driver text", name, msg)
		}
		if !errors.Is(err, cause) || d.Classify(err) != want {
			t.Errorf("%s: cause or class lost (%v)", name, d.Classify(err))
		}
	}
	for _, c := range []struct {
		name  string
		cause error
		want  dialect.Class
	}{{"server", server, dialect.Deadlock}, {"transport", transport, dialect.LostConnection}} {
		if err := fakeDB(t, nil).InTx(t.Context(), func(*sql.Tx) error { return c.cause }); err != c.cause { //nolint:errorlint // fn's error must come back as the same value
			t.Errorf("InTx fn %s: fn's error did not come back unchanged", c.name)
		}
		check("commit "+c.name, fakeDB(t, c.cause).InTx(t.Context(), func(*sql.Tx) error { return nil }), c.cause, c.want, pg.Dialect{})
		_, err := ExecUpsert(t.Context(), &fakeExecer{errs: []error{c.cause}}, pg.Dialect{}, "INSERT", 1)
		check("upsert "+c.name, err, c.cause, c.want, pg.Dialect{})
		_, err = (ora.Dialect{}).InsertReturningID(t.Context(), &fakeExecer{errs: []error{c.cause}}, "INSERT INTO probe (name) VALUES (:1)", "a")
		check("insert returning id "+c.name, err, c.cause, (ora.Dialect{}).Classify(c.cause), ora.Dialect{})
	}
	if err := fakeDB(t, nil).InTx(t.Context(), func(*sql.Tx) error { return mine }); err != mine { //nolint:errorlint // fn's own error must come back unwrapped
		t.Errorf("fn's own error came back as %v, want it as is", err)
	}
}

type fakeAddr string

func (a fakeAddr) Network() string { return "tcp" }
func (a fakeAddr) String() string  { return string(a) }

// cancelInFn is an InTx fn that ends ctx and waits until database/sql has
// begun its ctx-end rollback (the transaction reports ErrTxDone).
func cancelInFn(ctx context.Context, cancel context.CancelFunc) func(*sql.Tx) error {
	return func(tx *sql.Tx) error {
		cancel()
		for range 1000 {
			if _, err := tx.ExecContext(context.Background(), "x"); errors.Is(err, sql.ErrTxDone) {
				break
			}
			time.Sleep(time.Millisecond)
		}
		return ctx.Err()
	}
}

func TestInTx_TxDoneDiscardsSession(t *testing.T) {
	drv := &txDriver{}
	db := fakeDBWith(t, drv, 0)
	ctx, cancel := context.WithCancel(t.Context())
	err := db.InTx(ctx, cancelInFn(ctx, cancel))
	if !errors.Is(err, context.Canceled) || !errors.Is(err, sql.ErrTxDone) ||
		!strings.Contains(err.Error(), "the transaction had already ended") || strings.Contains(err.Error(), "rollback") {
		t.Fatalf("err %q: want the ended-transaction error wrapping fn's error", err)
	}
	if err := db.InTx(t.Context(), func(*sql.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if n := drv.connects.Load(); n != 2 {
		t.Errorf("%d sessions opened, want 2: the session was pooled after ErrTxDone", n)
	}
}

func TestInTx_SlowCtxEndRollbackNeverPooled(t *testing.T) {
	drv := &txDriver{plain: true, rollbackDelay: 20 * time.Millisecond}
	db := fakeDBWith(t, drv, 0)
	for range 10 {
		ctx, cancel := context.WithCancel(t.Context())
		_ = db.InTx(ctx, cancelInFn(ctx, cancel))
	}
	deadline := time.Now().Add(2 * time.Second)
	for drv.closes.Load() < drv.connects.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if o, c, idle := drv.connects.Load(), drv.closes.Load(), db.db.Stats().Idle; c != o || idle != 0 {
		t.Errorf("opened %d, closed %d, idle %d: a session was pooled under a ctx-end rollback", o, c, idle)
	}
}

func TestInTx_FnEndingTheTransactionNotRetried(t *testing.T) {
	db := fakeDB(t, nil)
	calls := 0
	err := db.InTx(t.Context(), func(tx *sql.Tx) error {
		calls++
		_ = tx.Commit()
		return fmt.Errorf("x: %w", &pgconn.PgError{Code: "40001"})
	})
	if calls != 1 || err == nil || !strings.Contains(err.Error(), "already ended") {
		t.Fatalf("fn ran %d times, err %v; want 1 and the ended-transaction error", calls, err)
	}
}

func TestInTx_PanicWithFailedRollbackDiscards(t *testing.T) {
	drv := &txDriver{rollbackErr: errors.New("rollback broke")}
	db := fakeDBWith(t, drv, 0)
	func() {
		defer func() { _ = recover() }()
		_ = db.InTx(t.Context(), func(*sql.Tx) error { panic("boom") })
	}()
	drv.rollbackErr = nil
	if err := db.InTx(t.Context(), func(*sql.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if n := drv.connects.Load(); n != 2 {
		t.Errorf("%d sessions opened, want 2", n)
	}
}

func TestInTx_CommitErrorDiscardsSession(t *testing.T) {
	drv := &txDriver{commitErr: errors.New("commit broke")}
	db := fakeDBWith(t, drv, 0)
	if err := db.InTx(t.Context(), func(*sql.Tx) error { return nil }); !errors.Is(err, ErrCommitUnknown) {
		t.Fatalf("err %v", err)
	}
	drv.commitErr = nil
	if err := db.InTx(t.Context(), func(*sql.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if n := drv.connects.Load(); n != 2 {
		t.Errorf("%d sessions opened, want 2: the session whose commit failed was reused", n)
	}
}

func TestInTx_LostConnectionDiscardsSession(t *testing.T) {
	drv := &txDriver{}
	db := fakeDBWith(t, drv, 0)
	calls := 0
	_ = db.InTx(t.Context(), func(*sql.Tx) error {
		calls++
		return fmt.Errorf("x: %w", &pgconn.PgError{Code: "57P01"})
	})
	if calls != 3 {
		t.Fatalf("fn ran %d times, want 3", calls)
	}
	if n := drv.connects.Load(); n != 3 {
		t.Errorf("%d sessions opened, want 3: a lost session was reused after a good rollback", n)
	}
}

func TestInTx_ErrNotRetried(t *testing.T) {
	ser := fmt.Errorf("x: %w", &pgconn.PgError{Code: "40001"})
	// A failed rollback after a retryable error.
	err := fakeDBWith(t, &txDriver{rollbackErr: errors.New("rollback broke")}, 0).
		InTx(t.Context(), func(*sql.Tx) error { return ser })
	if !errors.Is(err, ErrNotRetried) || !errors.Is(err, ser) {
		t.Errorf("failed rollback: %v is not ErrNotRetried wrapping fn's error", err)
	}
	// fn ended the transaction itself (the rollback finds ErrTxDone).
	err = fakeDB(t, nil).InTx(t.Context(), func(tx *sql.Tx) error { _ = tx.Commit(); return ser })
	if !errors.Is(err, ErrNotRetried) {
		t.Errorf("ended transaction: %v is not ErrNotRetried", err)
	}
	// fn's own unclassified error and a rollback failing with 57P01.
	mine := errors.New("my own error")
	err = fakeDBWith(t, &txDriver{rollbackErr: fmt.Errorf("x: %w", &pgconn.PgError{Code: "57P01"})}, 0).
		InTx(t.Context(), func(*sql.Tx) error { return mine })
	if !errors.Is(err, ErrNotRetried) || !errors.Is(err, mine) {
		t.Errorf("own error, lost rollback: %v is not ErrNotRetried wrapping fn's error", err)
	}
}

func TestDB_Describe(t *testing.T) {
	for name, c := range map[string]struct {
		db   *DB
		err  error
		want string
	}{
		"pg":  {&DB{d: pg.Dialect{}}, fmt.Errorf("x: %w", &pgconn.PgError{Code: "23505", Message: "SECRET-v"}), "op: SQLSTATE 23505"},
		"ora": {&DB{d: ora.Dialect{}}, fmt.Errorf("x: %w", &network.OracleError{ErrCode: 1, ErrMsg: "ORA-00001: SECRET-v"}), "op: ORA-00001"},
		"go":  {&DB{d: ora.Dialect{}}, errors.New("dial SECRET-v"), "op: Other"},
	} {
		got := c.db.Describe("op", c.err)
		if got.Error() != c.want || !errors.Is(got, c.err) {
			t.Errorf("%s: %q, want %q with the cause kept", name, got, c.want)
		}
	}
}

func TestInSerializableTx_FailedSetAndRollbackDiscards(t *testing.T) {
	drv := &txDriver{rollbackErr: errors.New("rollback broke")}
	db := fakeDBWith(t, drv, 0)
	calls := 0
	err := db.InSerializableTx(t.Context(), func(*sql.Tx) error { calls++; return nil })
	if err == nil || calls != 0 || strings.Contains(err.Error(), "not used") || strings.Contains(err.Error(), "rollback broke") {
		t.Fatalf("err %q, fn ran %d times; want a described failure and fn never run", err, calls)
	}
	drv.rollbackErr = nil
	if err := db.InTx(t.Context(), func(*sql.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if n := drv.connects.Load(); n != 2 {
		t.Errorf("%d sessions opened, want 2: the session whose SET TRANSACTION and rollback failed was pooled", n)
	}
}

func TestInSerializableTx_NotRetriedKeepsSetLabel(t *testing.T) {
	err := fakeDBWith(t, &txDriver{rollbackErr: errors.New("rollback broke")}, 0).
		InSerializableTx(t.Context(), func(*sql.Tx) error { return nil })
	if err == nil || !strings.HasPrefix(err.Error(), "store: set transaction: the rollback after an error of class Other failed, not retried") ||
		!errors.Is(err, ErrNotRetried) {
		t.Fatalf("err %q: want the set transaction label and ErrNotRetried", err)
	}
}

func TestInSerializableTx_SetFailureDescribed(t *testing.T) {
	err := fakeDB(t, nil).InSerializableTx(t.Context(), func(*sql.Tx) error { return nil })
	if err == nil || !strings.HasPrefix(err.Error(), "store: set transaction: ") || strings.Contains(err.Error(), "not used") {
		t.Fatalf("err %q: want the described SET TRANSACTION failure", err)
	}
}

// TestInTx_RollbackAfterCtxEndNeverPooled: fn ends ctx and returns at once,
// so InTx's own rollback can beat database/sql's ctx-end rollback and return
// nil. go-ora runs that rollback under the transaction's ended ctx and sends
// a break, which the server answers on the session's next call (ORA-01013,
// seen on the ADB): a session whose ctx ended is never pooled.
func TestInTx_RollbackAfterCtxEndNeverPooled(t *testing.T) {
	drv := &txDriver{plain: true}
	db := fakeDBWith(t, drv, 0)
	for range 20 {
		ctx, cancel := context.WithCancel(t.Context())
		_ = db.InTx(ctx, func(*sql.Tx) error {
			cancel()
			return ctx.Err()
		})
	}
	deadline := time.Now().Add(2 * time.Second)
	for drv.closes.Load() < drv.connects.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if o, c, idle := drv.connects.Load(), drv.closes.Load(), db.db.Stats().Idle; c != o || idle != 0 {
		t.Errorf("opened %d, closed %d, idle %d: a session whose ctx ended was pooled", o, c, idle)
	}
}
