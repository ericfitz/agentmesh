package ora

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"testing"
	"time"

	goora "github.com/sijms/go-ora/v3"
	"github.com/sijms/go-ora/v3/configurations"
	"github.com/sijms/go-ora/v3/network"
	"github.com/sijms/go-ora/v3/trace"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

type row struct {
	name string
	err  error
	want dialect.Class
}

func oraErr(code int) error { return fmt.Errorf("op: %w", network.NewOracleError(code)) }

func check(t *testing.T, rows []row) {
	t.Helper()
	for _, r := range rows {
		if got := Classify(r.err); got != r.want {
			t.Errorf("%s: Classify = %v, want %v", r.name, got, r.want)
		}
		if got := (Dialect{}).Classify(r.err); got != r.want {
			t.Errorf("%s: Dialect.Classify = %v, want %v", r.name, got, r.want)
		}
	}
}

func TestClassify_Codes(t *testing.T) {
	check(t, []row{
		{"ORA-00001", oraErr(1), dialect.UniqueViolation},
		{"ORA-30006", oraErr(30006), dialect.LockTimeout},
		{"ORA-00054", oraErr(54), dialect.LockTimeout},
		{"ORA-08177", oraErr(8177), dialect.Serialization},
		{"ORA-00060", oraErr(60), dialect.Deadlock},
		{"ORA-00028", oraErr(28), dialect.LostConnection},
		{"ORA-01012", oraErr(1012), dialect.LostConnection},
		{"ORA-03113", oraErr(3113), dialect.LostConnection},
		{"ORA-03114", oraErr(3114), dialect.LostConnection},
		{"ORA-12537", oraErr(12537), dialect.LostConnection},
		{"ORA-01033", oraErr(1033), dialect.LostConnection},
		{"ORA-01034", oraErr(1034), dialect.LostConnection},
		{"ORA-01089", oraErr(1089), dialect.LostConnection},
		{"ORA-02396", oraErr(2396), dialect.LostConnection},
		{"ORA-03135", oraErr(3135), dialect.LostConnection},
		{"ORA-12528", oraErr(12528), dialect.LostConnection},
		{"ORA-25408", oraErr(25408), dialect.LostConnection},
		{"ORA-01090", oraErr(1090), dialect.LostConnection},
		{"ORA-01092", oraErr(1092), dialect.LostConnection},
		{"ORA-02399", oraErr(2399), dialect.LostConnection},
		{"ORA-12514", oraErr(12514), dialect.LostConnection},
		{"ORA-12541", oraErr(12541), dialect.LostConnection},
		{"ORA-12564", oraErr(12564), dialect.LostConnection},
		{"ORA-00603", oraErr(603), dialect.LostConnection},
		{"ORA-01035", oraErr(1035), dialect.LostConnection},
		{"ORA-01109", oraErr(1109), dialect.LostConnection},
		{"ORA-02392", oraErr(2392), dialect.LostConnection},
		{"ORA-12505", oraErr(12505), dialect.LostConnection},
		{"ORA-12506", oraErr(12506), dialect.LostConnection},
		{"ORA-12521", oraErr(12521), dialect.LostConnection},
		{"ORA-12523", oraErr(12523), dialect.LostConnection},
		{"ORA-12526", oraErr(12526), dialect.LostConnection},
		{"ORA-12527", oraErr(12527), dialect.LostConnection},
		{"ORA-12547", oraErr(12547), dialect.LostConnection},
		{"ORA-12570", oraErr(12570), dialect.LostConnection},
		{"ORA-12571", oraErr(12571), dialect.LostConnection},
		{"ORA-01014", oraErr(1014), dialect.LostConnection},
		{"ORA-12500", oraErr(12500), dialect.LostConnection},
		{"ORA-12525", oraErr(12525), dialect.LostConnection},
		{"ORA-12529", oraErr(12529), dialect.LostConnection},
		{"ORA-16456", oraErr(16456), dialect.LostConnection},
		{"ORA-01555", oraErr(1555), dialect.Serialization},
		{"go-ora ErrConnReset (break after a cancel)", fmt.Errorf("op: %w", network.ErrConnReset), dialect.Other},
		{"ORA-01400", oraErr(1400), dialect.Constraint},
		{"ORA-02291", oraErr(2291), dialect.Constraint},
		{"ORA-02292", oraErr(2292), dialect.Constraint},
		{"ORA-12899", oraErr(12899), dialect.Constraint},
		{"ORA-02290", oraErr(2290), dialect.Constraint},
		{"ORA-02091 a deferred constraint at commit", oraErr(2091), dialect.Constraint},
		{"ORA-01407 cannot update to NULL", oraErr(1407), dialect.Constraint},
		{"ORA-01438 value larger than precision", oraErr(1438), dialect.Constraint},
		{"ORA-01013 a cancel the caller asked for", oraErr(1013), dialect.Other},
		{"ORA-01031", oraErr(1031), dialect.Privilege},
		{"ORA-00942", oraErr(942), dialect.Privilege},
		{"ORA-41900", oraErr(41900), dialect.Privilege},
		{"ORA-01005", oraErr(1005), dialect.LoginRefused},
		{"ORA-01017", oraErr(1017), dialect.LoginRefused},
		{"ORA-01045", oraErr(1045), dialect.LoginRefused},
		{"ORA-28000 account locked", oraErr(28000), dialect.LoginRefused},
		{"ORA-28001 password expired", oraErr(28001), dialect.LoginRefused},
		{"ORA-28002 password expiring", oraErr(28002), dialect.LoginRefused},
		{"unlisted code", oraErr(904), dialect.Other},
		{"driver.ErrBadConn", fmt.Errorf("op: %w", driver.ErrBadConn), dialect.LostConnection},
		{"io.EOF", fmt.Errorf("op: %w", io.EOF), dialect.LostConnection},
		{"io.ErrUnexpectedEOF", fmt.Errorf("op: %w", io.ErrUnexpectedEOF), dialect.LostConnection},
		{"net.Error", fmt.Errorf("op: %w", &net.OpError{Op: "read", Err: errors.New("reset")}), dialect.LostConnection},
		{"context deadline", fmt.Errorf("op: %w", context.DeadlineExceeded), dialect.Other},
		{"plain error", errors.New("x"), dialect.Other},
		{"nil", nil, dialect.Other},
	})
	t.Run("session_limit", func(t *testing.T) {
		check(t, []row{
			{"ORA-00018", oraErr(18), dialect.SessionLimit},
			{"ORA-00020", oraErr(20), dialect.SessionLimit},
			{"ORA-12516", oraErr(12516), dialect.SessionLimit},
			{"ORA-12520", oraErr(12520), dialect.SessionLimit},
			{"ORA-02391", oraErr(2391), dialect.SessionLimit},
			{"ORA-12518", oraErr(12518), dialect.SessionLimit},
			{"ORA-12519", oraErr(12519), dialect.SessionLimit},
			{"ORA-12531", oraErr(12531), dialect.SessionLimit},
			{"ORA-12540", oraErr(12540), dialect.SessionLimit},
			{"ORA-12549", oraErr(12549), dialect.SessionLimit},
		})
	})
}

