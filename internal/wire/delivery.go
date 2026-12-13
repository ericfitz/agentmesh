package wire

import (
	"github.com/ericfitz/agentmesh/internal/handlers/delivery"
)

// Stream B's wiring for delivery. Only this file changes for it.

func deliveryStores(b *Base) delivery.Stores { return delivery.Stores{Delivery: b.Delivery} }

func deliveryHandlers(b *Base, s delivery.Stores) delivery.Handlers { return delivery.New(b.Deps, s) }
