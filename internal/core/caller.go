package core

import "context"

type callerKey struct{}

// Caller is what the request's bearer claimed, uninterpreted. The zero value
// is a request with no bearer: local mode, and the server's own writes.
type Caller struct{ Kind, Email string }

// WithCaller attaches c to ctx.
func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// CallerFrom is the Caller on ctx, the zero Caller when none is set.
func CallerFrom(ctx context.Context) Caller {
	c, _ := ctx.Value(callerKey{}).(Caller)
	return c
}