// TestClassify_TextIndex: a text search wraps a cancel and a snapshot too old
// in ORA-29902 or ORA-29903.
func TestClassify_TextIndex(t *testing.T) {
	wrapped := func(inner string) error {
		return fmt.Errorf("op: %w", &network.OracleError{ErrCode: 29902, ErrMsg: "ORA-29902: error in executing ODCIIndexStart() routine\n" + inner})
	}
	cancel := wrapped("ORA-01013: user requested cancel of current operation")
	old := wrapped("ORA-01555: snapshot too old: rollback segment number 7 with name \"_SYSSMU7$\" too small")
	fetch := &network.OracleError{ErrCode: 29903, ErrMsg: "ORA-29903: error in executing ODCIIndexFetch() routine\nORA-01555: snapshot too old"}
	other := wrapped("ORA-20000: Oracle Text error:\nDRG-50901: text query parser syntax error on line 1, column 1")
	check(t, []row{
		{"a snapshot too old", old, dialect.Serialization},
		{"a snapshot too old during the fetch", fetch, dialect.Serialization},
		{"a cancel", cancel, dialect.Other},
		{"another inner error", other, dialect.Other},
	})
	if !CallCanceled(cancel) || CallCanceled(old) || CallCanceled(other) {
		t.Error("CallCanceled: want true for the wrapped cancel only")
	}
}

// TestClassify_DriverText: go-ora reports these lost or refused connections as
// plain text with no ORA- code (#243). The errors come from the driver itself,
// so a driver upgrade that rewords one fails here instead of answering 500.
func TestClassify_DriverText(t *testing.T) {
	closed := func() *network.Session {
		return network.NewSession(&configurations.ConnectionConfig{}, trace.NilTracer())
	}
	_, lost := closed().GetByte()
	check(t, []row{
		{"write on a closed session", closed().WriteFinalPacket(), dialect.LostConnection},
		{"read on a closed session", lost, dialect.LostConnection},
		{"listener answers with a marker packet", dialListener(t, []byte{0, 11, 0, 0, 12, 0, 0, 0, 1, 0, 2}), dialect.LostConnection},
		{"listener drops inside a redirect", dialListener(t, []byte{0, 10, 0, 0, 5, 0, 0, 0, 0, 0}), dialect.LostConnection},
		{"described", Describe("op", lost), dialect.LostConnection},
		{"joined", errors.Join(errors.New("x"), lost), dialect.LostConnection},
		{"after the context ended", errors.Join(context.Canceled, lost), dialect.Other},
		{"longer text", errors.New("x: closed connection"), dialect.Other},
	})
}

