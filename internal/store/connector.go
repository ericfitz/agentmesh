package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	goora "github.com/sijms/go-ora/v3"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
)

// sessionConnector wraps an engine's connector: every new connection runs the
// dialect's session setup (the owner's schema for unqualified names) before
// the pool hands it out, so no query runs on a connection without it.
type sessionConnector struct {
	inner  driver.Connector
	setup  string
	redact []string
	// d is the engine's dialect. For Oracle every connection must be go-ora's;
	// any other type is refused.
	// PostgreSQL needs pgx for the transaction cleanup signal.
	d    dialect.Dialect
	isPG func(driver.Conn) bool // replaced only by the raw socket setup test
	// tlsQuery is the session protocol query (sessionProtocolQuery); only a
	// store test sets another.
	tlsQuery string
	// tlsCheck is checkSessionTLS; unit tests over a fake go-ora session,
	// which cannot answer a query, replace it.
	tlsCheck func(context.Context, driver.QueryerContext, string) error
	logins   *loginGate
}

func newSessionConnector(inner driver.Connector, setup string, engine dialect.Engine) *sessionConnector {
	return &sessionConnector{inner: inner, setup: setup, d: DialectFor(engine), tlsQuery: sessionProtocolQuery, tlsCheck: checkSessionTLS,
		logins: &loginGate{slots: make(chan struct{}, maxLogins)},
		isPG:   func(c driver.Conn) bool { _, ok := c.(*stdlib.Conn); return ok },
	}
}

const (
	// loginRefusedDelay is how long a connector tries no login after a refused
	// one: Oracle's default profile locks the account for a day after 10
	// failures in a row, and any request can need a new connection.
	// shortcut: a fixed delay, so logins resume up to this long after a fix
	// made on the database's side (a restart ends it); make it a setting if
	// that is too slow.
	loginRefusedDelay = 5 * time.Minute
	// maxLogins is how many logins one connector runs at once, so a full
	// pool's first burst cannot fail 10 times before one refusal is seen.
	// shortcut: per connector (the pool, the wake poller) and per replica; lower
	// it if several replicas share an account that locks after few failures.
	// A login that a stalled database never answers holds its slot for up to
	// connectTimeout, so new connections can lag that long after it recovers.
	maxLogins = 2
)

// loginGate holds logins back after the database refused one (#249): until
// loginRefusedDelay has passed every connect fails at once with that refusal.
type loginGate struct {
	slots   chan struct{}
	mu      sync.Mutex
	refused error // the last refusal; nil once a login was accepted
	retryAt time.Time
}

