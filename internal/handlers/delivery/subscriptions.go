package delivery

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

func subscriptionDenied(d access.Decision) error {
	if d.Code() == problem.Forbidden {
		return problem.New(d.Code(), "The channel requires the "+d.Missing()+" permission.")
	}
	return problem.New(d.Code(), "The object was not found.")
}

// Lock an inbox owner along with the caller before locking the channel.
// Even a non-owner relies on the owner's current scope and retirement
// state for inbox visibility. The owner's ID itself is immutable.
func ownerIDs(ch channels.Channel) []int64 {
	if v, ok := ch.View.Owner(); ok {
		return []int64{v.ID()}
	}
	return nil
}

func (h Handlers) checkChannel(p *access.Principal, op string, id int64) func(context.Context) error {
	return func(ctx context.Context) error {
		ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), id)
		if err != nil {
			return err
		}
		dec, err := access.DecideChannel(p, op, ch.View, acl, sub, h.d.Settings.Access)
		if err != nil {
			return err
		}
		if !dec.Allowed() {
			return subscriptionDenied(dec)
		}
		return nil
	}
}

// Recheck visibility and permissions before renewing a named session, all
// before any receipt lookup. Store both conflicts as non-retryable results.
func (h Handlers) runSubscription(ctx context.Context, p *access.Principal, op string, session *string, check func(context.Context) error, do func(context.Context, *sql.Tx) (ports.IdemResult, error)) (ports.IdemResult, error) {
	key, fp := kit.Idem(ctx)
	req := ports.IdemRequest{IdentityID: p.IdentityID(), Operation: op, Key: key, Fingerprint: fp}
	res, _, err := h.d.Idem.Run(ctx, req, kit.Authorizer(h.d, p, func(ctx context.Context) error {
		if err := check(ctx); err != nil {
			return err
		}
		_, err := kit.Session(ctx, h.d, *p, session)
		return err
	}), func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		r, err := do(ctx, tx)
		if errors.Is(err, storedelivery.ErrSubscriptionLimit) {
			return ports.IdemResult{Problem: problem.New(problem.Conflict, "The identity has reached its channel subscription limit.")}, nil
		}
		if errors.Is(err, storedelivery.ErrOwnInbox) {
			return ports.IdemResult{Problem: problem.New(problem.Conflict, "The owner cannot unsubscribe from its inbox.")}, nil
		}
		return r, err
	})
	return res, err
}

// Subscribe creates or returns the caller's existing subscription (delivery-11).
func (h Handlers) Subscribe(ctx context.Context, req api.SubscribeRequestObject) (api.SubscribeResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "subscribe", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		if dec.Code() == problem.Forbidden {
			return nil, problem.New(dec.Code(), "The channel requires the "+dec.Missing()+" permission.")
		}
		return nil, problem.New(dec.Code(), "The object was not found.")
	}
	kit.NoteChannel(ctx, ch.View)
	oldest := false
	if req.Body != nil && req.Body.From != nil {
		switch *req.Body.From {
		case api.Now:
		case api.Oldest:
			oldest = true
		default:
			err := problem.Validation(problem.MemberError{Member: "from", Reason: "must be now or oldest"})
			return nil, kit.SessionBeforeError(ctx, h.d, p, req.Params.AgentmeshSession, err)
		}
	}
	res, err := h.runSubscription(ctx, &p, "subscribe", req.Params.AgentmeshSession, h.checkChannel(&p, "subscribe", req.ChannelId), func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		hook.Reach(ctx, "delivery.subscribe.before_lock")
		lp, _, err := kit.LockCaller(ctx, h.d, tx, p, ownerIDs(ch)...)
		if err != nil {
			return ports.IdemResult{}, err
		}
		hook.Reach(ctx, "delivery.subscribe.before_channel_lock")
		locked, err := h.s.Delivery.LockSubscription(ctx, tx, lp.IdentityID(), req.ChannelId)
		if err != nil {
			return ports.IdemResult{}, err
		}
		entries, err := h.s.Channels.ACL(ctx, tx, req.ChannelId)
		if err != nil {
			return ports.IdemResult{}, err
		}
		current, err := access.DecideChannel(&lp, "subscribe", locked.Channel(), entries, locked.Exists(), h.d.Settings.Access)
		if err != nil {
			return ports.IdemResult{}, err
		}
		if !current.Allowed() {
			return ports.IdemResult{}, subscriptionDenied(current)
		}
		row, _, err := locked.Subscribe(ctx, oldest)
		if errors.Is(err, storedelivery.ErrAgentMemory) {
			return ports.IdemResult{Problem: problem.Validation(problem.MemberError{Member: "channel_id", Reason: "agents cannot subscribe to memory channels"})}, nil
		}
		if err != nil {
			return ports.IdemResult{}, err
		}
		return ports.IdemResult{Status: http.StatusOK, ID: row.ChannelID, Time: row.CreatedAt}, nil
	})
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if res.Problem != nil {
		return nil, res.Problem
	}
	return api.Subscribe200JSONResponse{Body: api.Subscription{Channel: res.ID, CreatedAt: api.Time(res.Time)}}, nil
}

// Unsubscribe removes even a now-invisible channel from the caller's own
// subscriptions when the scope gate still permits it (access-15).
func (h Handlers) Unsubscribe(ctx context.Context, req api.UnsubscribeRequestObject) (api.UnsubscribeResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), req.ChannelId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "unsubscribe", ch.View, acl, sub, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "The object was not found.")
	}
	// No kit.NoteChannel: access-15 lets a subscriber that cannot see the
	// channel unsubscribe, and log-02 never logs a hidden channel's name.
	res, err := h.runSubscription(ctx, &p, "unsubscribe", req.Params.AgentmeshSession, h.checkChannel(&p, "unsubscribe", req.ChannelId), func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		hook.Reach(ctx, "delivery.unsubscribe.before_lock")
		lp, _, err := kit.LockCaller(ctx, h.d, tx, p, ownerIDs(ch)...)
		if err != nil {
			return ports.IdemResult{}, err
		}
		locked, err := h.s.Delivery.LockSubscription(ctx, tx, lp.IdentityID(), req.ChannelId)
		if err != nil {
			return ports.IdemResult{}, err
		}
		entries, err := h.s.Channels.ACL(ctx, tx, req.ChannelId)
		if err != nil {
			return ports.IdemResult{}, err
		}
		current, err := access.DecideChannel(&lp, "unsubscribe", locked.Channel(), entries, locked.Exists(), h.d.Settings.Access)
		if err != nil {
			return ports.IdemResult{}, err
		}
		if !current.Allowed() {
			return ports.IdemResult{}, subscriptionDenied(current)
		}
		if _, err := locked.Unsubscribe(ctx); err != nil {
			return ports.IdemResult{}, err
		}
		return ports.IdemResult{Status: http.StatusNoContent}, nil
	})
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if res.Problem != nil {
		return nil, res.Problem
	}
	return api.Unsubscribe204Response{}, nil
}
