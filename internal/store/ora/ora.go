// Package ora is the Oracle engine module.
package ora

import (
	"context"
	"database/sql/driver"
	"errors"
	"net"
	"net/url"
	"strconv"

	goora "github.com/sijms/go-ora/v2"
)

// DSN builds go-ora's URL for a full connect descriptor (passed through its
// connStr option; no alias is resolved), an optional wallet directory and a
// dial bound in seconds. Times are read and written as UTC (server location);
// a time.Time bound to a statement must still be passed as .UTC(). The result
// holds the password: it is passed to the driver only, and is one of the
// values an error is redacted of.
//
// No read or statement timeout option may be added here: a timeout on a live
// session surfaces as a network error, which classes LostConnection and is
// retried by InTx. Bound waits with contexts and ForUpdate instead.
// go-ora's break after an ended context then reads the reply with no
// deadline; a caller that must bound that read closes the session's sockets
// (store.SessionAbort, armed by the wake poller only).
func DSN(connect, user, password, walletDir string, connectTimeoutSeconds int) string {
	q := url.Values{}
	q.Set("connStr", connect)
	q.Set("connection timeout", strconv.Itoa(max(connectTimeoutSeconds, 1)))
	q.Set("server location", "UTC")
	if walletDir != "" {
		q.Set("wallet", walletDir)
		q.Set("ssl", "true")
		// The server-name match: the server's certificate must verify, against
		// the wallet's certificates, for the descriptor's host. go-ora's default
		// is on; it is set here so no change of default can turn it off, and no
		// other option of this function sets it.
		q.Set("ssl verify", "true")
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
