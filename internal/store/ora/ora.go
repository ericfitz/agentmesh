// Package ora is the Oracle engine module.
package ora

import (
	"context"
	"database/sql/driver"
	"errors"
	"net"
	"net/url"
	"strconv"

	goora "github.com/sijms/go-ora/v3"
)

// DSN builds go-ora's URL for a full connect descriptor (passed through its
// connStr option; no alias is resolved), an optional wallet directory and a
// dial bound in seconds. Times are read and written as UTC (server location);
// a time.Time bound to a statement is passed as .UTC() and through
// Dialect.TimeParam. The result
// holds the password: it is passed to the driver only, and is one of the
// values an error is redacted of.
//
// No read or statement timeout option may be added here: a timeout on a live
// session surfaces as a network error, which classes LostConnection and is
// retried by InTx. Bound waits with contexts and ForUpdate instead.
// go-ora's break after an ended context then reads the reply with no
// deadline; the store bounds that read by closing the session's sockets
// store.AbortGrace after the context ended (every call on a session, in
// internal/store's connector).
//
// EnableOOB must never be set: out-of-band break bytes go to the raw
// descriptor, around TLS (with the guarded socket it fails closed).
func DSN(connect, user, password, walletDir string, connectTimeoutSeconds int) string {
	q := url.Values{}
	q.Set("connStr", connect)
	q.Set("connection timeout", strconv.Itoa(max(connectTimeoutSeconds, 1)))
	q.Set("server location", "UTC")
	// go-ora v3's one round-trip login caches server properties process-wide
	// and logs in again by itself when that fails: off, so every login is the
	// plain sequence.
	q.Set("fast login", "false")
	// TLS is always on. go-ora gives an ADDRESS that names no PROTOCOL the
	// connection's default protocol, which is TCPS only with ssl set, so with
	// it unset such an address would connect in plain text whatever the
	// configuration check saw elsewhere in the descriptor. Without a wallet the
	// server's certificate verifies against the system roots.
	q.Set("ssl", "true")
	// The server-name match: the server's certificate must verify, against the
	// wallet's certificates or the system roots, for the descriptor's host.
	// go-ora's default is on; it is set here so no change of default can turn
	// it off, and no other option of this function sets it.
	q.Set("ssl verify", "true")
	if walletDir != "" {
		q.Set("wallet", walletDir)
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

// NewConnector returns go-ora's connector for the DSN. Every raw socket is made
// by dial (required: a nil dial is refused) through go-ora's Dialer hook and
// wrapped in the TLS guard, so the caller can close
// a socket whose handshake stalls: go-ora does not end a stalled TLS
// handshake or read when the connect context ends.
//
// With dial set, go-ora's "connection timeout" option no longer bounds the
// dial (go-ora uses it only for its own default dialer); the session
// connector's bound does. If go-ora's connector is not the type whose Dialer
// hook is known, NewConnector fails closed rather than drop the dialer.
func NewConnector(dsn string, dial func(ctx context.Context, network, addr string) (net.Conn, error)) (driver.Connector, error) {
	if dial == nil {
		return nil, errors.New("ora: a dial function is required")
	}
	c := newGoOra(dsn)
	oc, ok := c.(*goora.OracleConnector)
	if !ok {
		return nil, errors.New("ora: go-ora's connector has no known Dialer hook")
	}
	// Every socket go-ora dials, including one for a listener redirect, is
	// guarded: its first write must start a TLS handshake (tlsGuard). This
	// is the primary TLS control; the store's session protocol check runs
	// after login and trusts the server's answer.
	oc.Dialer(dialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil || c == nil {
			return c, err
		}
		return guardConn(c), nil
	}))
	return oc, nil
}

// newGoOra is go-ora's constructor; tests replace it.
var newGoOra = goora.NewConnector

// dialFunc adapts a function to go-ora's DialerContext.
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func (f dialFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f(ctx, network, addr)
}
