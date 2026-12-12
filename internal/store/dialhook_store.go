//go:build store || apitest

package store

import (
	"context"
	"net"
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
// untouched. Tests only (the store and apitest tags).
func OpenForTest(ctx context.Context, cfg Config, wrap func(net.Conn) net.Conn) (*DB, error) {
	return open(ctx, cfg, func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := Dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return wrap(c), nil
	}, sessionProtocolQuery)
}

// OpenWithSessionProtocolQueryForTest is Open with the Oracle session
// protocol check run with query in place of the real one, so a test can see a
// real session refused. Tests only (the store and apitest tags).
func OpenWithSessionProtocolQueryForTest(ctx context.Context, cfg Config, query string) (*DB, error) {
	return open(ctx, cfg, Dial, query)
}
