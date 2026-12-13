//go:build store || apitest

package hook_test

import (
	"context"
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
