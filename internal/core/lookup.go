package core

import (
	"context"
	"errors"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/core/access"
	"github.com/ericfitz/agentmesh/internal/names"
	"github.com/ericfitz/agentmesh/internal/store"
)

// RequireServerAdmin resolves identity (not_registered for "", a reserved name
// or an unknown one) and asks the one access rule whether it may administer
// the server (Decision 73): forbidden "administrator privilege required"
// otherwise. It is the single entry the server-administration sites call.
func (c *Core) RequireServerAdmin(ctx context.Context, tx store.Tx, identity string) error {
	p, err := access.Resolve(ctx, tx, identity)
	if err != nil {
		return err
	}
	return c.Access.Require(ctx, tx, p, access.Server{}, access.Administer)
}

// RequireForceRenewal is RequireServerAdmin for the forced renewal: it hands
// access the caller's kind claim from ctx with the Server object, and access
// decides (ADR 0019 Decisions 28, 41, 42).
func (c *Core) RequireForceRenewal(ctx context.Context, tx store.Tx, identity string) error {
	p, err := access.Resolve(ctx, tx, identity)
	if err != nil {
		return err
	}
	return c.Access.Require(ctx, tx, p, access.Server{CallerKind: CallerFrom(ctx).Kind}, access.ForceRenewal)
}

// ChannelByName looks a channel up: validation for a name the name rule
// refuses (a path parameter feeds it), not_found when it does not exist.
func (c *Core) ChannelByName(ctx context.Context, tx store.Tx, name string) (store.Channel, error) {
	if err := names.NameRule(name); err != nil {
		return store.Channel{}, E(bus.CodeValidation, "channel %s", err)
	}
	ch, err := tx.ChannelByName(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return store.Channel{}, E(bus.CodeNotFound, "channel %q does not exist", name)
	}
	if err != nil {
		return store.Channel{}, FromStore(err)
	}
	return ch, nil
}
