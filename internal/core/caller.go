package core

import (
	"context"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/core/access"
	"github.com/ericfitz/agentmesh/internal/store"
)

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

// SenderKind is the kind an append by p stores and, for a human, its origin
// (section 4.5). slack is the bridge's origin, nil for every other write.
//
//	no signer (local mode):        p.Kind, nil
//	slack != nil:                  human, slack
//	the caller's kind is "human":  human, {api, the caller's email}
//	otherwise:                     agent, nil
//
// Only a write path that serves a request calls it; a system write (the
// reclaim, the bridge's notice) names store.IdentityAgent itself.
func (c *Core) SenderKind(ctx context.Context, p access.Principal, slack *bus.Origin) (store.IdentityKind, *bus.Origin) {
	if c.signer == nil {
		return p.Kind, nil
	}
	if slack != nil {
		return store.IdentityHuman, slack
	}
	if cl := CallerFrom(ctx); cl.Kind == string(store.IdentityHuman) { // the kind a write stores, from the bearer's claim: state, no access decision
		return store.IdentityHuman, &bus.Origin{Source: "api", Email: cl.Email}
	}
	return store.IdentityAgent, nil
}
