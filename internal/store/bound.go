package store

import (
	"context"
	"net"
	"sync"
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
	if s, ok := ctx.Value(socketSetKey{}).(*socketSet); ok && !s.add(c) {
		// The set closes when the attempt ends; never return (nil, nil).
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		return nil, net.ErrClosed
	}
	return c, nil
}
