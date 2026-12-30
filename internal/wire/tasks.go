package wire

import (
	"context"
	"errors"

	"github.com/ericfitz/agentmesh/internal/handlers/memories"
	"github.com/ericfitz/agentmesh/internal/handlers/tasks"
	"github.com/ericfitz/agentmesh/internal/maintenance"
	storememories "github.com/ericfitz/agentmesh/internal/store/memories"
	storetasks "github.com/ericfitz/agentmesh/internal/store/tasks"
)

// Wiring for the task lists. Only this file changes for it.

func taskStores(b *Base) tasks.Stores {
	return tasks.Stores{Channels: b.Channels, Tasks: storetasks.NewStore(b.DB, b.Cfg.TaskOwnerGrace)}
}

func taskHandlers(b *Base, s tasks.Stores) tasks.Handlers { return tasks.New(b.Deps, s) }

// maintain is the maintenance loop (health-05): under the task store's lease,
// the task pass, the pruning of memories (memory-40) and the purge of deleted
// channels (channel-12), each whatever the earlier ones return.
func maintain(b *Base, s tasks.Stores, m memories.Stores) func(context.Context) {
	limits := storememories.Limits{
		NoiseServes: b.Cfg.MemoryNoiseServes, NoiseDays: b.Cfg.MemoryNoiseGraceDays,
		IncorrectServes: b.Cfg.MemoryIncorrectServes, IncorrectDays: b.Cfg.MemoryIncorrectGraceDays,
	}
	pass := func(ctx context.Context) error {
		return errors.Join(s.Tasks.Pass(ctx), m.Memories.Prune(ctx, limits), b.Channels.Purge(ctx))
	}
	return func(ctx context.Context) {
		maintenance.Run(ctx, s.Tasks, b.Cfg.MaintenanceInterval, pass, b.Log)
	}
}
