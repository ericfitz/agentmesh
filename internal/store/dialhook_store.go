//go:build store

package store

import "net"

// SetDialWrapForTest makes Dial pass every new socket through wrap until the
// returned restore runs. Store tests only (built under the store tag): it
// lets a test freeze a session's socket.
func SetDialWrapForTest(wrap func(net.Conn) net.Conn) (restore func()) {
	dialWrap.Store(&wrap)
	return func() { dialWrap.Store(nil) }
}
