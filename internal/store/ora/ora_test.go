package ora

import (
	"context"
	"database/sql/driver"
	"net"
	"net/url"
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
