package store

import (
	"context"
	"database/sql"
	"net"
	"sync"
	"sync/atomic"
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

// closeAll closes every registered socket and every later one.
func (s *socketSet) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, c := range s.conns {
		_ = c.Close()
	}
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
// retransmit timeout (minutes). SessionAbort hands out that close. Today only
// the wake poller arms it, for its pinned session; the runtime pool and the
// applier do not.

// SessionAbort returns a function that closes conn's raw sockets, ending any
// call blocked on them; it reports whether it closed anything. Call it before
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
			abort = func() bool { sockets.closeAll(); return true }
		}
		return nil
	})
	return abort, err
}
