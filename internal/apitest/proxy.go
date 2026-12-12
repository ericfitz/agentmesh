//go:build apitest

package apitest

import (
	"net"
	"sync"
)

// Proxy is a gate on one instance's pool: every raw socket of that pool
// alone passes through it (store.OpenForTest), beneath TLS, so the
// connection target and the server-name match are untouched. Stopped, it
// closes every live socket it passed and every new one at once: the
// database is unreachable to that instance. The run's admin, setup and
// seeding pools, and other instances, are never cut.
type Proxy struct {
	mu      sync.Mutex
	stopped bool
	conns   map[*gatedConn]struct{}
}

func newGate() *Proxy { return &Proxy{conns: map[*gatedConn]struct{}{}} }

// Stop closes every live socket and makes new ones fail at once.
func (p *Proxy) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	for c := range p.conns {
		_ = c.Conn.Close()
	}
	clear(p.conns)
}

// Start lets new sockets through again.
func (p *Proxy) Start() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = false
}

// wrap tracks c, or closes it at once while stopped.
func (p *Proxy) wrap(c net.Conn) net.Conn {
	g := &gatedConn{Conn: c, p: p}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		_ = c.Close()
		return g
	}
	p.conns[g] = struct{}{}
	return g
}

// gatedConn is a socket the gate passed; closing it untracks it.
type gatedConn struct {
	net.Conn
	p *Proxy
}

func (g *gatedConn) Close() error {
	g.p.mu.Lock()
	delete(g.p.conns, g)
	g.p.mu.Unlock()
	return g.Conn.Close()
}

// NewProxy returns an open gate, for tests outside this package that pass
// sockets through it (store.SetDialWrapForTest with Wrap).
func NewProxy() *Proxy { return newGate() }

// Wrap passes c through the gate: tracked while open, closed at once while
// stopped.
func (p *Proxy) Wrap(c net.Conn) net.Conn { return p.wrap(c) }
