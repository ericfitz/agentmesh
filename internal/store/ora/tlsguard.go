package ora

import (
	"errors"
	"net"
	"sync"
)

// ErrNotTLS refuses an Oracle socket whose first write is not the start of a
// TLS handshake. It names no host and classes Other.
var ErrNotTLS = errors.New("store: oracle connection is not TLS")

// tlsGuard wraps a socket go-ora dialed. When SSL is on, go-ora wraps that
// same socket with tls.Client before it writes anything, so the first write is
// the ClientHello: a handshake record, byte 0 = 0x16 and byte 1 = 0x03. Any
// other first write (a TNS CONNECT packet to a listener-redirected PROTOCOL=TCP
// address, say) is refused before a byte leaves the machine, and the socket is
// closed. After the first write passes, writes go straight through.
type tlsGuard struct {
	net.Conn
	mu     sync.Mutex
	passed bool
}

func (g *tlsGuard) Write(b []byte) (int, error) {
	g.mu.Lock()
	if !g.passed {
		if len(b) < 2 || b[0] != 0x16 || b[1] != 0x03 {
			g.mu.Unlock()
			_ = g.Close()
			return 0, ErrNotTLS
		}
		g.passed = true
	}
	g.mu.Unlock()
	return g.Conn.Write(b)
}

// guardConn wraps c in the TLS guard.
func guardConn(c net.Conn) net.Conn { return &tlsGuard{Conn: c} }