// enter takes a login slot, or returns why no login may be tried. A nil error
// must be followed by leave.
func (g *loginGate) enter(ctx context.Context) error {
	select {
	case g.slots <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("connect: %w", ctx.Err())
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refused != nil && time.Now().Before(g.retryAt) {
		<-g.slots
		return g.refused
	}
	return nil
}

// leave gives the slot back and records what the database answered: a refusal,
// or an accepted login. A login that got no answer changes nothing.
func (g *loginGate) leave(accepted bool, refused error) {
	g.mu.Lock()
	if refused != nil {
		g.refused, g.retryAt = refused, time.Now().Add(loginRefusedDelay)
	} else if accepted {
		g.refused = nil
	}
	g.mu.Unlock()
	<-g.slots
}

// refusedLogin reports whether err is a login the database refused, and logs
// it, naming the class and the server code only (no user, host or driver
// text). Every physical connection logs in here, so no caller has to.
func (c *sessionConnector) refusedLogin(err error) bool {
	class := c.d.Classify(err)
	if class != dialect.LoginRefused {
		return false
	}
	slog.Error("store: database login refused", "class", class.String(), "error", Describe(c.d, "login", err).Error(),
		"next_login_seconds", int(loginRefusedDelay.Seconds()))
	return true
}

// errUnknownOracleConn refuses an Oracle connection of a type other than
// go-ora's: it could not be closed socket-first (oraSession).
var errUnknownOracleConn = errors.New("store: the Oracle driver returned a connection of an unknown type")

var errUnknownPGConn = errors.New("store: the PostgreSQL driver returned a connection of an unknown type")

func (c *sessionConnector) Driver() driver.Driver { return c.inner.Driver() }

func (c *sessionConnector) oracle() bool { return c.d.Engine() == dialect.Oracle }

type connected struct {
	conn driver.Conn
	err  error
}

// Connect logs in, waiting for a login slot and for the answer under ctx. A
// login that has started runs on to the database's answer when ctx ends, so a
// refusal counts even when the caller has left: a client that hangs up early
// cannot hide failed logins from the gate. Its connection is then closed.
func (c *sessionConnector) Connect(ctx context.Context) (driver.Conn, error) {
	// The pool dials under the caller's context, which may have no deadline.
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if err := c.logins.enter(ctx); err != nil {
		return nil, err
	}
	lctx, lcancel := context.WithTimeout(context.WithoutCancel(ctx), connectTimeout)
	done := make(chan connected, 1)
	go func() {
		defer lcancel()
		conn, err := c.login(lctx)
		done <- connected{conn, err}
	}()
	select {
	case r := <-done:
		return r.conn, r.err
	case <-ctx.Done():
		go func() {
			if late := <-done; late.conn != nil {
				_ = late.conn.Close()
			}
		}()
		return nil, fmt.Errorf("connect: %w", ctx.Err())
	}
}

// login makes one physical connection and leaves the login gate. ctx bounds
// the whole handshake (dial, TLS, login, session setup). A driver that does
// not honor ctx while it waits on a stalled server is abandoned when ctx ends;
// its connection, if one arrives later, is closed.
func (c *sessionConnector) login(ctx context.Context) (driver.Conn, error) {
	var accepted bool
	var refused error
	defer func() { c.logins.leave(accepted, refused) }()
	// The sockets Dial makes for this attempt are closed when ctx ends, which
	// unblocks a driver that ignores ctx; disarmed once setup has succeeded.
	// An Oracle session keeps the set after that, for its socket-first Close
	// and for the test-only SessionAbort (dialhook_store.go).
	sockets := &socketSet{}
	ctx = context.WithValue(ctx, socketSetKey{}, sockets)
	stop := context.AfterFunc(ctx, func() { sockets.closeAll() })
	disarmed := false
	defer func() {
		if !disarmed {
			stop()
			sockets.closeAll()
		}
	}()

	done := make(chan connected, 1)
	// go-ora tears a session down from a second goroutine when the context of
	// its connect ends, which races with the connect and can dereference nil
	// (#205). It gets a context that never ends: the socket close above ends
	// the handshake, and Dial still dials under ctx.
	inner := ctx
	if c.oracle() {
		inner = context.WithValue(context.WithoutCancel(ctx), dialContextKey{}, ctx)
	}
	go func() {
		conn, err := c.inner.Connect(inner)
		done <- connected{conn, err}
	}()
	var r connected
	select {
	case r = <-done:
	case <-ctx.Done():
		go func() {
			if late := <-done; late.conn != nil {
				_ = late.conn.Close()
			}
		}()
		return nil, fmt.Errorf("connect: %w", ctx.Err())
	}
	if r.err != nil {
		// The Oracle dial guard (ora.ErrNotTLS) refused a socket whose first
		// write was not a TLS handshake; it names no host.
		if errors.Is(r.err, ora.ErrNotTLS) {
			return nil, ErrConnNotTLS
		}
		if c.refusedLogin(r.err) {
			refused = secret.Redact(r.err, c.redact...)
			return nil, refused
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("connect: %w", ctx.Err())
		}
		return nil, secret.Redact(r.err, c.redact...)
	}
	accepted = true
	// Verify the engine's driver before running any session setup.
	oc, isOra := r.conn.(*goora.Connection)
	if c.oracle() && !isOra {
		_ = r.conn.Close()
		return nil, errUnknownOracleConn
	}
	if !c.oracle() && !c.isPG(r.conn) {
		if isOra {
			sockets.closeAll()
			_ = oraClose(oc)
		} else {
			_ = r.conn.Close()
		}
		return nil, errUnknownPGConn
	}
	// Secondary TLS check: the dial guard (ora.NewConnector) is the primary
	// control, since it refuses a plain socket before any byte is written.
	// This one asks the server, after login, so it trusts the server's
	// answer; it is checked before setup and refuses what the guard could
	// not see.
	if isOra {
		if err := c.tlsCheck(ctx, oc, c.tlsQuery); err != nil {
			// Sockets first, as oraSession.Close does: no logoff reaches a
			// server the session may not have reached over TLS.
			sockets.closeAll()
			_ = oraClose(oc)
			if ctx.Err() != nil {
				return nil, fmt.Errorf("connect: %w", ctx.Err())
			}
			if errors.Is(err, ErrSessionNotTLS) {
				return nil, ErrSessionNotTLS
			}
			return nil, fmt.Errorf("session protocol check: %w", secret.Redact(err, c.redact...))
		}
	}
	if c.setup != "" {
		if err := c.runSetup(ctx, r.conn); err != nil {
			_ = r.conn.Close()
			if ctx.Err() != nil {
				return nil, fmt.Errorf("connect: %w", ctx.Err())
			}
			return nil, err
		}
	}
	// stop reports false when the bound already fired and closed the socket.
	if !stop() {
		_ = r.conn.Close()
		return nil, fmt.Errorf("connect: %w", ctx.Err())
	}
	disarmed = true
	if h := connectedHook.Load(); h != nil {
		(*h)()
	}
	if isOra {
		return &oraSession{Connection: oc, sockets: sockets}, nil
	}
	return r.conn, nil
}

// connectedHook, when set, runs just before Connect hands out a session, after
// the handshake's guard is disarmed. Only the store-tagged test hook
// (SetConnectedHookForTest) sets it.
var connectedHook atomic.Pointer[func()]

// NewBoundedConnector wraps inner (whose sockets come from Dial) so every
// connection's handshake is bounded the same way as a store's, with no
// session setup. The test-database admins use it. engine says which driver
// inner is: for Oracle every connection must be go-ora's and is handed out
// as an oraSession. Postgres requires a pgx stdlib connection. An unknown
// or empty engine is refused with an error naming it.
//
// The test-database admin pools built on it are inside the abort: an Oracle
// connection is an oraSession, so every call under a context that can end is
// armed by oraSession.guard like a runtime pool's (a call under a context
// that never ends is armed by nothing, as anywhere); a Postgres connection
// is bounded by pgx's own deadline watcher.
func NewBoundedConnector(inner driver.Connector, engine dialect.Engine) (driver.Connector, error) {
	if !engine.Valid() {
		return nil, fmt.Errorf("store: bounded connector: unknown engine %q", engine)
	}
	return newSessionConnector(inner, "", engine), nil
}

func (c *sessionConnector) runSetup(ctx context.Context, conn driver.Conn) error {
	if ex, ok := conn.(driver.ExecerContext); ok {
		if _, err := ex.ExecContext(ctx, c.setup, nil); err != nil {
			return fmt.Errorf("session setup: %w", secret.Redact(err, c.redact...))
		}
		return nil
	}
	var stmt driver.Stmt
	var err error
	if pc, ok := conn.(driver.ConnPrepareContext); ok {
		stmt, err = pc.PrepareContext(ctx, c.setup)
	} else {
		stmt, err = conn.Prepare(c.setup)
	}
	if err != nil {
		return fmt.Errorf("session setup: %w", secret.Redact(err, c.redact...))
	}
	defer func() { _ = stmt.Close() }()
	if se, ok := stmt.(driver.StmtExecContext); ok {
		_, err = se.ExecContext(ctx, nil)
	} else {
		err = errors.New("the driver statement does not support ExecContext")
	}
	if err != nil {
		return fmt.Errorf("session setup: %w", secret.Redact(err, c.redact...))
	}
	return nil
}

// oraSession is a go-ora session whose Close first closes the session's raw
// sockets, then runs go-ora's Close. go-ora's Close sends a logoff without a
// rollback, and an Oracle logoff commits an open transaction (seen on the
// ADB): with the socket closed first the logoff never reaches the server,
// which rolls the transaction back when the connection drops (later, on its
// own: locks and the session slot can outlive Close). Every close of an
// Oracle session goes this way, the store's discards and database/sql's own
// closes alike.
//
// It also records a call that failed on a lost connection (noteErr), and a
// ctx that ended on any call (statements, prepare, ping,
// begin, and the transaction's Commit and Rollback, which go-ora runs under
// the BeginTx ctx). go-ora answers an ended ctx with a break that the server
// can answer on the session's next call (ORA-01013), so ResetSession then
// returns driver.ErrBadConn and database/sql closes the session instead of
// reusing it. Every other method is go-ora's, promoted.
type oraSession struct {
	*goora.Connection
	sockets  *socketSet
	ctxEnded atomic.Bool
	lost     atomic.Bool // a call failed with a lost connection
}

// callGuard is the abort armed for one call on an Oracle session. It does
// nothing while the call's context lives. When the context ends and the call
// is still running AbortGrace later, it closes the session's sockets, which
// fails the call; the session then goes to no pool again (ResetSession).
type callGuard struct {
	s        *oraSession
	kind     string // the call's kind, for the abort's log line
	finished chan struct{}
	waited   chan struct{} // closed when wait has returned
	grace    time.Duration
	onGrace  func() // test seam: runs when the grace has passed, before the abort
	stop     func() bool
	once     sync.Once
	fired    atomic.Bool
}

// guard arms the abort for a call under ctx; nil (nothing to arm) when ctx can
// never end. Call end when the call has returned.
func (s *oraSession) guard(ctx context.Context, kind string) *callGuard {
	return s.guardGrace(ctx, kind, abortGrace())
}

// graceOverride, when positive, replaces AbortGrace in guard and
// waitForCleanup; only SetGuardGraceForTest sets it.
var graceOverride atomic.Int64

func abortGrace() time.Duration {
	if d := graceOverride.Load(); d > 0 {
		return time.Duration(d)
	}
	return AbortGrace
}

// guardGrace is guard with the grace given (tests shorten it).
func (s *oraSession) guardGrace(ctx context.Context, kind string, grace time.Duration) *callGuard {
	if ctx.Done() == nil {
		return nil
	}
	g := &callGuard{s: s, kind: kind, grace: grace, finished: make(chan struct{}), waited: make(chan struct{})}
	g.stop = context.AfterFunc(ctx, g.wait)
	return g
}

// wait runs once the context has ended.
func (g *callGuard) wait() {
	defer close(g.waited)
	t := time.NewTimer(g.grace)
	defer t.Stop()
	select {
	case <-g.finished:
	case <-t.C:
		if g.onGrace != nil {
			g.onGrace()
		}
		g.fired.Store(true)
		// The sockets are closed, so the session is dead whatever the call
		// returns next (a fetch can still end with end-of-results and a nil
		// Close): it never goes back to the pool.
		g.s.lost.Store(true)
		if g.s.sockets.closeAll() {
			// One line per abort, so operators can see the churn: the call's
			// kind only, never SQL or error text.
			slog.Warn("store: aborted a call past its grace", "engine", string(dialect.Oracle), "call", g.kind)
		}
	}
}

// end disarms the guard and returns err, or errAborted when the abort fired
// and err is a failure (anything but the end of results). It is safe on a nil
// guard and to call again.
//
// When the call returns just as the grace passes, wait may already have chosen
// the timer (finished and the timer are both ready, and select picks either).
// end then waits for that wait to finish, so the abort's effects (fired, lost,
// the closed sockets) are in place before end returns and before the caller
// checks ResetSession: a session whose close is in flight is never reused.
// stop reports false exactly when wait has been started, and wait takes no
// lock end holds (it waits on a timer and finished, which end has closed, and
// takes the socket set's own mutex), so the wait cannot deadlock.
func (g *callGuard) end(err error) error {
	if g == nil {
		return err
	}
	g.once.Do(func() {
		close(g.finished)
		if !g.stop() {
			<-g.waited
		}
	})
	return g.translate(err)
}

// translate is end's error rule alone: after an abort the driver's error
// (a closed socket, or the context's end) becomes errAborted, so the class is
// a lost connection whatever the driver reported.
func (g *callGuard) translate(err error) error {
	if g != nil && err != nil && !errors.Is(err, io.EOF) && g.fired.Load() {
		return errAborted
	}
	return err
}

// errAborted is the error of a call ended by the abort. It is a net.Error, so
// the dialect classifies it as a lost connection; it wraps no context error,
// which would class as Other.
var errAborted error = abortedError{}

type abortedError struct{}

func (abortedError) Error() string {
	return "store: the session was closed: the database did not answer after the context ended"
}
func (abortedError) Timeout() bool   { return true }
func (abortedError) Temporary() bool { return false }

// oraClose is go-ora's Close; tests replace it.
var oraClose = (*goora.Connection).Close

// note records ctx's end, once a call under it has returned.
func (s *oraSession) note(ctx context.Context) {
	if ctx.Err() != nil {
		s.ctxEnded.Store(true)
	}
}

// noteErr is note, and also records a call's failure on a lost connection:
// go-ora marks a session bad only for some transport errors (not a read on
// a closed or reset socket), so without this a dead session would go back
// to the pool and fail every request after an outage.
func (s *oraSession) noteErr(ctx context.Context, err error) {
	s.note(ctx)
	if err != nil && ora.Classify(err) == dialect.LostConnection {
		s.lost.Store(true)
	}
}

// noteLost records a fetch's or a close's lost connection; io.EOF there
// is the end of results.
func (s *oraSession) noteLost(err error) {
	if err != nil && !errors.Is(err, io.EOF) && ora.Classify(err) == dialect.LostConnection {
		s.lost.Store(true)
	}
}

// Close closes the raw sockets, then runs go-ora's Close. go-ora's error for
// the transport it then finds closed is expected and dropped; any other
// error is described (code or class only).
//
// Keep the socket-first order: go-ora's Close alone sends a logoff, and a
// clean logoff commits an open transaction on Oracle (v3.0.1 too:
// TestSession_CloseRollsBack). Cutting the socket
// first makes the server see a lost session and roll the abandoned
// transaction back, which the applier relies on when it discards a session
// interrupted by its own deadline (errDeadline) with a seed still open.
func (s *oraSession) Close() error {
	s.sockets.closeAll()
	err := oraClose(s.Connection)
	if err == nil || closedTransport(err) {
		return nil
	}
	return Describe(ora.Dialect{}, "store: close oracle session", err)
}

// closedTransport reports the error of a write or read on a socket that was
// closed on purpose.
func closedTransport(err error) bool {
	return errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe)
}

