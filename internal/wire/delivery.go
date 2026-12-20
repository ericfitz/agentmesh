package wire

import (
	"context"

	"github.com/ericfitz/agentmesh/internal/handlers/delivery"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
)

// Stream B's wiring for delivery. Only this file changes for it.

func newDeliveryStore(b *Base) *storedelivery.Store {
	cfg := b.Cfg
	return storedelivery.NewStore(b.DB, b.Channels, storedelivery.Options{
		Log:     b.Log,
		Inboxes: cfg.InboxesEnabled, SessionRetention: cfg.SessionRetention, SessionLease: cfg.SessionLease,
		CatchupMaxAge: cfg.CatchupMaxAge, CatchupMaxMessages: cfg.CatchupMaxMessages,
		MaxSubscriptionsPerIdentity: cfg.MaxSubscriptionsPerIdentity,
		MaxSessionsPerIdentity:      cfg.MaxSessionsPerIdentity,
	})
}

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
