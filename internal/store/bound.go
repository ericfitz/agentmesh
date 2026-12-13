package store

import (
	"context"
	"database/sql"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// The connect bound covers a connection's whole handshake (dial, TLS, login
// and session setup). Contexts alone do not do it: go-ora v2.9.0 does not end
// a stalled TLS handshake or a stalled read when its context ends. So every
// raw socket is made by Dial, which registers it with the connect attempt's
// socketSet (carried in the context), and the session connector closes those
// sockets when the bounded context ends, until setup has succeeded.

type socketSetKey struct{}

// socketSet holds one connect attempt's raw sockets.
type socketSet struct {
	mu     sync.Mutex
	conns  []net.Conn
	closed bool
}

// add registers c; once the set is closed, c is closed at once.
func (s *socketSet) add(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		_ = c.Close()
		return false
	}
	s.conns = append(s.conns, c)
	return true
}

// closeAll closes every registered socket and every later one. It reports
// whether this call did the closing: a second call closes nothing.
func (s *socketSet) closeAll() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.closed = true
	for _, c := range s.conns {
		_ = c.Close()
	}
	return true
}

// Dial makes a raw socket for a driver and registers it with the connect
// attempt in ctx, if any, so a stalled handshake can be ended by closing it.
func Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	if w := dialWrap.Load(); w != nil {
		c = (*w)(c)
	}
	if s, ok := ctx.Value(socketSetKey{}).(*socketSet); ok && !s.add(c) {
		// The set closes when the attempt ends; never return (nil, nil).
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		return nil, net.ErrClosed
	}
	return c, nil
}

// dialWrap, when set, wraps every socket Dial makes. Only the store-tagged
// test hook (SetDialWrapForTest) sets it.
var dialWrap atomic.Pointer[func(net.Conn) net.Conn]

// After setup an Oracle session keeps its socketSet (oraSession.sockets), so
// a session whose read is frozen can still be ended by closing its sockets:
// go-ora answers an ended context with a break and then reads the server's
// reply with no deadline, which on a silent peer waits for the kernel's TCP
// retransmit timeout (minutes). So every call on an Oracle session whose
// context has ended is armed with that close (oraSession.guard, connector.go):
// once AbortGrace has passed with the call still running, the session's
// sockets are closed, the call fails with a lost-connection error and the pool
// discards the session. That covers the runtime pool, the applier's pinned
// session, the wake poller's session and store.Open's ping. SessionAbort hands
// out the same close for a caller that wants to fire it itself.

// AbortGrace is how long a call may outlast its ended context before the
// session's sockets are closed: go-ora's break reads the reply with no
// deadline. A peer that answers is given this long to do so.
const AbortGrace = 1500 * time.Millisecond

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
