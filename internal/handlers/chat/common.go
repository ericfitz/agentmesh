package chat

import (
	"context"
	"errors"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/store/channels"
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
	return api.Channel{Id: v.ID(), Name: v.Name(), Kind: api.ChannelKind(v.Kind()), Scope: channelScope(v), Creator: c.CreatorID, CreatedAt: c.CreatedAt}
}

// channelBody rechecks current visibility after a fresh create or replay.
// The receipt never discloses the name or metadata of a hidden channel.
func (h Handlers) channelBody(ctx context.Context, p access.Principal, id int64) (any, error) {
	receipt := api.ChannelReceipt{Id: id}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), id)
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
	return toChannel(ch), nil
}
