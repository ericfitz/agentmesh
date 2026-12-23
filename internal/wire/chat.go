package wire

import (
	"context"

	"github.com/ericfitz/agentmesh/internal/handlers/chat"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Stream B's wiring for channels and messages. Only this file changes for it.

// The shared store on Base also supplies the bootstrap seam.
var _ ports.ChannelCreator = (*channels.Store)(nil)

func chatStores(b *Base) chat.Stores {
	return chat.Stores{Channels: b.Channels, Messages: messages.NewStore(b.DB)}
}

func chatHandlers(b *Base, s chat.Stores) chat.Handlers { return chat.New(b.Deps, s) }

func generalSteps(b *Base) []StartStep {
	return []StartStep{{Name: StepGeneral, Run: func(ctx context.Context) error {
		if b.DB == nil {
			return nil
		}
		_, err := b.Channels.EnsureGeneral(ctx)
		return err
	}}}
}
