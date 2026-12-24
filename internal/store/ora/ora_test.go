package ora

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sijms/go-ora/v3/types"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

func TestDSN_Options(t *testing.T) {
	u, err := url.Parse(DSN("(DESCRIPTION=(ADDRESS=(PROTOCOL=tcps)(HOST=h)(PORT=1)))", "u", "p", "/w", 10))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	for k, want := range map[string]string{"connection timeout": "10", "server location": "UTC", "wallet": "/w", "ssl": "true"} {
		if got := q.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

type otherConnector struct{}

func (otherConnector) Connect(context.Context) (driver.Conn, error) { return nil, nil }
func (otherConnector) Driver() driver.Driver                        { return nil }

// A dialer is never dropped: a go-ora connector of an unknown type fails closed.
func TestNewConnector_UnknownTypeFailsClosed(t *testing.T) {
	old := newGoOra
	newGoOra = func(string) driver.Connector { return otherConnector{} }
	t.Cleanup(func() { newGoOra = old })
	dial := func(context.Context, string, string) (net.Conn, error) { return nil, nil }
	if c, err := NewConnector("oracle://u:p@h:1/s", dial); err == nil || c != nil {
		t.Fatalf("NewConnector = %v, %v; want an error", c, err)
	}
}

// The server-name match stays on: a wallet connection holds SSL on, the
// wallet directory and SSL VERIFY on, and no input turns SSL VERIFY off.
func TestOraConnector_KeepsServerNameMatch(t *testing.T) {
	for _, in := range []struct{ connect, user, pw, wallet string }{
		{"(DESCRIPTION=(ADDRESS=(PROTOCOL=tcps)(HOST=h.example.test)(PORT=1522)))", "u", "p", "/w"},
		{"(DESCRIPTION=(ADDRESS=(PROTOCOL=tcps)(HOST=h.example.test)(PORT=1522)))", "u", "p&ssl verify=false", "/w&ssl verify=false"},
		{"(DESCRIPTION=)&SSL VERIFY=false", "u", "p", "/w"},
	} {
		u, err := url.Parse(DSN(in.connect, in.user, in.pw, in.wallet, 10))
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		if q.Get("ssl") != "true" || q.Get("wallet") != in.wallet || q.Get("ssl verify") != "true" {
			t.Errorf("%+v: options %v; want ssl, the wallet and ssl verify on", in, q)
		}
		for k, v := range q {
			if strings.EqualFold(k, "ssl verify") && (len(v) != 1 || v[0] != "true") {
				t.Errorf("%+v: %s = %v", in, k, v)
			}
		}
	}
	// Without a wallet TLS is still on, verified against the system roots, so
	// an ADDRESS that names no PROTOCOL defaults to TCPS, never plain TCP.
	u, _ := url.Parse(DSN("(DESCRIPTION=)", "u", "p", "", 10))
	if q := u.Query(); q.Get("ssl") != "true" || q.Get("ssl verify") != "true" || q.Has("wallet") {
		t.Errorf("no wallet: options %v; want ssl and ssl verify on and no wallet", q)
	}
}

// The guard refuses a first write that is not a TLS handshake record, writes
// nothing and closes the socket; once the first write passes, later writes
// pass whatever they hold.
func TestTLSGuard(t *testing.T) {
	read := func(c net.Conn) (<-chan []byte, <-chan error) {
		data, errc := make(chan []byte, 1), make(chan error, 1)
		go func() {
			b, err := io.ReadAll(c)
			data <- b
			errc <- err
		}()
		return data, errc
	}
	for name, first := range map[string][]byte{
		"tns connect":              {0x00, 0x3a, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00},
		"empty":                    {},
		"one byte":                 {0x16},
		"tls 1.0 alert type":       {0x15, 0x03, 0x01},
		"right type wrong version": {0x16, 0x02, 0x01},
	} {
		t.Run("refused/"+name, func(t *testing.T) {
			a, b := net.Pipe()
			data, _ := read(b)
			g := guardConn(a)
			n, err := g.Write(first)
			if !errors.Is(err, ErrNotTLS) || n != 0 {
				t.Fatalf("Write = %d, %v; want 0, ErrNotTLS", n, err)
			}
			if got := <-data; len(got) != 0 {
				t.Fatalf("peer read %x; want nothing", got)
			}
			if _, err := g.Write([]byte{0x16, 0x03, 0x01}); err == nil {
				t.Fatal("a later write on a refused socket succeeded")
			}
		})
	}
	t.Run("passes", func(t *testing.T) {
		a, b := net.Pipe()
		data, _ := read(b)
		g := guardConn(a)
		hello := []byte{0x16, 0x03, 0x01, 0x00, 0x05, 1, 2, 3, 4, 5}
		if _, err := g.Write(hello); err != nil {
			t.Fatalf("ClientHello write: %v", err)
		}
		later := []byte{0x00, 0x01, 0x02}
		if _, err := g.Write(later); err != nil {
			t.Fatalf("later write: %v", err)
		}
		_ = g.Close()
		if got, want := <-data, append(hello, later...); string(got) != string(want) {
			t.Fatalf("peer read %x; want %x", got, want)
		}
	})
}

// The connector's dialer returns guarded sockets: go-ora with SSL off (a DSN
// built by hand, as a redirect to a TCP address behaves) writes a TNS CONNECT
// first. It is refused with ErrNotTLS and the listener reads no byte.
func TestNewConnector_DialerGuardsSockets(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	got := make(chan int, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- -1
			return
		}
		b, _ := io.ReadAll(c)
		got <- len(b)
	}()
	connect := "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=" + ln.Addr().(*net.TCPAddr).IP.String() + ")(PORT=" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port) + "))(CONNECT_DATA=(SERVICE_NAME=x)))"
	q := url.Values{"connStr": {connect}}
	dsn := (&url.URL{Scheme: "oracle", User: url.UserPassword("u", "p"), Host: ":0", Path: "/", RawQuery: q.Encode()}).String()
	if c, err := NewConnector(dsn, nil); err == nil || c != nil {
		t.Fatalf("NewConnector with a nil dial = %v, %v; want a refusal", c, err)
	}
	c, err := NewConnector(dsn, (&net.Dialer{}).DialContext)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, err = c.Connect(ctx)
	cancel()
	if !errors.Is(err, ErrNotTLS) {
		t.Fatalf("Connect err = %v, want ErrNotTLS", err)
	}
	if Classify(err) != dialect.Other {
		t.Fatalf("class = %v, want Other", Classify(err))
	}
	if strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("error names the host: %v", err)
	}
	if n := <-got; n != 0 {
		t.Fatalf("listener read %d bytes; want 0", n)
	}
}

