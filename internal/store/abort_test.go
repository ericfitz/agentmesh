package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	goora "github.com/sijms/go-ora/v3"
	"github.com/sijms/go-ora/v3/network"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// goOraFake is an inner connector whose Connect dials addr through Dial (so
// the socket is the attempt's) and returns a go-ora connection that never
// logged in: its own Close sends nothing and closes no socket.
type goOraFake struct{ addr string }

func (f goOraFake) Connect(ctx context.Context) (driver.Conn, error) {
	if _, err := Dial(ctx, "tcp", f.addr); err != nil {
		return nil, err
	}
	return goora.NewConnection("oracle://u:p@127.0.0.1:1/s", nil)
}

func (goOraFake) Driver() driver.Driver { return nil }

// TestConnector_OracleCloseAbortsSocket: closing an Oracle session closes its
// raw socket before go-ora's Close, so go-ora's logoff (which commits an open
// transaction) never reaches the server.
func TestConnector_OracleCloseAbortsSocket(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			accepted <- c
		}
	}()
	// go-ora's Close needs a logged-in connection; record the order instead.
	var socketOpenAtClose bool
	server := make(chan net.Conn, 1)
	oraClose = func(*goora.Connection) error {
		c := <-accepted
		server <- c
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		var b [1]byte
		_, err := c.Read(b[:])
		var ne net.Error
		socketOpenAtClose = errors.As(err, &ne) && ne.Timeout()
		return nil
	}
	t.Cleanup(func() { oraClose = (*goora.Connection).Close })
	sc := newSessionConnector(goOraFake{ln.Addr().String()}, "", dialect.Oracle)
	// The fake session cannot answer the TLS check's query.
	sc.tlsCheck = func(context.Context, driver.QueryerContext, string) error { return nil }
	conn, err := sc.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := conn.(driver.ConnBeginTx); !ok {
		t.Error("the Oracle session lost go-ora's ConnBeginTx")
	}
	if _, ok := conn.(driver.ExecerContext); !ok {
		t.Error("the Oracle session lost go-ora's ExecerContext")
	}
	_ = conn.Close()
	defer func() { _ = (<-server).Close() }()
	if socketOpenAtClose {
		t.Fatal("the socket was still open when go-ora's Close ran: its logoff could reach the server")
	}
}

// otherConn is a driver connection that is not go-ora's.
type otherConn struct{ closed *bool }

func (c otherConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not used") }
func (c otherConn) Close() error                        { *c.closed = true; return nil }
func (c otherConn) Begin() (driver.Tx, error)           { return nil, errors.New("not used") }

type otherConnector struct{ closed *bool }

func (c otherConnector) Connect(context.Context) (driver.Conn, error) { return otherConn(c), nil }
func (otherConnector) Driver() driver.Driver                          { return nil }

// TestConnector_OracleRefusesUnknownConn: an Oracle connector hands out only
// oraSessions; a connection of another type is closed and refused.
func TestConnector_OracleRefusesUnknownConn(t *testing.T) {
	closed := false
	conn, err := newSessionConnector(otherConnector{&closed}, "", dialect.Oracle).Connect(t.Context())
	if !errors.Is(err, errUnknownOracleConn) || conn != nil || !closed {
		t.Fatalf("conn %v, err %v, closed %v: want the refusal and the connection closed", conn, err, closed)
	}
	// Postgres must reject a connection without the pgx cleanup signal.
	closed = false
	if conn, err := newSessionConnector(otherConnector{&closed}, "", dialect.Postgres).Connect(t.Context()); !errors.Is(err, errUnknownPGConn) || conn != nil || !closed {
		t.Fatalf("Postgres: err=%v closed=%v", err, closed)
	}
}

// forwarding is a connector that hands on another connector's connections:
// its type says nothing about the driver.
type forwarding struct{ inner driver.Connector }

func (f forwarding) Connect(ctx context.Context) (driver.Conn, error) { return f.inner.Connect(ctx) }
func (forwarding) Driver() driver.Driver                              { return nil }

// TestConnector_EngineIsExplicit: NewBoundedConnector's mode comes from the
// engine it is given. A go-ora connection is refused in Postgres mode.
func TestConnector_EngineIsExplicit(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
		}
	}()
	t.Cleanup(func() { oraClose = (*goora.Connection).Close })
	oraClose = func(*goora.Connection) error { return nil }
	for _, e := range []dialect.Engine{dialect.Oracle, dialect.Postgres} {
		bc, err := NewBoundedConnector(forwarding{goOraFake{ln.Addr().String()}}, e)
		if err != nil {
			t.Fatalf("%s: %v", e, err)
		}
		sc, ok := bc.(*sessionConnector)
		if !ok || sc.oracle() != (e == dialect.Oracle) {
			t.Fatalf("%s: the connector's Oracle mode is not the engine's", e)
		}
		// The fake session cannot answer the TLS check's query.
		sc.tlsCheck = func(context.Context, driver.QueryerContext, string) error { return nil }
		conn, err := sc.Connect(t.Context())
		if e == dialect.Postgres {
			if !errors.Is(err, errUnknownPGConn) || conn != nil {
				t.Fatalf("Postgres accepted go-ora or returned the wrong error: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", e, err)
		}
		if _, ok := conn.(*oraSession); !ok {
			t.Errorf("%s: a go-ora connection was handed out as %T, not an oraSession", e, conn)
		}
		_ = conn.Close()
	}
	closed := false
	bc, err := NewBoundedConnector(forwarding{otherConnector{&closed}}, dialect.Oracle)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bc.Connect(t.Context()); !errors.Is(err, errUnknownOracleConn) || !closed {
		t.Errorf("Oracle with another connection type: %v, closed %v; want the refusal", err, closed)
	}
}