// TestClassify_DriverTextFormats: go-ora's negotiation and protocol-desync
// texts, copied from its source (#246): it cannot be driven to them here.
func TestClassify_DriverTextFormats(t *testing.T) {
	var rows []row
	for _, text := range []string{
		"advanced negotiation error: during receive header",
		"TTC error: received code 99 during response reading",
		"receive abnormal packet type 1 instead of data packet",
		"unsupported packet type: 99",
	} {
		rows = append(rows, row{text, fmt.Errorf("op: %w", errors.New(text)), dialect.LostConnection})
	}
	check(t, rows)
}

// dialListener returns go-ora's error for a listener that answers the connect
// packet with reply, then closes the connection.
func dialListener(t *testing.T, reply []byte) error {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = c.Read(make([]byte, 4096))
		_, _ = c.Write(reply)
	}()
	conn, err := goora.NewConnector("oracle://u:p@" + ln.Addr().String() + "/svc").Connect(t.Context())
	if err == nil {
		_ = conn.Close()
	}
	t.Logf("go-ora: %v", err)
	return err
}

func TestForUpdate_RefusesNonPositiveWait(t *testing.T) {
	for _, w := range []time.Duration{0, -time.Second, 24*time.Hour + 1, math.MaxInt64} {
		s, x, r, err := (Dialect{}).ForUpdate(w)
		if !errors.Is(err, dialect.ErrBadWait) || s != "" || x != "" || r != "" {
			t.Errorf("ForUpdate(%v) = %q %q %q %v", w, s, x, r, err)
		}
	}
	for _, c := range []struct {
		w    time.Duration
		want string
	}{
		{300 * time.Millisecond, " FOR UPDATE WAIT 1"},
		{time.Second, " FOR UPDATE WAIT 1"},
		{1001 * time.Millisecond, " FOR UPDATE WAIT 2"},
		{24 * time.Hour, " FOR UPDATE WAIT 86400"},
	} {
		s, x, r, err := (Dialect{}).ForUpdate(c.w)
		if err != nil || s != "" || x != c.want || r != "" {
			t.Errorf("ForUpdate(%v) = %q %q %q %v", c.w, s, x, r, err)
		}
	}
}

func TestDialect_Text(t *testing.T) {
	d := Dialect{}
	for _, c := range []struct{ got, want string }{
		{d.NowPlusMillis(":2"), "SYS_EXTRACT_UTC(SYSTIMESTAMP) + NUMTODSINTERVAL(:2 / 1000, 'SECOND')"},
		{d.TimeParam(":2"), "SYS_EXTRACT_UTC(:2)"},
		{d.Limit(":3"), " FETCH FIRST :3 ROWS ONLY"},
		{d.KeysetAfter("n", "id", ":1", ":2", ":3"), "n >= :1 AND (n > :2 OR id > :3)"},
		{d.SessionSetup("am_owner"), `ALTER SESSION SET CURRENT_SCHEMA = "AM_OWNER" TIME_ZONE = '+00:00' NLS_SORT = BINARY NLS_COMP = BINARY`},
	} {
		if c.got != c.want {
			t.Errorf("got  %q\nwant %q", c.got, c.want)
		}
	}
	if d.Bool(true) != 1 || d.Bool(false) != 0 {
		t.Error("Bool")
	}
}

func TestDialect_RefusesBadText(t *testing.T) {
	d := Dialect{}
	for name, f := range map[string]func(){
		"Limit $1":                func() { d.Limit("$1") },
		"Limit injected":          func() { d.Limit(":1 ROWS ONLY --") },
		"NowPlusMillis literal":   func() { d.NowPlusMillis("1500") },
		"TimeParam literal":       func() { d.TimeParam("now()") },
		"TimeParam postgres form": func() { d.TimeParam("$1") },
		"KeysetAfter column":      func() { d.KeysetAfter("n) OR (1=1", "id", ":1", ":2", ":3") },
		"KeysetAfter placeholder": func() { d.KeysetAfter("n", "id", ":1", ":0", ":3") },
		"KeysetAfter reused":      func() { d.KeysetAfter("n", "id", ":1", ":1", ":2") },
		"KeysetAfter p1a == p2":   func() { d.KeysetAfter("n", "id", ":1", ":2", ":1") },
		"KeysetAfter p1b == p2":   func() { d.KeysetAfter("n", "id", ":1", ":2", ":2") },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s did not panic", name)
				}
			}()
			f()
		}()
	}
}
