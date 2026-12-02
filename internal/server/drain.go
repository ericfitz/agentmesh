package server

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/ericfitz/agentmesh/internal/bus"
)

// ShuttingDown is the detail of the 503 that GET /v1/health answers while the
// server drains (issue #36, ADR 0010 addendum). It is fixed text, like the
// store-unreachable detail, because the probe tier is unauthenticated.
const ShuttingDown = "shutting down"

// errDrain is the cancel cause of a watch ended by the drain.
var errDrain = errors.New("server: draining")

// Drain is the server's two-step shutdown state (ADR 0010 addendum, Eric
// 2026-11-06). Step one, NotReady, makes GET /v1/health answer 503
// "shutting down" while every other operation keeps serving; step two,
// EndLongPolls, ends every open and every later watch with the 204 of a watch
// that timed out, so a client re-arms against another replica. The zero value
// is not usable; a nil *Drain is a server that never drains.
//
// State (Definition of Done D): both steps are one-way and idempotent, so a
// second call, or two overlapping calls, change nothing; a Drain is not
// reused after a process drains once.
type Drain struct {
	notReady atomic.Bool
	longPoll context.Context
	end      context.CancelCauseFunc
}

// NewDrain returns a Drain in the serving state.
func NewDrain() *Drain {
	ctx, end := context.WithCancelCause(context.Background())
	return &Drain{longPoll: ctx, end: end}
}

// NotReady starts step one: health answers 503.
func (d *Drain) NotReady() { d.notReady.Store(true) }

// EndLongPolls starts step two: every open watch ends with 204.
func (d *Drain) EndLongPolls() {
	d.NotReady()
	d.end(errDrain)
}

// isNotReady reports step one; a nil Drain is never draining.
func (d *Drain) isNotReady() bool { return d != nil && d.notReady.Load() }

// longPollContext derives a context from ctx that is also canceled when step
// two starts. The returned stop must be called.
func (d *Drain) longPollContext(ctx context.Context) (context.Context, func()) {
	if d == nil {
		return ctx, func() {}
	}
	wctx, cancel := context.WithCancelCause(ctx)
	stopAfter := context.AfterFunc(d.longPoll, func() { cancel(errDrain) })
	return wctx, func() { stopAfter(); cancel(nil) }
}

// endedByDrain reports whether err ends a watch only because step two
// canceled wctx (the caller's own ctx is still live): the answer is then the
// empty 204, as if the watch had timed out. A real answer (an error the
// session earned, such as replaced) is kept.
func endedByDrain(ctx, wctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || !errors.Is(context.Cause(wctx), errDrain) {
		return false
	}
	var be *bus.Error
	if errors.As(err, &be) {
		switch be.Code {
		case bus.CodeInternal, bus.CodeUnavailable:
			return true // the store's answer to the canceled context
		}
		return false
	}
	return errors.Is(err, context.Canceled)
}