func (s *oraSession) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	g := s.guard(ctx, "exec")
	r, err := s.Connection.ExecContext(ctx, q, args)
	err = g.end(err)
	s.noteErr(ctx, err)
	return r, err
}

// QueryContext keeps the guard armed while its rows are open (oraRows.Close
// disarms it): a fetch that outlasts the ended context is aborted too.
func (s *oraSession) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	g := s.guard(ctx, "query")
	r, err := s.Connection.QueryContext(ctx, q, args)
	if err != nil {
		err = g.end(err)
		s.noteErr(ctx, err)
		return r, err
	}
	s.note(ctx)
	return s.wrapRows(r, g), nil
}

func (s *oraSession) Ping(ctx context.Context) error {
	g := s.guard(ctx, "ping")
	err := g.end(s.Connection.Ping(ctx))
	s.noteErr(ctx, err)
	return err
}

func (s *oraSession) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	g := s.guard(ctx, "prepare")
	st, err := s.Connection.PrepareContext(ctx, q)
	err = g.end(err)
	s.noteErr(ctx, err)
	if err != nil {
		return nil, err
	}
	gs, ok := st.(*goora.Stmt)
	if !ok {
		_ = st.Close()
		return nil, errors.New("store: the Oracle driver returned a statement of an unknown type")
	}
	return &oraStmt{Stmt: gs, s: s}, nil
}

