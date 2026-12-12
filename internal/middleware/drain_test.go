package middleware_test

import (
	"context"
	"testing"

	"github.com/ericfitz/agentmesh/internal/middleware"
)

func TestDraining(t *testing.T) {
	if ch := middleware.Draining(context.Background()); ch != nil {
		t.Fatalf("Draining(background) = %v, want nil", ch)
	}
	drain := make(chan struct{})
	ctx := middleware.WithDraining(context.Background(), drain)
	got := middleware.Draining(ctx)
	if got == nil {
		t.Fatal("Draining returned nil after WithDraining")
	}
	select {
	case <-got:
		t.Fatal("drain channel closed before close(drain)")
	default:
	}
	close(drain)
	select {
	case <-got:
	default:
		t.Fatal("drain channel did not close after close(drain)")
	}
}
