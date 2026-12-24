package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strings"

	"github.com/ericfitz/agentmesh/internal/store/ora"
)

// ErrSessionNotTLS refuses an Oracle session whose transport is not TLS. It
// names no host and classes Other.
var ErrSessionNotTLS = errors.New("store: oracle session is not TLS")

// sessionProtocolQuery asks the server which protocol the session came in on.
const sessionProtocolQuery = "SELECT SYS_CONTEXT('USERENV','NETWORK_PROTOCOL') FROM DUAL"

// ErrConnNotTLS refuses an Oracle socket whose first write was not a TLS
// handshake (the dial guard, ora.ErrNotTLS). It names no host and classes
// Other.
var ErrConnNotTLS = ora.ErrNotTLS

// checkSessionTLS is the secondary TLS control. The dial guard in
// ora.NewConnector is the primary one: it refuses a plain socket before any
// byte is written. This check runs after login and trusts the server's
// answer. It asks the server for the session's network protocol and
// refuses anything but tcps (any case). The configuration check and the DSN
// options cannot cover a listener redirect: go-ora replaces its server list
// with the redirect's and turns TLS off for a TCP target, so the session
// itself is checked once, before it is handed out.
//
// query is sessionProtocolQuery outside tests; a store test passes one that
// answers tcp to see the refusal on a real session.
func checkSessionTLS(ctx context.Context, q driver.QueryerContext, query string) error {
	rows, err := q.QueryContext(ctx, query, nil)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	dest := make([]driver.Value, len(rows.Columns()))
	if len(dest) != 1 {
		return ErrSessionNotTLS
	}
	if err := rows.Next(dest); err != nil {
		if errors.Is(err, io.EOF) {
			return ErrSessionNotTLS
		}
		return err
	}
	p, ok := dest[0].(string)
	if !ok || !EqualFoldASCII(p, "tcps") {
		return ErrSessionNotTLS
	}
	return nil
}

// EqualFoldASCII compares s with ascii, which must be ASCII, ignoring ASCII
// case only. strings.EqualFold also folds two Unicode look-alikes (U+017F,
// U+212A), which the driver does not; both are longer than one byte, so equal
// lengths rule them out.
func EqualFoldASCII(s, ascii string) bool {
	return len(s) == len(ascii) && strings.EqualFold(s, ascii)
}