func (s *oraSession) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	g := s.guard(ctx, "begin")
	tx, err := s.Connection.BeginTx(ctx, opts)
	err = g.end(err)
	s.noteErr(ctx, err)
	if err != nil {
		return nil, err
	}
	return &oraTx{Tx: tx, ctx: ctx, s: s}, nil
}

// ResetSession refuses a session that saw an ended ctx or a lost connection.
func (s *oraSession) ResetSession(ctx context.Context) error {
	if s.ctxEnded.Load() || s.lost.Load() {
		return driver.ErrBadConn
	}
	return s.Connection.ResetSession(ctx)
}

// CheckNamedValue binds times as time stamps (ora.BindTime).
func (s *oraSession) CheckNamedValue(nv *driver.NamedValue) error {
	if ora.BindTime(nv) {
		return nil
	}
	return s.Connection.CheckNamedValue(nv)
}

// oraTx notes the BeginTx ctx after Commit and Rollback.
type oraTx struct {
	driver.Tx
	ctx context.Context //nolint:containedctx // go-ora runs Commit and Rollback under it
	s   *oraSession
}

func (t *oraTx) Commit() error {
	g := t.s.guard(t.ctx, "commit")
	err := g.end(t.Tx.Commit())
	t.s.noteErr(t.ctx, err)
	return err
}

