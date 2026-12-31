// Package store opens the database: one pool per store, through a connector
// that points every new session at the schema owner's tables.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/sijms/go-ora/v3/network"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
	"github.com/ericfitz/agentmesh/internal/store/pg"
)

// Config says how to reach the store. Connect is a connection string without
// credentials (Postgres key=value or URL) or a full Oracle connect descriptor;
// no alias is resolved.
type Config struct {
	Engine                           dialect.Engine
	Connect, User, WalletDir, Owner  string
	Password                         secret.String
	MaxOpenConns, MaxIdleConns       int
	ConnMaxLifetime, ConnMaxIdleTime time.Duration
}

var ownerPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,29}$`)

// ValidOwner reports whether name may be used as the schema owner: it cannot
// be bound, so it is checked against ^[a-z][a-z0-9_]{0,29}$ and written quoted.
func ValidOwner(name string) bool { return ownerPattern.MatchString(name) }

// connectTimeout bounds the whole handshake (dial, TLS, login and session
// setup) of every new connection, not only Open's first; tests shorten it.
// A refusal that arrives later is not seen by the login gate (loginGate), so
// check how long the database takes to refuse a login before lowering it.
var connectTimeout = 10 * time.Second

// DB is an open store.
type DB struct {
	db    *sql.DB
	d     dialect.Dialect
	owner string // Config.Owner: the schema the sessions resolve names in
}

// SQL returns the pool.
func (d *DB) SQL() *sql.DB { return d.db }

// Dialect returns the engine's dialect.
func (d *DB) Dialect() dialect.Dialect { return d.d }

// Close closes the pool.
func (d *DB) Close() error { return d.db.Close() }

func (c Config) validate() error {
	switch {
	case !c.Engine.Valid():
		return errors.New("store: db_engine must be postgres or oracle")
	case !ValidOwner(c.Owner):
		return errors.New("store: db_owner must match ^[a-z][a-z0-9_]{0,29}$")
	case c.Connect == "":
		return errors.New("store: db_connect is empty")
	case c.User == "":
		return errors.New("store: db_user is empty")
	case c.Password.IsZero():
		return errors.New("store: db_password is empty")
	case c.MaxOpenConns < 1:
		return errors.New("store: db_max_open_conns must be at least 1")
	case c.MaxIdleConns < 1:
		return errors.New("store: db_max_idle_conns must be at least 1")
	case c.ConnMaxLifetime < 0:
		return errors.New("store: db_conn_max_lifetime must not be negative")
	case c.ConnMaxIdleTime < 0:
		return errors.New("store: db_conn_max_idle_time must not be negative")
	}
	return nil
}

// Open validates cfg, opens the pool and pings it under a connect deadline of
// 10 seconds derived from ctx (the drivers' own dials are bounded the same
// way). Errors name the store and engine and carry a server code or redacted
// text, never the connect string or the password.
func Open(ctx context.Context, cfg Config) (*DB, error) {
	return open(ctx, cfg, Dial, sessionProtocolQuery)
}

// open is Open with the raw sockets made by dial.
// tlsQuery is the Oracle session protocol query (sessionProtocolQuery outside
// tests).
func open(ctx context.Context, cfg Config, dial func(context.Context, string, string) (net.Conn, error), tlsQuery string) (*DB, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	switch cfg.Engine {
	case dialect.Postgres:
		inner, err := pg.NewConnector(cfg.Connect, cfg.User, cfg.Password.Reveal(), connectTimeout, dial)
		if err != nil {
			// NewConnector's own error, fixed text without the connect string.
			return nil, fmt.Errorf("store: open %s store: %w", cfg.Engine, err)
		}
		return openWith(ctx, cfg, inner, nil, tlsQuery)
	case dialect.Oracle:
		dsn := ora.DSN(cfg.Connect, cfg.User, cfg.Password.Reveal(), cfg.WalletDir, int((connectTimeout+time.Second-1)/time.Second))
		inner, err := ora.NewConnector(dsn, dial)
		if err != nil {
			// NewConnector's own error, fixed text without the connect string.
			return nil, fmt.Errorf("store: open %s store: %w", cfg.Engine, err)
		}
		return openWith(ctx, cfg, inner, []string{dsn}, tlsQuery)
	default:
		return nil, fmt.Errorf("store: db_engine %q is not postgres or oracle", cfg.Engine)
	}
}

// DialectFor is the dialect of engine, which the configuration has checked.
func DialectFor(engine dialect.Engine) dialect.Dialect {
	if engine == dialect.Oracle {
		return ora.Dialect{}
	}
	return pg.Dialect{}
}

// openWith opens the pool over inner; extra are more values errors are
// redacted of (the DSN).
func openWith(ctx context.Context, cfg Config, inner driver.Connector, extra []string, tlsQuery string) (*DB, error) {
	d := DialectFor(cfg.Engine)
	redact := append([]string{cfg.Password.Reveal(), cfg.Connect}, extra...)
	conn := newSessionConnector(inner, d.SessionSetup(cfg.Owner), cfg.Engine)
	conn.redact = redact
	conn.tlsQuery = tlsQuery
	db := sql.OpenDB(conn)
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(min(cfg.MaxIdleConns, cfg.MaxOpenConns))
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	db.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
	pctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if err := db.PingContext(pctx); err != nil {
		_ = db.Close()
		return nil, Describe(d, "store: open "+string(cfg.Engine)+" store", err)
	}
	return &DB{db: db, d: d, owner: cfg.Owner}, nil
}

// ErrCommitUnknown wraps a failed commit: the transaction may or may not
// have committed, so it is never retried here (only behind an idempotency
// receipt, part 2). It is also returned when the outcome is known but the
// commit call failed (sql.ErrTxDone; pgx turning a commit of an aborted
// transaction into a rollback), and for a serialization failure (40001)
// raised at COMMIT, by design. The cause stays reachable for Class.
var ErrCommitUnknown = errors.New("store: the commit's outcome is unknown")

// ErrNotRetried marks every InTx or InSerializableTx error for an attempt it
// decided not to retry because its rollback failed or found the transaction
// already ended, whatever the classes of fn's error and the rollback's.
var ErrNotRetried = errors.New("store: the attempt was not retried")

// LockWait is the wait of every row lock (Dialect.ForUpdate) in the server.
const LockWait = 5 * time.Second

// SessionGrace is how long past its lease a session still counts as live
// (delivery-03). Tasks A.2 and B.6 share it.
const SessionGrace = 5 * time.Second

// Now is the database clock in UTC, truncated to milliseconds so it can be
// bound as it is.
func (d *DB) Now(ctx context.Context) (time.Time, error) { return d.NowOn(ctx, d.db) }

// NowOn is Now read on q, so that a transaction need no second connection.
func (d *DB) NowOn(ctx context.Context, on dialect.Queryer) (time.Time, error) {
	q := "SELECT " + d.d.Now()
	if d.d.Engine() == dialect.Oracle {
		q += " FROM dual"
	}
	var t time.Time
	if err := on.QueryRowContext(ctx, q).Scan(&t); err != nil {
		return time.Time{}, d.Describe("store: now", err)
	}
	return t.UTC().Truncate(time.Millisecond), nil
}

// maxAttempts bounds InTx.
const maxAttempts = 3

// Class classifies err with the store's dialect: it reports the class the
// engine's classifier finds first in the error tree, where a server error
// wins over a plain Go error. An InTx error that was not retried (a failed
// rollback, an ended transaction) holds fn's error and the rollback's, so
// its class may be either's. errors.Is(err, ErrNotRetried), not the class,
// says whether a retry happened; callers never retry InTx themselves on the
// class alone.
func (d *DB) Class(err error) dialect.Class { return d.d.Classify(err) }

// Describe is the store's safe describer for production use: err labeled
// with op and its server code (SQLSTATE or ORA-) or, for any other error, its
// class under the store's dialect, never driver text (the dialect.Describe
// rule). The cause stays reachable through errors.Is/As. Describe errors
// before logging them or putting them in a response.
func (d *DB) Describe(op string, err error) error { return Describe(d.d, op, err) }

// Describe labels err with op and its server code (SQLSTATE or ORA-) or, for
// any other error, its class under dl, never driver text (the dialect.Describe
// rule). The cause stays reachable through errors.Is/As.
func Describe(dl dialect.Dialect, op string, err error) error {
	var pe *pgconn.PgError
	var oe *network.OracleError
	switch {
	case errors.As(err, &pe):
		return pg.Describe(op, err)
	case errors.As(err, &oe), dl.Engine() == dialect.Oracle:
		return ora.Describe(op, err)
	}
	return pg.Describe(op, err)
}

// retryable reports whether an attempt that failed before its commit was sent
// may run again in a fresh transaction.
func retryable(c dialect.Class) bool {
	return c == dialect.Serialization || c == dialect.Deadlock || c == dialect.LostConnection
}

// definiteAtCommit reports whether a COMMIT that fails with class c has
// certainly rolled the transaction back: the server refused it for a reason
// of its own. A lost connection or any other error leaves the outcome unknown.
func definiteAtCommit(c dialect.Class) bool {
	switch c {
	case dialect.Serialization, dialect.Deadlock, dialect.Constraint, dialect.UniqueViolation:
		return true
	}
	return false
}

// InTx runs fn in a transaction and commits it.
//
// fn must do database work only through tx, be safe to run again, never call
// tx.Commit or tx.Rollback, and never run a statement that commits by itself
// (Oracle DDL): a retried attempt runs it afresh.
//
// Errors returned by fn come back unchanged (the same value), so the caller's
// errors.Is/As and wrapping work; they can hold driver text, so describe them
// (Describe) before logging. InTx describes only the errors it makes itself
// (begin, rollback, an ended transaction, commit), whose text never includes
// fn's error text, at most its class; ctx's own error comes back as it is.
//
// Each attempt runs on a session of its own. An attempt that fails before the
// commit with a Serialization, Deadlock or LostConnection error is rolled
// back (ORA-00060 undoes only the victim's statement; its locks stay until the
// rollback) and, after a pause of 10 to 50 ms, run again in a fresh
// transaction, at most 3 attempts in all, unless ctx has ended.
//
// The session goes back to the pool only when its rollback returned nil and
// ctx has not ended; it is closed after any rollback error, once ctx has
// ended, after sql.ErrTxDone (database/sql may still be rolling back under an
// ended ctx, and go-ora can answer a cancel with ORA-01013 without rolling
// back), after a LostConnection error and after a failed commit.
//
// An attempt whose rollback found the transaction already ended is never
// retried. An attempt whose rollback failed is not retried either, with one
// exception: when fn's error was LostConnection the server has already ended
// the session's transaction, so the attempt is retried. An error that ends
// the retries this way wraps ErrNotRetried, whatever the classes of fn's
// error and the rollback's. A panic in fn rolls back (by the same rule) and goes on.
//
// A failed commit whose class says the server rolled the transaction back
// (Serialization, Deadlock, Constraint, UniqueViolation) keeps that class and
// is retried like a statement error of the same class. Any other failed
// commit is never retried: it returns ErrCommitUnknown wrapping the described
// cause.
//
// When ctx has ended by the time fn returns nil, no commit is sent: the
// attempt is rolled back and fails with ctx's error.
func (d *DB) InTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return d.run(ctx, "", fn)
}

// serializable is InSerializableTx's first statement, valid on both engines.
const serializable = "SET TRANSACTION ISOLATION LEVEL SERIALIZABLE"

// InSerializableTx is InTx with a serializable transaction, begun the same
// way on both engines: a plain BeginTx (go-ora refuses any
// sql.TxOptions isolation) and SET TRANSACTION ISOLATION LEVEL SERIALIZABLE
// as each attempt's first statement. Every InTx rule applies (retries, the
// session discard rule, ErrNotRetried, ErrCommitUnknown, described errors).
// A failed SET TRANSACTION is handled as an error of the attempt, described
// like the other errors InTx makes itself, under the label "store: set
// transaction".
//
// Postgres's serializable isolation (SSI) often reports a serialization
// failure at COMMIT: it keeps its Serialization class and is retried like
// Oracle's ORA-08177, which arrives at the statement, inside fn.
func (d *DB) InSerializableTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return d.run(ctx, serializable, fn)
}

// run is InTx and InSerializableTx: attempts with setup as the first
// statement of each transaction (none when empty).
func (d *DB) run(ctx context.Context, setup string, fn func(tx *sql.Tx) error) error {
	for attempt := 1; ; attempt++ {
		retry, err := d.attempt(ctx, setup, fn)
		if err == nil || !retry || attempt >= maxAttempts || ctx.Err() != nil {
			return err
		}
		if pause(ctx) != nil {
			return err
		}
	}
}

// attempt runs one InTx attempt and says whether it may be retried.
func (d *DB) attempt(ctx context.Context, setup string, fn func(tx *sql.Tx) error) (retry bool, err error) {
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return retryable(d.Class(err)), Describe(d.d, "store: transaction", err)
	}
	defer func() {
		// go-ora runs Commit and Rollback under the transaction's ctx; once it
		// has ended, go-ora sends a break that the server answers on the
		// session's next call (ORA-01013). A session whose ctx ended is never
		// pooled, whatever its rollback or commit returned.
		if ctx.Err() != nil {
			Discard(conn)
		}
		_ = conn.Close()
	}()
	// A canceled statement can make pgx close the session asynchronously.
	// Capture only the completion signal while this connection is usable.
	var cleanup <-chan struct{}
	if d.d.Engine() == dialect.Postgres {
		if err := conn.Raw(func(raw any) error {
			if c, ok := raw.(*stdlib.Conn); ok {
				cleanup = c.Conn().PgConn().CleanupDone()
			}
			return nil
		}); err != nil {
			return retryable(d.Class(err)), Describe(d.d, "store: transaction", err)
		}
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		if d.Class(err) == dialect.LostConnection {
			Discard(conn)
		}
		return retryable(d.Class(err)), Describe(d.d, "store: transaction", err)
	}
	finished := false
	defer func() {
		// Only a panic in fn gets here unfinished.
		if !finished && tx.Rollback() != nil {
			Discard(conn)
		}
	}()
	var ferr error
	own := false // ferr is an error of InTx's own (the setup), to be described
	if setup != "" {
		if _, ferr = tx.ExecContext(ctx, setup); ferr != nil {
			own = true
		}
	}
	if ferr == nil {
		ferr = fn(tx)
	}
	if ferr == nil {
		// database/sql learns of ctx's end a moment after ctx does; until then
		// its Commit would still send the commit.
		ferr = ctx.Err()
	}
	finished = true
	if ferr != nil {
		c := d.Class(ferr)
		lost := c == dialect.LostConnection
		rerr := tx.Rollback()
		if lost || rerr != nil {
			Discard(conn)
		}
		if rerr != nil {
			waitForCleanup(cleanup)
		}
		causes := []error{ferr, rerr, ErrNotRetried}
		label := "store: transaction: "
		if own {
			label = "store: set transaction: "
		}
		switch {
		case errors.Is(rerr, sql.ErrTxDone):
			return false, &attemptError{
				text: label + "the transaction had already ended after an error of class " + c.String() + ", not retried",
				errs: causes,
			}
		case rerr != nil && !lost:
			return false, &attemptError{
				text: label + "the rollback after an error of class " + c.String() +
					" failed, not retried (" + Describe(d.d, "rollback", rerr).Error() + ")",
				errs: causes,
			}
		}
		if own {
			return retryable(c), Describe(d.d, "store: set transaction", ferr)
		}
		return retryable(c), ferr
	}
	if cerr := tx.Commit(); cerr != nil {
		// The discard stays unconditional: go-ora does not mark a session bad
		// after a read reset, so a reused session would hide an unknown commit.
		Discard(conn)
		// A server error that says the transaction was rolled back (a
		// serialization failure at COMMIT, a deferred constraint) is a
		// definite outcome, not an unknown one: the error keeps its class
		// and is retried when the class is retryable.
		if c := d.Class(cerr); definiteAtCommit(c) {
			return retryable(c), Describe(d.d, "store: commit", cerr)
		}
		waitForCleanup(cleanup)
		return false, fmt.Errorf("%w: %w", ErrCommitUnknown, Describe(d.d, "store: commit", cerr))
	}
	return false, nil
}

// waitForCleanup gives pgx time to release locks after discard. On a canceled
// statement asyncClose drains the server response. A synchronous close after
// rollback on an expired transaction context signals only local socket closure.
// Neither path resolves an unknown commit. Discard frees the pool slot first,
// so max_connections needs headroom for backends still shutting down.
//
// Oracle has no completion signal. When the transaction context ends,
// Oracle may still be rolling back the disconnected session when we return.
// An immediate NOWAIT can then see ORA-00054 (transient LockTimeout).
//
// Wait independently of the caller, at most AbortGrace per attempt (up to
// three attempts). A stall leaves the original failure and retry policy intact.
func waitForCleanup(done <-chan struct{}) {
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(abortGrace()):
		slog.Warn("store: PostgreSQL connection cleanup exceeded its grace")
	}
}

// attemptError is InTx's error when an attempt's rollback failed or found the
// transaction already ended: it was not retried. It wraps fn's error (or the
// failed SET TRANSACTION), the rollback's error and ErrNotRetried. DB.Class
// reports the class its classifier finds first in that tree (a server error
// wins over a plain Go error); ErrNotRetried, not the class, says that no
// retry happened. Its text is fixed words plus classes, never error text.
type attemptError struct {
	text string
	errs []error
}

func (e *attemptError) Error() string   { return e.text }
func (e *attemptError) Unwrap() []error { return e.errs }

// Discard closes conn's session instead of returning it to the pool:
// database/sql closes a connection whose Raw callback returns
// driver.ErrBadConn.
//
// database/sql can race here: when ctx ended, its awaitDone goroutine may
// still be rolling back and releasing the connection while Raw grabs it, and
// a double release panics. The panic is recovered; database/sql's own path
// then closes the session (a ctx-end rollback discards it). Only the panic
// value's type is logged: its text is not ours.
func Discard(conn *sql.Conn) {
	defer func() {
		if v := recover(); v != nil {
			slog.Warn("store: discarding a session panicked", "panic_type", fmt.Sprintf("%T", v))
		}
	}()
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
}

// pause waits 10 to 50 ms (random, so two sessions that collided do not
// collide again in step), or until ctx ends.
func pause(ctx context.Context) error {
	n, err := rand.Int(rand.Reader, big.NewInt(41))
	if err != nil {
		n = big.NewInt(20)
	}
	t := time.NewTimer(time.Duration(10+n.Int64()) * time.Millisecond)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
