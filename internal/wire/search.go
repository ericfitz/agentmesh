package wire

import (
	"github.com/ericfitz/agentmesh/internal/handlers/search"
	"github.com/ericfitz/agentmesh/internal/store/memories"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	storesearch "github.com/ericfitz/agentmesh/internal/store/search"
)

// Wiring for search. Only this file changes for it.

func searchStores(b *Base) search.Stores {
	return search.Stores{Search: storesearch.NewStore(b.DB, b.Channels, messages.NewStore(b.DB)), Memories: memories.NewStore(b.DB)}
}

func searchHandlers(b *Base, s search.Stores) search.Handlers { return search.New(b.Deps, s) }
