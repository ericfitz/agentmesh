package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
	"github.com/ericfitz/agentmesh/internal/store/pg"
)

type driverConnector = driver.Connector

// stalledListener accepts connections and never answers; it reports each
// accepted connection so the test can see when the client closes it.
func stalledListener(t *testing.T) (port int, accepted chan net.Conn) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted = make(chan net.Conn, 4)
	var all []net.Conn
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			all = append(all, c)
			select {
			case accepted <- c:
			case <-stop:
			}
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		close(stop)
		<-done // the accept loop has ended: all is complete
		for _, c := range all {
			_ = c.Close()
		}
	})
	return ln.Addr().(*net.TCPAddr).Port, accepted
}

// accept returns the next accepted server conn, failing after a timeout.
func accept(t *testing.T, accepted chan net.Conn) net.Conn {
	t.Helper()
	select {
	case c := <-accepted:
		return c
	case <-time.After(2 * time.Second):
		t.Fatal("the server saw no connection")
		return nil
	}
}

// stacks reports whether any goroutine's stack holds frag.
func stacks(frag string) bool {
	buf := make([]byte, 4<<20)
	n := runtime.Stack(buf, true)
	return strings.Contains(string(buf[:n]), frag)
}

func oraDSN(port int, tls bool) string {
	q := url.Values{}
	proto := "tcp"
	if tls {
		proto = "tcps"
	}
	q.Set("connStr", "(DESCRIPTION=(ADDRESS=(PROTOCOL="+proto+")(HOST=127.0.0.1)(PORT="+strconv.Itoa(port)+"))(CONNECT_DATA=(SERVICE_NAME=x)))")
	if tls {
		q.Set("ssl", "true")
		q.Set("ssl verify", "false")
	}
	u := url.URL{Scheme: "oracle", User: url.UserPassword("u", "p"), Host: ":0", Path: "/", RawQuery: q.Encode()}
	return u.String()
}

// A server that accepts and never answers, in plain TCP and in TLS: Connect,
// with a context that has no deadline, returns within the bound, the client's
// socket is closed (the server reads EOF), and no driver goroutine is left.
func TestConnector_StalledHandshakeClosesSocket(t *testing.T) {
	old := connectTimeout
	connectTimeout = 300 * time.Millisecond
	t.Cleanup(func() { connectTimeout = old })
	cases := map[string]struct {
		inner func(port int) (driverConnector, error)
		frag  string
		tls   bool
	}{
		"oracle plain": {func(p int) (driverConnector, error) { return ora.NewConnector(oraDSN(p, false), Dial) }, "sijms/go-ora", false},
		"oracle tls":   {func(p int) (driverConnector, error) { return ora.NewConnector(oraDSN(p, true), Dial) }, "sijms/go-ora", true},
		"postgres": {func(p int) (driverConnector, error) {
			return pg.NewConnector("host=127.0.0.1 port="+strconv.Itoa(p)+" dbname=x sslmode=disable", "u", "p", time.Minute, Dial)
		}, "jackc/pgx", false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			port, accepted := stalledListener(t)
			inner, err := c.inner(port)
			if err != nil {
				t.Fatal(err)
			}
			sc := newSessionConnector(inner, "SELECT 1", dialect.Postgres)
			done := make(chan error, 1)
			go func() {
				conn, err := sc.Connect(context.Background())
				if conn != nil {
					_ = conn.Close()
				}
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("Connect to a stalled server succeeded")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Connect did not return within the bound plus slack")
			}
			server := accept(t, accepted)
			_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
			buf := make([]byte, 4096)
			if c.tls {
				// The client's first byte is a TLS handshake record (0x16):
				// the stall really is inside the TLS handshake.
				if n, err := server.Read(buf[:1]); n != 1 || buf[0] != 0x16 {
					t.Fatalf("first byte %x (n=%d, %v), want 0x16", buf[0], n, err)
				}
			}
			for {
				_, err := server.Read(buf)
				if errors.Is(err, io.EOF) || isReset(err) {
					break
				}
				if err != nil {
					t.Fatalf("the client's socket was not closed: %v", err)
				}
			}
			deadline := time.Now().Add(2 * time.Second)
			for stacks(c.frag) && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if stacks(c.frag) {
				t.Errorf("a %s goroutine is left after the bound", c.frag)
			}
		})
	}
}

func isReset(err error) bool {
	return err != nil && strings.Contains(err.Error(), "connection reset")
}

// rawConn is a driver conn over a socket from Dial whose Exec reads the
// socket and ignores ctx, as a driver stalled after login does.
type rawConn struct{ c net.Conn }

func (r rawConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (r rawConn) Close() error                        { return r.c.Close() }
func (r rawConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }
func (r rawConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	_, err := r.c.Read(make([]byte, 1))
	return nil, err
}

type rawConnector struct{ addr string }

func (r rawConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := Dial(ctx, "tcp", r.addr)
	if err != nil {
		return nil, err
	}
	return rawConn{c}, nil
}
func (rawConnector) Driver() driver.Driver { return nil }

// A session setup that stalls after login is ended by the bound too; and a
// connection that finished setup keeps its socket when its context ends later.
func TestConnector_StalledSetupClosesSocket(t *testing.T) {
	old := connectTimeout
	connectTimeout = 300 * time.Millisecond
	t.Cleanup(func() { connectTimeout = old })
	port, accepted := stalledListener(t)
	sc := newSessionConnector(rawConnector{"127.0.0.1:" + strconv.Itoa(port)}, "SET x", dialect.Postgres)
	sc.isPG = func(c driver.Conn) bool { _, ok := c.(rawConn); return ok }
	start := time.Now()
	if _, err := sc.Connect(context.Background()); err == nil {
		t.Fatal("a stalled setup succeeded")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Connect took %v", d)
	}
	server := accept(t, accepted)
	_ = server.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := server.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !isReset(err) {
		t.Fatalf("the socket was not closed: %v", err)
	}

	ok := newSessionConnector(rawConnector{"127.0.0.1:" + strconv.Itoa(port)}, "", dialect.Postgres)
	ok.isPG = func(c driver.Conn) bool { _, ok := c.(rawConn); return ok }
	ctx, cancel := context.WithCancel(context.Background())
	conn, err := ok.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	cancel()
	server = accept(t, accepted)
	_ = server.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	if _, err := server.Read(make([]byte, 1)); err == nil || errors.Is(err, io.EOF) || isReset(err) {
		t.Fatalf("a set-up connection was closed by a later cancel: %v", err)
	}
}

// Dial never returns (nil, nil): a dial into an attempt whose sockets were
// already closed, while its context is still live, gets net.ErrClosed.
func TestDial_ClosedSetNeverNilNil(t *testing.T) {
	port, _ := stalledListener(t)
	set := &socketSet{}
	set.closeAll()
	ctx := context.WithValue(context.Background(), socketSetKey{}, set)
	c, err := Dial(ctx, "tcp", "127.0.0.1:"+strconv.Itoa(port))
	if c != nil || !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Dial = %v, %v; want nil, net.ErrClosed", c, err)
	}
}