// What the connector's dialer returns is never a *net.TCPConn, which is what
// keeps go-ora's raw-descriptor out-of-band break unreachable.
func TestGuardConn_NotTCPConn(t *testing.T) {
	if _, ok := guardConn(&net.TCPConn{}).(*net.TCPConn); ok {
		t.Error("the guarded connection is a *net.TCPConn")
	}
}

// TestDialect_TextValue: a text is bound as the string itself (no temporary
// LOB); an empty string is NULL, as Oracle stores it. The live proof that a
// long one fits a CLOB is TestText_RoundTrip.
func TestDialect_TextValue(t *testing.T) {
	d := Dialect{}
	long := strings.Repeat("x", 65536)
	if got := d.Text(long); got != long {
		t.Errorf("Text(long) is %T, want the string", got)
	}
	if got := d.Text(""); got != nil {
		t.Errorf("Text(\"\") = %#v, want nil", got)
	}
}

// TestBindTime: every form of a time argument is bound as a time stamp with
// time zone; go-ora v3 would bind a bare time.Time as a DATE. The live proof
// is TestTime_BindRoundTrip.
func TestBindTime(t *testing.T) {
	now := time.Now()
	for name, v := range map[string]any{"time": now, "pointer": &now, "NullTime": sql.NullTime{Time: now, Valid: true}} {
		nv := &driver.NamedValue{Value: v}
		bound := BindTime(nv)
		if _, ok := nv.Value.(*types.Date); !bound || !ok {
			t.Errorf("%s: bound as %T", name, nv.Value)
		}
	}
	for name, v := range map[string]any{"null": sql.NullTime{}, "nil pointer": (*time.Time)(nil), "string": "x", "nil": nil} {
		if BindTime(&driver.NamedValue{Value: v}) {
			t.Errorf("%s: taken for a time", name)
		}
	}
}
