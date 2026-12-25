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

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
)

// protoQueryer answers every query with one row holding proto, and records
// the query text.
type protoQueryer struct {
	proto any
	err   error
	query string
}

func (q *protoQueryer) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	q.query = query
	if q.err != nil {
		return nil, q.err
	}
	return &oneRow{v: q.proto}, nil
}

type oneRow struct {
	v    any
	done bool
}

func (r *oneRow) Columns() []string { return []string{"P"} }
func (r *oneRow) Close() error      { return nil }
func (r *oneRow) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.v
	return nil
}

func TestCheckSessionTLS(t *testing.T) {
	for _, ok := range []string{"tcps", "TCPS", "Tcps"} {
		q := &protoQueryer{proto: ok}
		if err := checkSessionTLS(context.Background(), q, sessionProtocolQuery); err != nil {
			t.Errorf("%q: err = %v, want nil", ok, err)
		}
		if !strings.Contains(q.query, "SYS_CONTEXT('USERENV','NETWORK_PROTOCOL')") {
			t.Errorf("query = %q", q.query)
		}
	}
	for _, bad := range []any{"tcp", "TCP", "", "beq", "tcps ", "tcp\u017f", nil, 42} {
		err := checkSessionTLS(context.Background(), &protoQueryer{proto: bad}, sessionProtocolQuery)
		if !errors.Is(err, ErrSessionNotTLS) {
			t.Errorf("%v: err = %v, want ErrSessionNotTLS", bad, err)
			continue
		}
		if err.Error() != "store: oracle session is not TLS" {
			t.Errorf("%v: message %q", bad, err.Error())
		}
		if c := ora.Classify(err); c != dialect.Other {
			t.Errorf("%v: class %v, want Other", bad, c)
		}
	}
	// A failed query fails the check.
	if err := checkSessionTLS(context.Background(), &protoQueryer{err: errors.New("boom")}, sessionProtocolQuery); err == nil {
		t.Error("a failed query passed the check")
	}
}

// errConnector is an inner connector whose Connect fails with err.
type errConnector struct{ err error }

func (e errConnector) Connect(context.Context) (driver.Conn, error) { return nil, e.err }
func (errConnector) Driver() driver.Driver                          { return nil }

// The session connector runs the TLS check on every go-ora session, hands the
// session out when it passes, and closes it when it is refused or the check
// fails.
func TestSessionConnector_RunsTLSCheck(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	accepted := make(chan net.Conn, 3)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			accepted <- c
		}
	}()
	closes := 0
	// go-ora's Close must find the socket already closed: its logoff would
	// commit.
	oraClose = func(*goora.Connection) error {
		closes++
		c := <-accepted
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		var b [1]byte
		_, err := c.Read(b[:])
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Error("the socket was still open when go-ora's Close ran")
		}
		return nil
	}
	t.Cleanup(func() { oraClose = (*goora.Connection).Close })
	for name, tc := range map[string]struct {
		check      error
		wantErr    error // errors.Is target; nil: success
		wantClosed int
	}{
		"passes":  {nil, nil, 0},
		"refused": {ErrSessionNotTLS, ErrSessionNotTLS, 1},
		"fails":   {errors.New("query failed"), errors.New("any"), 1},
	} {
		t.Run(name, func(t *testing.T) {
			closes = 0
			calls := 0
			sc := newSessionConnector(goOraFake{ln.Addr().String()}, "", dialect.Oracle)
			sc.tlsCheck = func(_ context.Context, q driver.QueryerContext, query string) error {
				calls++
				if q == nil || query != sessionProtocolQuery {
					t.Errorf("check called with %v, %q", q, query)
				}
				return tc.check
			}
			conn, err := sc.Connect(t.Context())
			if calls != 1 {
				t.Fatalf("the TLS check ran %d times; want 1", calls)
			}
			if tc.check == nil {
				if err != nil {
					t.Fatalf("Connect: %v", err)
				}
				_ = conn.Close()
				return
			}
			if err == nil || conn != nil {
				t.Fatalf("Connect = %v, %v; want a refusal", conn, err)
			}
			if errors.Is(tc.wantErr, ErrSessionNotTLS) && !errors.Is(err, ErrSessionNotTLS) {
				t.Fatalf("err = %v, want ErrSessionNotTLS", err)
			}
			if closes != tc.wantClosed {
				t.Fatalf("session closed %d times; want %d", closes, tc.wantClosed)
			}
		})
	}
}

// A socket the dial guard refused comes out of Connect as ErrConnNotTLS: the
// fixed text, no host, however go-ora wrapped it.
func TestSessionConnector_GuardRefusalIsErrConnNotTLS(t *testing.T) {
	inner := errConnector{fmt.Errorf("dial 10.0.0.1:1522: %w", ora.ErrNotTLS)}
	_, err := newSessionConnector(inner, "", dialect.Oracle).Connect(t.Context())
	if !errors.Is(err, ErrConnNotTLS) {
		t.Fatalf("err = %v, want ErrConnNotTLS", err)
	}
	if got := err.Error(); got != "store: oracle connection is not TLS" || ora.Classify(err) != dialect.Other {
		t.Fatalf("text %q class %v", got, ora.Classify(err))
	}
}
