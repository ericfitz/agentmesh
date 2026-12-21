package delivery

import (
	"context"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/problem"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Watch arms the session, releases request admission, then waits for an answer.
func (h Handlers) Watch(ctx context.Context, req api.WatchRequestObject) (api.WatchResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	timeout := min(50*time.Second, h.d.Settings.WatchMax)
	if n := req.Params.Timeout; n != nil {
		if *n < 1 || *n > int(h.d.Settings.WatchMax/time.Second) {
			return nil, problem.Validation(problem.MemberError{Member: "timeout", Reason: "must be within the server's watch limit"})
		}
		timeout = time.Duration(*n) * time.Second
	}
	v, err := h.s.Delivery.SessionView(ctx, h.d.DB.SQL(), p.IdentityID(), req.SessionId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideSession(&p, "watch", v)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "The object was not found.")
	}
	kit.NoteSession(ctx, v)
	if v.State() == access.SessionLapsed {
		return nil, kit.Problem(h.d, ports.ErrSessionLapsed)
	}
	q := storedelivery.WatchQuery{IdentityID: p.IdentityID(), SessionID: v.ID(), After: req.Params.After}
	if ids := req.Params.Channels; ids != nil && len(*ids) > 0 {
		q.Filter = *ids
	}
	if err := h.s.Delivery.CheckFilter(ctx, h.d.DB.SQL(), p, q.Filter, h.d.Settings.Access); err != nil {
		return nil, kit.Problem(h.d, err)
	}
	release, err := h.s.Watches.Reserve(q.IdentityID)
	if errors.Is(err, ErrBusy) {
		busy := problem.New(problem.Unavailable, problem.DetailServerBusy)
		busy.Retryable = true
		return nil, busy
	}
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	defer release()
	hook.Reach(ctx, "delivery.watch.before_arm")
	generation, err := h.s.Delivery.ArmWatch(ctx, q.IdentityID, q.SessionID, timeout)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	middleware.ReleaseWatch(ctx)
	hook.Reach(ctx, "delivery.watch.before_hold")
	outcome, w, err := h.s.Watches.Hold(ctx, q, generation, timeout)
	hook.Reach(ctx, "delivery.watch.after_hold")
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	var body api.WatchResult
	switch outcome {
	case Replaced:
		return nil, problem.New(problem.Replaced, "The watch was replaced.")
	case Timeout:
		body.Outcome = api.Timeout
	case Wake:
		body = api.WatchResult{Outcome: api.Wake, HighestSeq: &w.Highest, Count: &w.Count, CountCapped: &w.Capped, Channels: &w.Channels}
	default:
		return nil, problem.New(problem.Internal, problem.DetailInternal)
	}
	return api.Watch200JSONResponse{Body: body}, nil
}
