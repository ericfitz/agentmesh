package fixture

import (
	"context"

	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
)

func escape() {
	_ = middleware.ReleaseWatch
	_ = (*delivery.Store).ArmWatch
}

type Early struct{ store *delivery.Store }

func (h Early) Watch(ctx context.Context) error {
	middleware.ReleaseWatch(ctx)
	_, err := h.store.ArmWatch(ctx, 1, 1, 0)
	return err
}

type Async Early

func (h Async) Watch(ctx context.Context) error {
	_, err := h.store.ArmWatch(ctx, 1, 1, 0)
	if err != nil {
		return err
	}
	go middleware.ReleaseWatch(ctx)
	return nil
}

type Ordered Early

func (h Ordered) Watch(ctx context.Context) error {
	_, err := h.store.ArmWatch(ctx, 1, 1, 0)
	if err != nil {
		return err
	}
	middleware.ReleaseWatch(ctx)
	return nil
}