func (t *oraTx) Rollback() error {
	g := t.s.guard(t.ctx, "rollback")
	err := g.end(t.Tx.Rollback())
	t.s.noteErr(t.ctx, err)
	return err
}

// oraStmt notes the ctx of a prepared statement's calls.
type oraStmt struct {
	*goora.Stmt
	s *oraSession
}

// CheckNamedValue binds times as time stamps (ora.BindTime).
func (st *oraStmt) CheckNamedValue(nv *driver.NamedValue) error {
	if ora.BindTime(nv) {
		return nil
	}
	return st.Stmt.CheckNamedValue(nv)
}

func (st *oraStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	g := st.s.guard(ctx, "stmt_exec")
	r, err := st.Stmt.ExecContext(ctx, args)
	err = g.end(err)
	st.s.noteErr(ctx, err)
	return r, err
}

func (st *oraStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	g := st.s.guard(ctx, "stmt_query")
	r, err := st.Stmt.QueryContext(ctx, args)
	if err != nil {
		err = g.end(err)
		st.s.noteErr(ctx, err)
		return r, err
	}
	st.s.note(ctx)
	return st.s.wrapRows(r, g), nil
}

var (
	_ driver.Conn               = (*oraSession)(nil)
	_ driver.ConnBeginTx        = (*oraSession)(nil)
	_ driver.ExecerContext      = (*oraSession)(nil)
	_ driver.QueryerContext     = (*oraSession)(nil)
	_ driver.ConnPrepareContext = (*oraSession)(nil)
	_ driver.Pinger             = (*oraSession)(nil)
	_ driver.NamedValueChecker  = (*oraSession)(nil)
	_ driver.SessionResetter    = (*oraSession)(nil)
	_ driver.Stmt               = (*oraStmt)(nil)
	_ driver.StmtExecContext    = (*oraStmt)(nil)
	_ driver.StmtQueryContext   = (*oraStmt)(nil)
	_ driver.NamedValueChecker  = (*oraStmt)(nil)
)

