package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	goora "github.com/sijms/go-ora/v3"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
)

// countingConn counts Close calls.
type countingConn struct {
	net.Conn
	closes *atomic.Int32
}

func (c countingConn) Close() error { c.closes.Add(1); return nil }

func guardedSession(closes *atomic.Int32) *oraSession {
	set := &socketSet{}
	set.add(countingConn{closes: closes})
	return &oraSession{sockets: set}
}

// TestGuard_AbortOnce: aborting a session twice closes its sockets once, and
// the first abort alone reports that it closed something.
func TestGuard_AbortOnce(t *testing.T) {
	var closes atomic.Int32
	s := guardedSession(&closes)
	if !s.sockets.closeAll() || s.sockets.closeAll() {
		t.Fatal("closeAll must report true once, then false")
	}
	if n := closes.Load(); n != 1 {
		t.Fatalf("the socket was closed %d times, want once", n)
	}
	// The session's own Close after an abort closes nothing more.
	s.sockets.closeAll()
	if n := closes.Load(); n != 1 {
		t.Fatalf("a later close reached the socket: %d closes", n)
	}
}

// TestGuard_ArmsOnlyAfterGrace: a call whose context never ends arms
// nothing, and one whose context ended but that returned within AbortGrace
// closes no socket; one still running AbortGrace after its context ended has
// its sockets closed, once, and fails with a lost-connection class error.
func TestGuard_ArmsOnlyAfterGrace(t *testing.T) {
	t.Run("default grace", func(t *testing.T) {
		var closes atomic.Int32
		s := guardedSession(&closes)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		g := s.guard(ctx, "test")
		if g.grace != AbortGrace {
			t.Fatalf("default grace = %v, want %v", g.grace, AbortGrace)
		}
		if err := g.end(nil); err != nil {
			t.Fatalf("end = %v", err)
		}
	})
	const grace = 50 * time.Millisecond
	old := graceOverride.Swap(int64(grace))
	t.Cleanup(func() { graceOverride.Store(old) })
	t.Run("context never ends", func(t *testing.T) {
		var closes atomic.Int32
		s := guardedSession(&closes)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		g := s.guard(ctx, "test")
		time.Sleep(10 * time.Millisecond)
		if err := g.end(nil); err != nil || closes.Load() != 0 {
			t.Fatalf("end = %v, closes %d; want none", err, closes.Load())
		}
	})
	t.Run("returned in time", func(t *testing.T) {
		var closes atomic.Int32
		s := guardedSession(&closes)
		ctx, cancel := context.WithCancel(t.Context())
		g := s.guard(ctx, "test")
		cancel()
		time.Sleep(10 * time.Millisecond)
		want := errors.New("driver error")
		if err := g.end(want); !errors.Is(err, want) || closes.Load() != 0 {
			t.Fatalf("end = %v, closes %d; want the driver's error and no close", err, closes.Load())
		}
		time.Sleep(grace + 50*time.Millisecond)
		if closes.Load() != 0 {
			t.Fatal("the abort fired after the call returned")
		}
	})
	t.Run("silent peer", func(t *testing.T) {
		var closes atomic.Int32
		s := guardedSession(&closes)
		ctx, cancel := context.WithCancel(t.Context())
		g := s.guard(ctx, "test")
		begun := time.Now()
		cancel()
		time.Sleep(grace + 50*time.Millisecond)
		err := g.end(context.Canceled)
		if closes.Load() != 1 {
			t.Fatalf("closes = %d after the grace, want 1 (%v)", closes.Load(), time.Since(begun))
		}
		if c := ora.Classify(err); c != dialect.LostConnection {
			t.Fatalf("class of %v = %s, want LostConnection", err, c)
		}
	})
	t.Run("no context end", func(t *testing.T) {
		var closes atomic.Int32
		s := guardedSession(&closes)
		if g := s.guard(context.Background(), "test"); g != nil {
			t.Fatal("a context that cannot end armed a guard")
		}
	})
}

// TestGuard_AbortedSessionNeverReused: when the abort fired while rows were
// still open and the fetch then ended with end-of-results and a nil Close,
// the session is still dead (its sockets are closed), so ResetSession refuses
// it whatever the call returned.
func TestGuard_AbortedSessionNeverReused(t *testing.T) {
	const grace = 50 * time.Millisecond
	old := graceOverride.Swap(int64(grace))
	t.Cleanup(func() { graceOverride.Store(old) })
	var closes atomic.Int32
	s := guardedSession(&closes)
	s.Connection = &goora.Connection{}
	ctx, cancel := context.WithCancel(t.Context())
	g := s.guard(ctx, "test")
	cancel()
	time.Sleep(grace + 50*time.Millisecond)
	if closes.Load() != 1 {
		t.Fatalf("closes = %d, want the abort to have fired", closes.Load())
	}
	if err := g.end(nil); err != nil {
		t.Fatalf("end(nil) = %v", err)
	}
	if err := s.ResetSession(t.Context()); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("ResetSession after an abort with a clean end = %v, want driver.ErrBadConn", err)
	}
}

// TestGuard_AbortedErrorIsALostTimeout: the abort's error classes as a lost
// connection and reads as a timeout (the poller's log line says so).
func TestGuard_AbortedErrorIsALostTimeout(t *testing.T) {
	var ne net.Error
	if !errors.As(errAborted, &ne) || !ne.Timeout() {
		t.Fatalf("errAborted %v is not a timeout net.Error", errAborted)
	}
	if c := ora.Classify(errAborted); c != dialect.LostConnection {
		t.Fatalf("class %s, want LostConnection", c)
	}
}

// TestGuard_EndWaitsForAnAbortInFlight: when the call returns just as the
// grace passes and wait has already taken the timer, end does not return
// before the abort's effects are in place, so the session is never reused
// while its close is in flight. The hook holds wait between the timer and the
// abort, which is the interleaving select can pick.
func TestGuard_EndWaitsForAnAbortInFlight(t *testing.T) {
	var closes atomic.Int32
	s := guardedSession(&closes)
	s.Connection = &goora.Connection{}
	ctx, cancel := context.WithCancel(t.Context())
	g := s.guardGrace(ctx, "test", time.Millisecond)
	entered := make(chan struct{})
	release := make(chan struct{})
	g.onGrace = func() {
		close(entered)
		<-release
	}
	cancel()
	<-entered // wait chose the timer; the abort has not run yet
	ended := make(chan error, 1)
	go func() { ended <- g.end(nil) }()
	time.Sleep(20 * time.Millisecond) // end is now past close(finished)
	close(release)
	if err := <-ended; err != nil {
		t.Fatalf("end(nil) = %v", err)
	}
	if !s.lost.Load() {
		t.Fatal("end returned before the abort marked the session lost")
	}
	if err := s.ResetSession(t.Context()); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("ResetSession = %v, want driver.ErrBadConn", err)
	}
	if closes.Load() != 1 {
		t.Fatalf("closes = %d, want 1", closes.Load())
	}
}
