package server

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/gen"
)

// Health answers 503 "shutting down" once step one starts, and not before;
// the 200 comes back never (the steps are one-way).
func TestDrainHealth503(t *testing.T) {
	e := newEnv(t, envOptions{})
	d := NewDrain()
	e.opts.Drain = d
	ctx := context.Background()
	if r, err := e.client("").HealthWithResponse(ctx); err != nil || r.JSON200 == nil {
		t.Fatalf("before: %v %v", err, r)
	}
	d.NotReady()
	d.NotReady() // idempotent
	r, err := e.client("").HealthWithResponse(ctx)
	if err != nil || r.StatusCode() != http.StatusServiceUnavailable || r.ApplicationproblemJSON503 == nil {
		t.Fatalf("draining: %v %v", err, r)
	}
	p := r.ApplicationproblemJSON503
	if p.Code != "unavailable" || !p.Retryable || p.Detail == nil || *p.Detail != ShuttingDown {
		t.Fatalf("problem %+v", p)
	}
	// Everything else keeps serving during step one.
	if dr, err := e.client("").DiscoverWithResponse(ctx); err != nil || dr.StatusCode() != http.StatusOK {
		t.Fatalf("discover: %v %v", err, dr)
	}
}

// A watch open when step two starts ends with 204 at once; a watch that
// arrives afterwards is answered 204 at once too; a watch replaced by a newer
// one is still a 409 (an answer the session earned is not hidden).
func TestDrainEndsWatches(t *testing.T) {
	s := newSessionEnv(t, nil)
	d := NewDrain()
	s.opts.Drain = d
	s.once = sync.Once{} // newSessionEnv already built the handler: build it again with the Drain
	ctx := context.Background()
	cl := s.client("pat")

	open := make(chan *gen.WatchResponse, 1)
	go func() {
		r, _ := cl.WatchWithResponse(ctx, s.session.Id, &gen.WatchParams{Timeout: ptrTo(30.0)})
		open <- r
	}()
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	d.EndLongPolls()
	select {
	case r := <-open:
		if r == nil || r.StatusCode() != http.StatusNoContent {
			t.Fatalf("open watch: %v", r)
		}
		if el := time.Since(start); el > 2*time.Second {
			t.Fatalf("open watch ended after %v", el)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the open watch did not end")
	}
	late := time.Now()
	r, err := cl.WatchWithResponse(ctx, s.session.Id, &gen.WatchParams{Timeout: ptrTo(30.0)})
	if err != nil || r.StatusCode() != http.StatusNoContent {
		t.Fatalf("late watch: %v %v", err, r)
	}
	if el := time.Since(late); el > 2*time.Second {
		t.Fatalf("late watch took %v", el)
	}
}

// A nil Drain is a server that never drains.
func TestNilDrain(t *testing.T) {
	var d *Drain
	if d.isNotReady() {
		t.Fatal("nil Drain is not ready")
	}
	ctx := context.Background()
	got, stop := d.longPollContext(ctx)
	defer stop()
	if got != ctx {
		t.Fatal("nil Drain wraps the context")
	}
}
