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
	out := api.Channel{Id: v.ID(), Name: v.Name(), Kind: api.ChannelKind(v.Kind()), Scope: channelScope(v), Creator: c.CreatorID, CreatedAt: api.Time(c.CreatedAt), CatchupMaxMessages: c.CatchupMax}
	if r := c.Retention; r != (channels.Retention{}) {
		out.Retention = &api.Retention{ChatDays: r.ChatDays, TaskRevisionDays: r.TaskRevisionDays, MemoryDays: r.MemoryDays, IdleDays: r.IdleDays}
	}
	return out
}

func targetID(id int64) string { return strconv.FormatInt(id, 10) }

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