// rowsCore is the part of a driver's rows that can see a lost connection.
type rowsCore interface {
	Next(dest []driver.Value) error
	Close() error
}

// oraRows is go-ora's *DataSet with Next and Close noting a lost
// connection (end of results, io.EOF, is not one). Every other method of
// the DataSet, the ColumnType* ones and NextResultSet included, is promoted
// unchanged.
type oraRows struct {
	*goora.DataSet
	core rowsCore
	s    *oraSession
	g    *callGuard // the query's abort, armed until Close; nil when its context cannot end
}

func (r *oraRows) Next(dest []driver.Value) error {
	err := r.g.translate(r.core.Next(dest))
	r.s.noteLost(err)
	return err
}

func (r *oraRows) Close() error {
	err := r.g.end(r.core.Close())
	r.s.noteLost(err)
	return err
}

// wrapRows wraps go-ora's *DataSet; any other rows type (a ref cursor
// passed back as an argument) is returned unchanged.
func (s *oraSession) wrapRows(rows driver.Rows, g *callGuard) driver.Rows {
	if ds, ok := rows.(*goora.DataSet); ok {
		return &oraRows{DataSet: ds, core: ds, s: s, g: g}
	}
	// Not wrapped, so nothing would disarm the guard: end it now.
	_ = g.end(nil)
	return rows
}
