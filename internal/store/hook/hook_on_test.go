//go:build store || apitest

package hook_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/hook"
)

func TestPause_HoldsFirstArrival(t *testing.T) {
	reached, release := hook.Pause(t, "p.one")
	done := make(chan struct{})
	go func() { hook.Reach(context.Background(), "p.one"); close(done) }()
	<-reached
	select {
	case <-done:
		t.Fatal("first arrival passed before release")
	case <-time.After(50 * time.Millisecond):
	}
	// A later arrival passes.
	hook.Reach(context.Background(), "p.one")
	release()
	<-done
	release() // idempotent
}

func TestPause_OtherPointsPass(t *testing.T) {
	hook.Pause(t, "p.two")
	hook.Reach(context.Background(), "p.other")
}

func TestPause_ContextEndsHold(t *testing.T) {
	reached, _ := hook.Pause(t, "p.three")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { hook.Reach(ctx, "p.three"); close(done) }()
	<-reached
	cancel()
	<-done
}

func TestPause_CleanupRemoves(t *testing.T) {
	t.Run("inner", func(t *testing.T) { hook.Pause(t, "p.four") })
	// The inner cleanup removed the point, so it can be paused again.
	hook.Pause(t, "p.four")
}

func TestCount_ParallelArrivals(t *testing.T) {
	count := hook.Count(t, "p.count")
	if count() != 0 {
		t.Fatal("nonzero before first arrival")
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { hook.Reach(t.Context(), "p.count") })
	}
	wg.Wait()
	hook.Reach(t.Context(), "p.other")
	if got := count(); got != 10 {
		t.Fatalf("count %d, want 10", got)
	}
}
