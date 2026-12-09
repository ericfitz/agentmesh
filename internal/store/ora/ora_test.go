package ora

import (
	"context"
	"database/sql/driver"
	"net"
	"net/url"
	"strings"
	"testing"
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
	// Without a wallet there is no TLS option at all, and nothing turns verify off.
	u, _ := url.Parse(DSN("(DESCRIPTION=)", "u", "p", "", 10))
	if v := u.Query().Get("ssl verify"); v == "false" {
		t.Error("ssl verify off without a wallet")
	}
}
