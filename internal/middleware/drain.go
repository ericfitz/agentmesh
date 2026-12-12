package middleware

import "context"

type drainKey struct{}

// WithDraining attaches ch to ctx; ch is closed when the server begins
// shutting down so held responses (such as watch) can finish cleanly without
// canceling normal in-flight requests.
func WithDraining(ctx context.Context, ch <-chan struct{}) context.Context {
	return context.WithValue(ctx, drainKey{}, ch)
}

// Draining returns the server's drain channel from ctx, or nil when none was
// attached. A nil channel blocks forever in a select, so callers can select
// on <-middleware.Draining(ctx) unconditionally.
func Draining(ctx context.Context) <-chan struct{} {
	ch, _ := ctx.Value(drainKey{}).(<-chan struct{})
	return ch
}
