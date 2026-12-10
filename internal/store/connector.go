package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"time"

	goora "github.com/sijms/go-ora/v2"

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
	// oracle: every connection must be go-ora's; any other type is refused.
	// A go-ora connection is handed out as an oraSession in either mode.
	oracle bool
}

func newSessionConnector(inner driver.Connector, setup string, oracle bool) *sessionConnector {
	return &sessionConnector{inner: inner, setup: setup, oracle: oracle}
}

// errUnknownOracleConn refuses an Oracle connection of a type other than
// go-ora's: it could not be closed socket-first (oraSession).
var errUnknownOracleConn = errors.New("store: the Oracle driver returned a connection of an unknown type")

func (c *sessionConnector) Driver() driver.Driver { return c.inner.Driver() }

type connected struct {
	conn driver.Conn
	err  error
}

// Connect dials under ctx. A driver that does not honor ctx while it waits on
// a stalled server is abandoned when ctx ends; its connection, if one arrives
// later, is closed.
func (c *sessionConnector) Connect(ctx context.Context) (driver.Conn, error) {
	// Every physical connection's whole handshake (dial, TLS, login, session
	// setup) is bounded, not only Open's first ping: the pool dials later
	// under the caller's context, which may have no deadline.
	if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > connectTimeout {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, connectTimeout)
		defer cancel()
	}
	// The sockets Dial makes for this attempt are closed when ctx ends, which
	// unblocks a driver that ignores ctx; disarmed once setup has succeeded.
	// An Oracle session keeps the set after that, for its socket-first Close
	// and for SessionAbort (bound.go).
	sockets := &socketSet{}
	ctx = context.WithValue(ctx, socketSetKey{}, sockets)
	stop := context.AfterFunc(ctx, sockets.closeAll)
	disarmed := false
	defer func() {
		if !disarmed {
			stop()
			sockets.closeAll()
		}
	}()

	done := make(chan connected, 1)
	go func() {
		conn, err := c.inner.Connect(ctx)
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
		if ctx.Err() != nil {
			return nil, fmt.Errorf("connect: %w", ctx.Err())
		}
		return nil, secret.Redact(r.err, c.redact...)
	}
	// A go-ora connection is always handed out as an oraSession, whatever
	// the engine said; for Oracle, any other type is refused.
	oc, isOra := r.conn.(*goora.Connection)
	if c.oracle && !isOra {
		_ = r.conn.Close()
		return nil, errUnknownOracleConn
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
	if isOra {
		return &oraSession{Connection: oc, sockets: sockets}, nil
	}
	return r.conn, nil
}

// NewBoundedConnector wraps inner (whose sockets come from Dial) so every
// connection's handshake is bounded the same way as a store's, with no
// session setup. The test-database admins use it. engine says which driver
// inner is: for Oracle every connection must be go-ora's and is handed out
// as an oraSession (any other type is refused). An unknown or empty engine
// is refused with an error naming it.
func NewBoundedConnector(inner driver.Connector, engine dialect.Engine) (driver.Connector, error) {
	if !engine.Valid() {
		return nil, fmt.Errorf("store: bounded connector: unknown engine %q", engine)
	}
	return newSessionConnector(inner, "", engine == dialect.Oracle), nil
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
// It also records a ctx that ended on any call (statements, prepare, ping,
// begin, and the transaction's Commit and Rollback, which go-ora runs under
// the BeginTx ctx). go-ora answers an ended ctx with a break that the server
// can answer on the session's next call (ORA-01013), so ResetSession then
// returns driver.ErrBadConn and database/sql closes the session instead of
// reusing it. Every other method is go-ora's, promoted.
type oraSession struct {
	*goora.Connection
	sockets  *socketSet
	ctxEnded atomic.Bool
}

// oraClose is go-ora's Close; tests replace it.
var oraClose = (*goora.Connection).Close

// note records ctx's end, once a call under it has returned.
func (s *oraSession) note(ctx context.Context) {
	if ctx.Err() != nil {
		s.ctxEnded.Store(true)
	}
}

// Close closes the raw sockets, then runs go-ora's Close. go-ora's error for
// the transport it then finds closed is expected and dropped; any other
// error is described (code or class only).
//
// Keep the socket-first order: go-ora's Close alone sends a logoff, and a
// clean logoff commits an open transaction on Oracle. Cutting the socket
// first makes the server see a lost session and roll the abandoned
// transaction back, which the applier relies on when it discards a session
// interrupted by its own deadline (errDeadline) with a seed still open.
func (s *oraSession) Close() error {
	s.sockets.closeAll()
	err := oraClose(s.Connection)
	if err == nil || closedTransport(err) {
		return nil
	}
	return describe(ora.Dialect{}, "store: close oracle session", err)
}

// closedTransport reports the error of a write or read on a socket that was
// closed on purpose.
func closedTransport(err error) bool {
	return errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe)
}

func (s *oraSession) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	r, err := s.Connection.ExecContext(ctx, q, args)
	s.note(ctx)
	return r, err
}

func (s *oraSession) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	r, err := s.Connection.QueryContext(ctx, q, args)
	s.note(ctx)
	return r, err
}

func (s *oraSession) Ping(ctx context.Context) error {
	err := s.Connection.Ping(ctx)
	s.note(ctx)
	return err
}

func (s *oraSession) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	st, err := s.Connection.PrepareContext(ctx, q)
	s.note(ctx)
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
	tx, err := s.Connection.BeginTx(ctx, opts)
	s.note(ctx)
	if err != nil {
		return nil, err
	}
	return &oraTx{Tx: tx, ctx: ctx, s: s}, nil
}

// ResetSession refuses a session that saw an ended ctx.
func (s *oraSession) ResetSession(ctx context.Context) error {
	if s.ctxEnded.Load() {
		return driver.ErrBadConn
	}
	return s.Connection.ResetSession(ctx)
}

// oraTx notes the BeginTx ctx after Commit and Rollback.
type oraTx struct {
	driver.Tx
	ctx context.Context //nolint:containedctx // go-ora runs Commit and Rollback under it
	s   *oraSession
}

func (t *oraTx) Commit() error {
	err := t.Tx.Commit()
	t.s.note(t.ctx)
	return err
}

func (t *oraTx) Rollback() error {
	err := t.Tx.Rollback()
	t.s.note(t.ctx)
	return err
}

// oraStmt notes the ctx of a prepared statement's calls.
type oraStmt struct {
	*goora.Stmt
	s *oraSession
}

func (st *oraStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	r, err := st.Stmt.ExecContext(ctx, args)
	st.s.note(ctx)
	return r, err
}

func (st *oraStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	r, err := st.Stmt.QueryContext(ctx, args)
	st.s.note(ctx)
	return r, err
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
