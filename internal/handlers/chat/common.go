package chat

import (
	"context"
	"errors"
	"strconv"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

func channelScope(v access.ChannelView) *int64 {
	if id, ok := v.ScopeID(); ok {
		return &id
	}
	return nil
}

func toChannel(c channels.Channel) api.Channel {
	v := c.View
	out := api.Channel{Id: v.ID(), Name: v.Name(), Kind: api.ChannelKind(v.Kind()), Scope: channelScope(v), Creator: c.CreatorID, CreatedAt: api.Time(c.CreatedAt), CatchupMaxMessages: small(c.CatchupMax)}
	if r := c.Retention; r != (channels.Retention{}) {
		out.Retention = &api.Retention{ChatDays: small(r.ChatDays), TaskRevisionDays: small(r.TaskRevisionDays), MemoryDays: small(r.MemoryDays), IdleDays: small(r.IdleDays)}
	}
	return out
}

func targetID(id int64) string { return strconv.FormatInt(id, 10) }

// big is small's inverse, for the store.
func big(v *int) *int64 {
	if v == nil {
		return nil
	}
	n := int64(*v)
	return &n
}

// small is a stored override as the API's int; the columns' checks bound it.
func small(v *int64) *int {
	if v == nil {
		return nil
	}
	n := int(*v)
	return &n
}

// channelBody projects a fresh create in its transaction or a replay
// with current permissions. Only a replay needs a post-commit read.
// The receipt never discloses the name or metadata of a hidden channel.
func (h Handlers) channelBody(ctx context.Context, q dialect.Queryer, p access.Principal, id int64) (any, error) {
	receipt := api.ChannelReceipt{Id: id}
	ch, acl, sub, err := h.s.Channels.Load(ctx, q, p.IdentityID(), id)
	if errors.Is(err, ports.ErrNotFound) {
		return receipt, nil
	}
	if err != nil {
		return nil, err
	}
	dec, err := access.DecideChannel(&p, "get_channel", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return nil, err
	}
	if !dec.Allowed() {
		return receipt, nil
	}
	kit.NoteChannel(ctx, ch.View)
	return toChannel(ch), nil
}