// fakeTx is a driver transaction.
type fakeTx struct{}

func (fakeTx) Commit() error   { return nil }
func (fakeTx) Rollback() error { return nil }

// TestOraSession_EndedCtxNeverReused: once any call (here a Rollback under
// its BeginTx ctx) has returned under an ended ctx, ResetSession refuses the
// session; before that it passes.
func TestOraSession_EndedCtxNeverReused(t *testing.T) {
	c, err := goora.NewConnection("oracle://u:p@127.0.0.1:1/s", nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &oraSession{Connection: c, sockets: &socketSet{}}
	if err := s.ResetSession(t.Context()); err != nil {
		t.Fatalf("a fresh session: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	tx := &oraTx{Tx: fakeTx{}, ctx: ctx, s: s}
	cancel()
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetSession(t.Context()); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("after a rollback under an ended ctx: %v, want driver.ErrBadConn", err)
	}
}

// TestOraSession_CloseNormalizesClosedTransport: go-ora's error for the
// transport Close finds closed is dropped; any other error is described by
// code or class, never its text.
func TestOraSession_CloseNormalizesClosedTransport(t *testing.T) {
	c, err := goora.NewConnection("oracle://u:p@127.0.0.1:1/s", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { oraClose = (*goora.Connection).Close })
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"closed socket", fmt.Errorf("write tcp h.example.test:1522: %w", net.ErrClosed), ""},
		{"eof", fmt.Errorf("read: %w", io.EOF), ""},
		{"server error", network.NewOracleError(3113), "ORA-03113"},
		{"other", errors.New("secret h.example.test text"), "store: close oracle session"},
	} {
		oraClose = func(*goora.Connection) error { return tc.err }
		s := &oraSession{Connection: c, sockets: &socketSet{}}
		err := s.Close()
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v, want nil", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "example.test")):
			t.Errorf("%s: %v, want a described error naming %s and no host", tc.name, err, tc.want)
		}
	}
}

// An unknown or empty engine is refused, naming the value.
func TestBoundedConnector_RefusesUnknownEngine(t *testing.T) {
	for _, e := range []dialect.Engine{"", "mysql", "Oracle"} {
		bc, err := NewBoundedConnector(forwarding{otherConnector{new(bool)}}, e)
		if err == nil || bc != nil || !strings.Contains(err.Error(), fmt.Sprintf("%q", string(e))) {
			t.Errorf("engine %q: %v, %v; want a refusal naming it", e, bc, err)
		}
	}
}
