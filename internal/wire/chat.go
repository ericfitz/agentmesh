package wire

import (
	"github.com/ericfitz/agentmesh/internal/handlers/chat"
)

// Stream B's wiring for channels and messages. Only this file changes for it.

func chatStores(b *Base) chat.Stores { return chat.Stores{Channels: b.Channels} }

func chatHandlers(b *Base, s chat.Stores) chat.Handlers { return chat.New(b.Deps, s) }

// generalSteps and backfillSteps are Task B.2's.
func generalSteps(*Base) []StartStep { return nil }

func backfillSteps(*Base) []StartStep { return nil }
