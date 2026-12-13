//go:build store || apitest

// Package hook marks the points in store code where a test may hold one
// goroutine to force two transactions to overlap. This half is built only with
// the store or apitest tag; the server binary gets the no-op Reach alone.
package hook

import (
	"context"
	"sync"
	"testing"
)

type pause struct {
	once    sync.Once
	reached chan struct{}
	release chan struct{}
	relOnce sync.Once
}

var (
	mu     sync.Mutex
	points = map[string]*pause{}
)

// Reach marks a named point. When a test paused it, the first goroutine to
// arrive blocks until the test releases it (or ctx ends); later arrivals pass.
func Reach(ctx context.Context, point string) {
	mu.Lock()
	p := points[point]
	mu.Unlock()
	if p == nil {
		return
	}
	first := false
	p.once.Do(func() { first = true })
	if !first {
		return
	}
	close(p.reached)
	select {
	case <-p.release:
	case <-ctx.Done():
	}
}

// Pause holds the first goroutine that reaches point until release is called
// and lets later arrivals pass. reached is closed when the first arrives. The
// table of points is one per process, so a test that pauses does not call
// t.Parallel. Pause registers a cleanup that releases and removes the point.
func Pause(t testing.TB, point string) (reached <-chan struct{}, release func()) {
	t.Helper()
	p := &pause{reached: make(chan struct{}), release: make(chan struct{})}
	mu.Lock()
	if _, ok := points[point]; ok {
		mu.Unlock()
		t.Fatalf("hook: point %q is already paused", point)
	}
	points[point] = p
	mu.Unlock()
	rel := func() { p.relOnce.Do(func() { close(p.release) }) }
	t.Cleanup(func() {
		rel()
		mu.Lock()
		delete(points, point)
		mu.Unlock()
	})
	return p.reached, rel
}
