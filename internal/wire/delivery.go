package wire

import (
	"context"

	"github.com/ericfitz/agentmesh/internal/handlers/delivery"
)

// Stream B's wiring for delivery. Only this file changes for it.

func deliveryStores(b *Base) delivery.Stores {
	return delivery.Stores{Delivery: b.Delivery, Channels: b.Channels}
}

func deliveryHandlers(b *Base, s delivery.Stores) delivery.Handlers { return delivery.New(b.Deps, s) }

func backfillSteps(b *Base) []StartStep {
	return []StartStep{{Name: StepInboxBackfill, Run: func(ctx context.Context) error {
		if b.DB == nil {
			return nil
		}
		_, err := b.Delivery.BackfillInboxesWithLogger(ctx, b.Log)
		return err
	}}}
}
