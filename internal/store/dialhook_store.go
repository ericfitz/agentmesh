//go:build store || apitest

package store

import (
	"context"
	"database/sql"
	"net"
	"time"
)

// SetDialWrapForTest makes Dial pass every new socket through wrap until the
// returned restore runs. Tests only (built under the store and apitest
// tags): it lets a test freeze a session's socket, or cut the store off.
func SetDialWrapForTest(wrap func(net.Conn) net.Conn) (restore func()) {
	dialWrap.Store(&wrap)
	return func() { dialWrap.Store(nil) }
}

// OpenForTest is Open with every raw socket of this pool alone passed
// through wrap, beneath TLS: the target and the server-name match are
// untouched. The wrapped socket is the one the connect attempt's set holds. Tests only (the store and apitest tags).
func OpenForTest(ctx context.Context, cfg Config, wrap func(net.Conn) net.Conn) (*DB, error) {
	return open(ctx, cfg, func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialWrapped(ctx, network, addr, wrap)
	}, sessionProtocolQuery)
}

// dialWrapped is Dial with wrap applied before the socket is registered with
// the connect attempt's socket set, as SetDialWrapForTest does: the set must
// hold the socket the driver reads through, or closing the set (the abort, a
// bound) would close the inner socket and never reach the wrapper (a
// Freezer's read would then wait on its own close signal forever).
func dialWrapped(ctx context.Context, network, addr string, wrap func(net.Conn) net.Conn) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(dialContext(ctx), network, addr)
	if err != nil {
		return nil, err
	}
	if w := dialWrap.Load(); w != nil {
		c = (*w)(c)
	}
	c = wrap(c)
	if s, ok := ctx.Value(socketSetKey{}).(*socketSet); ok && !s.add(c) {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		return nil, net.ErrClosed
	}
	return c, nil
}

// OpenWithSessionProtocolQueryForTest is Open with the Oracle session
// protocol check run with query in place of the real one, so a test can see a
// real session refused. Tests only (the store and apitest tags).
func OpenWithSessionProtocolQueryForTest(ctx context.Context, cfg Config, query string) (*DB, error) {
	return open(ctx, cfg, Dial, query)
}

// SetConnectedHookForTest runs fn just before every new session is handed out,
// after its handshake: a test freezes the sockets there, so the first call on
// the session meets a silent peer. Tests only (the store and apitest tags).
func SetConnectedHookForTest(fn func()) (restore func()) {
	connectedHook.Store(&fn)
	return func() { connectedHook.Store(nil) }
}

// SetConnectTimeoutForTest sets the bound of every handshake and of Open's
// ping until the returned restore runs. Tests only (the store and apitest tags).
func SetConnectTimeoutForTest(d time.Duration) (restore func()) {
	old := connectTimeout
	connectTimeout = d
	return func() { connectTimeout = old }
}

// SetGuardGraceForTest makes the Oracle call guard and Postgres cleanup wait
// d, in place of AbortGrace, until the returned restore runs. Tests only (the
// store and apitest tags).
func SetGuardGraceForTest(d time.Duration) (restore func()) {
	old := graceOverride.Swap(int64(d))
	return func() { graceOverride.Store(old) }
}

// SetLockWaitForTest replaces store.LockWait inside LockRead with d until the
// returned restore runs; other waits (such as locks.BootstrapWait) are
// unchanged. Tests only (the store and apitest tags).
func SetLockWaitForTest(d time.Duration) (restore func()) {
	old := lockWaitOverride.Swap(int64(d))
	return func() { lockWaitOverride.Store(old) }
}

// SessionAbort returns a function that closes conn's raw sockets, ending any
// call blocked on them; it reports whether it closed anything (only the
// first call does). Call it before
// any statement runs on conn, and fire the function from another goroutine
// (a timer or context.AfterFunc): database/sql serializes Raw and Close
// behind a call in flight. A Postgres session gets a function that closes
// nothing (false): pgx sets a socket deadline when a context ends, so its
// reads end without it.
func SessionAbort(conn *sql.Conn) (abort func() bool, err error) {
	abort = func() bool { return false }
	err = conn.Raw(func(dc any) error {
		if s, ok := dc.(*oraSession); ok {
			sockets := s.sockets
			abort = sockets.closeAll
		}
		return nil
	})
	return abort, err
}
