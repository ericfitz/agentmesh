package wire

import (
	"github.com/ericfitz/agentmesh/internal/handlers/tasks"
	storetasks "github.com/ericfitz/agentmesh/internal/store/tasks"
)

// Wiring for the task lists. Only this file changes for it.

func taskStores(b *Base) tasks.Stores {
	return tasks.Stores{Channels: b.Channels, Tasks: storetasks.NewStore(b.DB, b.Cfg.TaskOwnerGrace)}
}

func taskHandlers(b *Base, s tasks.Stores) tasks.Handlers { return tasks.New(b.Deps, s) }
