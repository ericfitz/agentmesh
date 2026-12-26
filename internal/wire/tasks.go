package wire

import (
	"context"

	"github.com/ericfitz/agentmesh/internal/handlers/tasks"
	"github.com/ericfitz/agentmesh/internal/maintenance"
	storetasks "github.com/ericfitz/agentmesh/internal/store/tasks"
)

// Wiring for the task lists. Only this file changes for it.

func taskStores(b *Base) tasks.Stores {
	return tasks.Stores{Channels: b.Channels, Tasks: storetasks.NewStore(b.DB, b.Cfg.TaskOwnerGrace)}
}

func taskHandlers(b *Base, s tasks.Stores) tasks.Handlers { return tasks.New(b.Deps, s) }

// maintain is the maintenance loop over the task store (health-05).
func maintain(b *Base, s tasks.Stores) func(context.Context) {
	return func(ctx context.Context) {
		maintenance.Run(ctx, s.Tasks, b.Cfg.MaintenanceInterval, s.Tasks.Pass, b.Log)
	}
}
