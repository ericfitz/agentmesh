package wire

import (
	"github.com/ericfitz/agentmesh/internal/handlers/memories"
	storememories "github.com/ericfitz/agentmesh/internal/store/memories"
)

// Wiring for the memory channels. Only this file changes for it.

func memoryStores(b *Base) memories.Stores {
	return memories.Stores{Channels: b.Channels, Memories: storememories.NewStore(b.DB)}
}

func memoryHandlers(b *Base, s memories.Stores) memories.Handlers { return memories.New(b.Deps, s) }
