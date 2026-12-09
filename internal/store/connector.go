package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	"github.com/ericfitz/agentmesh/internal/secret"
)

// sessionConnector wraps an engine's connector: every new connection runs the
// dialect's session setup (the owner's schema for unqualified names) before
// the pool hands it out, so no query runs on a connection without it.
type sessionConnector struct {
	inner  driver.Connector
	setup  string
	redact []string
}

func newSessionConnector(inner driver.Connector, setup string) *sessionConnector {
	return &sessionConnector{inner: inner, setup: setup}
}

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
	return r.conn, nil
}

// NewBoundedConnector wraps inner (whose sockets come from Dial) so every
// connection's handshake is bounded the same way as a store's, with no
// session setup. The test-database admins use it.
func NewBoundedConnector(inner driver.Connector) driver.Connector {
	return newSessionConnector(inner, "")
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
