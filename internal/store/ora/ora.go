// Package ora is the Oracle engine module.
package ora

import (
	"context"
	"database/sql/driver"
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"

	goora "github.com/sijms/go-ora/v2"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// Dialect is the Oracle dialect.
type Dialect struct{}

var _ dialect.Dialect = Dialect{}

// Engine returns dialect.Oracle.
func (Dialect) Engine() dialect.Engine { return dialect.Oracle }

// Placeholder returns :n.
func (Dialect) Placeholder(n int) string { return ":" + strconv.Itoa(n) }

// Now is the database clock in UTC.
func (Dialect) Now() string { return "SYS_EXTRACT_UTC(SYSTIMESTAMP)" }

// SessionSetup makes the owner (stored in upper case) the current schema.
func (Dialect) SessionSetup(owner string) string {
	return `ALTER SESSION SET CURRENT_SCHEMA = "` + strings.ToUpper(owner) + `"`
}

// DSN builds go-ora's URL for a full connect descriptor (passed through its
// connStr option; no alias is resolved), an optional wallet directory and a
// dial bound in seconds. Times are read and written as UTC (server location);
// a time.Time bound to a statement must still be passed as .UTC(). The result
// holds the password: it is passed to the driver only, and is one of the
// values an error is redacted of.
func DSN(connect, user, password, walletDir string, connectTimeoutSeconds int) string {
	q := url.Values{}
	q.Set("connStr", connect)
	q.Set("connection timeout", strconv.Itoa(max(connectTimeoutSeconds, 1)))
	q.Set("server location", "UTC")
	if walletDir != "" {
		q.Set("wallet", walletDir)
		q.Set("ssl", "true")
	}
	u := url.URL{
		Scheme:   "oracle",
		User:     url.UserPassword(user, password),
		Host:     ":0",
		Path:     "/",
		RawQuery: q.Encode(),
	}
	return u.String()
}

// NewConnector returns go-ora's connector for the DSN. A non-nil dial makes
// every raw socket through it (go-ora's Dialer hook), so the caller can close
// a socket whose handshake stalls: go-ora v2.9.0 does not end a stalled TLS
// handshake or read when the connect context ends.
//
// With dial set, go-ora's "connection timeout" option no longer bounds the
// dial (go-ora uses it only for its own default dialer); the session
// connector's bound does. If go-ora's connector is not the type whose Dialer
// hook is known, NewConnector fails closed rather than drop the dialer.
func NewConnector(dsn string, dial func(ctx context.Context, network, addr string) (net.Conn, error)) (driver.Connector, error) {
	c := newGoOra(dsn)
	if dial == nil {
		return c, nil
	}
	oc, ok := c.(*goora.OracleConnector)
	if !ok {
		return nil, errors.New("ora: go-ora's connector has no known Dialer hook")
	}
	oc.Dialer(dialFunc(dial))
	return oc, nil
}

// newGoOra is go-ora's constructor; tests replace it.
var newGoOra = goora.NewConnector

// dialFunc adapts a function to go-ora's DialerContext.
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func (f dialFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f(ctx, network, addr)
}
