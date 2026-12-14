package wire

import (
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

// generalSteps and backfillSteps are Task B.2's.
func generalSteps(*Base) []StartStep { return nil }

func backfillSteps(*Base) []StartStep { return nil }
