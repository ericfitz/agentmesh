package store

import (
	"database/sql/driver"
	"fmt"
	"net/url"

	"context"
	"errors"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sijms/go-ora/v3/network"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

func TestValidOwner(t *testing.T) {
	good := []string{"a", "agentmesh_owner", "a" + strings.Repeat("b", 29)}
	bad := []string{"", "A", "1a", "a-b", "a b", `a"b`, "a;b", "a,b", "a" + strings.Repeat("b", 30)}
	for _, n := range good {
		if !ValidOwner(n) {
			t.Errorf("ValidOwner(%q) = false", n)
		}
	}
	for _, n := range bad {
		if ValidOwner(n) {
			t.Errorf("ValidOwner(%q) = true", n)
		}
	}
}

// listen starts a listener that accepts connections and never answers.
func listen(t *testing.T) (net.Listener, chan net.Conn) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	conns := make(chan net.Conn, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns <- c
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		close(conns)
		for c := range conns {
			_ = c.Close()
		}
	})
	return ln, conns
}

func TestOpen_RefusesBadOwner(t *testing.T) {
	ln, conns := listen(t)
	port := ln.Addr().(*net.TCPAddr).Port
	for _, engine := range []dialect.Engine{dialect.Postgres, dialect.Oracle} {
		cfg := testConfig(engine, port)
		cfg.Owner = `a"; drop`
		_, err := Open(context.Background(), cfg)
		if err == nil || !strings.Contains(err.Error(), "db_owner") {
			t.Errorf("%s: Open with a bad owner: err = %v, want one naming db_owner", engine, err)
		}
	}
	select {
	case <-conns:
		t.Error("Open dialed with a bad owner")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestOpen_RefusesBadConfig(t *testing.T) {
	cases := map[string]func(*Config){
		"db_engine":             func(c *Config) { c.Engine = "mysql" },
		"db_max_open_conns":     func(c *Config) { c.MaxOpenConns = 0 },
		"db_max_idle_conns":     func(c *Config) { c.MaxIdleConns = 0 },
		"db_user":               func(c *Config) { c.User = "" },
		"db_password":           func(c *Config) { c.Password = secret.String{} },
		"db_connect":            func(c *Config) { c.Connect = "" },
		"db_conn_max_lifetime":  func(c *Config) { c.ConnMaxLifetime = -time.Second },
		"db_conn_max_idle_time": func(c *Config) { c.ConnMaxIdleTime = -time.Second },
	}
	for name, mutate := range cases {
		cfg := testConfig(dialect.Postgres, 1)
		mutate(&cfg)
		_, err := Open(context.Background(), cfg)
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v, want one naming it", name, err)
		}
	}
}

// The Oracle address is TCPS: the dial guard refuses a socket whose first
// write is not a TLS handshake, so a plain-TCP address no longer stalls.
func testConfig(engine dialect.Engine, port int) Config {
	cfg := Config{
		Engine:       engine,
		User:         "u",
		Owner:        "o",
		Password:     secret.New("SENTINEL-pw-7f3a"),
		MaxOpenConns: 2,
		MaxIdleConns: 2,
	}
	switch engine {
	case dialect.Postgres:
		cfg.Connect = "host=127.0.0.1 port=" + strconv.Itoa(port) + " dbname=x sslmode=disable"
	case dialect.Oracle:
		cfg.Connect = "(DESCRIPTION=(ADDRESS=(PROTOCOL=tcps)(HOST=127.0.0.1)(PORT=" + strconv.Itoa(port) + "))(CONNECT_DATA=(SERVICE_NAME=x)))"
	}
	return cfg
}

// dialing reports whether a goroutine is still inside the connector's dial.
func dialing() bool {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	return strings.Contains(string(buf[:n]), "store.(*sessionConnector).Connect.func1")
}

func TestOpen_StalledDialTimesOut(t *testing.T) {
	old := connectTimeout
	connectTimeout = 200 * time.Millisecond
	t.Cleanup(func() { connectTimeout = old })
	ln, _ := listen(t)
	port := ln.Addr().(*net.TCPAddr).Port
	for _, engine := range []dialect.Engine{dialect.Postgres, dialect.Oracle} {
		t.Run(string(engine), func(t *testing.T) {
			cfg := testConfig(engine, port)
			start := time.Now()
			db, err := Open(context.Background(), cfg)
			elapsed := time.Since(start)
			if err == nil {
				_ = db.Close()
				t.Fatal("Open against a stalled listener succeeded")
			}
			if elapsed > 2*time.Second {
				t.Errorf("Open took %s, want under 2s", elapsed)
			}
			msg := err.Error()
			if !strings.Contains(msg, "store") || !strings.Contains(msg, string(engine)) {
				t.Errorf("error does not name the store and engine")
			}
			if strings.Contains(msg, cfg.Connect) || strings.Contains(msg, cfg.Password.Reveal()) {
				t.Errorf("error holds the connect string or the password")
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("error is not a deadline: %v", err)
			}
			// The inner dial must end too: no goroutine is left in the
			// driver's connect once the deadline and some slack have passed.
			deadline := time.Now().Add(3 * time.Second)
			for dialing() && time.Now().Before(deadline) {
				time.Sleep(50 * time.Millisecond)
			}
			if dialing() {
				t.Errorf("the driver's dial is still running after the deadline")
			}
		})
	}
}

// failingConnector fails every dial with err.
type failingConnector struct{ err error }

func (f failingConnector) Connect(context.Context) (driver.Conn, error) { return nil, f.err }
func (f failingConnector) Driver() driver.Driver                        { return nil }

func TestOpen_ErrorsCarryCodeNotText(t *testing.T) {
	cfg := testConfig(dialect.Oracle, 1)
	pw := cfg.Password.Reveal()
	dsn := "oracle://u:" + pw + "@:0/?connStr=x"
	cases := map[string]struct {
		err  error
		want string
	}{
		"postgres": {&pgconn.PgError{Code: "28P01", Message: "failed for " + dsn}, "SQLSTATE 28P01"},
		"oracle":   {&network.OracleError{ErrCode: 1017, ErrMsg: "ORA-01017: " + dsn}, "ORA-01017"},
		"other":    {fmt.Errorf("dial %s (%s, %s)", dsn, url.QueryEscape(pw), cfg.Connect), "store: open oracle store: Other"},
	}
	for name, c := range cases {
		_, err := openWith(context.Background(), cfg, failingConnector{c.err}, []string{dsn}, sessionProtocolQuery)
		if err == nil {
			t.Fatalf("%s: Open succeeded", name)
		}
		msg := err.Error()
		if !strings.Contains(msg, c.want) {
			t.Errorf("%s: error lacks %q", name, c.want)
		}
		for _, v := range []string{pw, url.QueryEscape(pw), "oracle://u:", cfg.Connect, "failed for", "dial "} {
			if strings.Contains(msg, v) {
				t.Errorf("%s: error holds %q", name, v)
			}
		}
	}
}

// stallingConnector never answers: it waits for its context to end.
type stallingConnector struct{}

func (stallingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (stallingConnector) Driver() driver.Driver { return nil }

// Every physical connection's handshake is bounded, not only Open's ping: a
// caller whose context has no deadline still gets an answer within the bound.
func TestConnector_EachConnectBounded(t *testing.T) {
	old := connectTimeout
	connectTimeout = 200 * time.Millisecond
	t.Cleanup(func() { connectTimeout = old })
	c := newSessionConnector(stallingConnector{}, "SET x", dialect.Postgres)
	done := make(chan error, 1)
	go func() {
		_, err := c.Connect(context.Background())
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v, want a deadline", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Connect with a context lacking a deadline did not return within 2 s")
	}
	deadline := time.Now().Add(2 * time.Second)
	for stalled() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if stalled() {
		t.Error("the inner connect is still running")
	}
}

func stalled() bool {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	return strings.Contains(string(buf[:n]), "stallingConnector.Connect")
}

// TestOpen_OracleCanceledMidConnect: a context that ends while go-ora is
// connecting ends the wait; the login itself runs on to the server's answer or
// connectTimeout. go-ora never sees that context: on its end it tears the session down from a second goroutine,
// which races with the connect (run with -race) and can dereference nil.
func TestOpen_OracleCanceledMidConnect(t *testing.T) {
	ln, conns := listen(t)
	port := ln.Addr().(*net.TCPAddr).Port
	for range 20 {
		ctx, cancel := context.WithCancel(context.Background())
		accepted := make(chan net.Conn, 1)
		go func() {
			c := <-conns
			cancel()
			accepted <- c
		}()
		db, err := Open(ctx, testConfig(dialect.Oracle, port))
		if err == nil {
			_ = db.Close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Open = %v, want context.Canceled", err)
		}
		_ = (<-accepted).Close()
		for deadline := time.Now().Add(2 * time.Second); dialing() && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		if dialing() {
			t.Fatal("the dial is still running")
		}
	}
}

// TestDial_UsesConnectContext: the dial is bounded by the connect's own
// context, not by the unending one the Oracle driver is given.
func TestDial_UsesConnectContext(t *testing.T) {
	ln, _ := listen(t)
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	c, err := Dial(context.WithValue(context.Background(), dialContextKey{}, ended), "tcp", ln.Addr().String())
	if c != nil {
		_ = c.Close()
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Dial = %v, want context.Canceled", err)
	}
}

// scriptedConnector counts its connects and answers each with next.
type scriptedConnector struct {
	calls atomic.Int32
	next  func() error
}

func (s *scriptedConnector) Connect(context.Context) (driver.Conn, error) {
	s.calls.Add(1)
	if err := s.next(); err != nil {
		return nil, err
	}
	return otherConn{new(bool)}, nil
}
func (*scriptedConnector) Driver() driver.Driver { return nil }

// TestConnector_RefusedLoginHoldsLogins: after a refused login no connect
// tries another until the delay has passed, and then maxLogins at most, so
// traffic cannot lock the account at once (#249).
func TestConnector_RefusedLoginHoldsLogins(t *testing.T) {
	// A new error each time, as the drivers do: go-ora's fills its text in on
	// first use.
	for engine, refusal := range map[dialect.Engine]func() error{
		dialect.Postgres: func() error { return &pgconn.PgError{Code: "28P01"} },
		dialect.Oracle:   func() error { return network.NewOracleError(1017) },
	} {
		t.Run(string(engine), func(t *testing.T) {
			d := DialectFor(engine)
			inner := &scriptedConnector{next: func() error { time.Sleep(10 * time.Millisecond); return refusal() }}
			c := newSessionConnector(inner, "", engine)
			burst := func() {
				var wg sync.WaitGroup
				for range 30 {
					wg.Go(func() {
						if _, err := c.Connect(t.Context()); d.Classify(err) != dialect.LoginRefused {
							t.Errorf("connect: %v, want a refused login", err)
						}
					})
				}
				wg.Wait()
			}
			delayOver := func() {
				c.logins.mu.Lock()
				c.logins.retryAt = time.Now()
				c.logins.mu.Unlock()
			}
			burst()
			if n := inner.calls.Load(); n > maxLogins {
				t.Fatalf("%d logins in the first burst, want at most %d", n, maxLogins)
			}
			inner.calls.Store(0)
			burst()
			if n := inner.calls.Load(); n != 0 {
				t.Fatalf("%d logins during the delay, want none", n)
			}
			delayOver()
			burst()
			if n := inner.calls.Load(); n == 0 || n > maxLogins {
				t.Fatalf("%d logins after the delay, want 1 to %d", n, maxLogins)
			}

			// Callers that leave mid-login hide no refusal.
			delayOver()
			inner.calls.Store(0)
			for range 20 {
				ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
				_, _ = c.Connect(ctx)
				cancel()
			}
			time.Sleep(50 * time.Millisecond)
			burst()
			if n := inner.calls.Load(); n > maxLogins {
				t.Fatalf("%d logins by callers that left, want at most %d", n, maxLogins)
			}

			// A login the network failed starts no new delay, and an accepted one
			// ends it (the fake session is refused later, for its type).
			delayOver()
			inner.calls.Store(0)
			inner.next = func() error { return net.ErrClosed }
			_, _ = c.Connect(t.Context())
			inner.next = func() error { return nil }
			for range 2 {
				if _, err := c.Connect(t.Context()); d.Classify(err) == dialect.LoginRefused {
					t.Fatalf("connect after an accepted login: %v", err)
				}
			}
			if n := inner.calls.Load(); n != 3 {
				t.Fatalf("%d logins, want 3", n)
			}
		})
	}
}
