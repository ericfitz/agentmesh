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
	"github.com/ericfitz/agentmesh/internal/secret"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

func openParams(body *api.OpenSessionJSONRequestBody) storedelivery.OpenParams {
	var params storedelivery.OpenParams
	if body == nil {
		return params
	}
	if body.Hint != nil {
		params.Hint = *body.Hint
	}
	if body.ResumeToken != nil {
		params.ResumeToken = secret.New(*body.ResumeToken)
	}
	if body.Backlog != nil {
		params.Backlog = string(*body.Backlog)
	}
	if body.CatchupMessages != nil {
		params.CatchupMessages = *body.CatchupMessages
	}
	return params
}

// OpenSession issues a resume token only after the open or rotation commits.
func (h Handlers) OpenSession(ctx context.Context, req api.OpenSessionRequestObject) (api.OpenSessionResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	dec, err := access.Decide(&p, "open_session", access.ServerFacts("open_session"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Authentication is required.")
	}
	params := openParams(req.Body)
	var opened storedelivery.Opened
	err = h.d.DB.InTx(ctx, func(tx *sql.Tx) error {
		hook.Reach(ctx, "delivery.open.before_lock")
		lp, rows, err := kit.LockCaller(ctx, h.d, tx, p, p.IdentityID())
		if err != nil {
			return err
		}
		current, err := access.Decide(&lp, "open_session", access.ServerFacts("open_session"))
		if err != nil {
			return err
		}
		if !current.Allowed() {
			return problem.New(current.Code(), "Authentication is required.")
		}
		params.Identity = rows[lp.IdentityID()]
		opened, err = h.s.Delivery.Open(ctx, tx, params)
		return err
	})
	if errors.Is(err, storedelivery.ErrUnclosedSessionLimit) {
		return nil, problem.New(problem.Conflict, "The unclosed-session limit is reached. Close a live or lapsed session, then retry.")
	}
	if errors.Is(err, storedelivery.ErrSessionLimit) {
		return nil, problem.New(problem.Conflict, "The live-session limit is reached. Close a live session or let one lapse, then retry.")
	}
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	kit.NoteSession(ctx, opened.View)
	body := api.Session{
		Id:             storedelivery.FormatSessionID(opened.View.ID()),
		DisplayName:    opened.View.DisplayName(),
		LeaseExpiresAt: api.Time(opened.LeaseExpiresAt),
		ResumeToken:    opened.ResumeToken.Reveal(),
		Resumed:        opened.Resumed,
	}
	if opened.Resumed {
		return api.OpenSession200JSONResponse{Body: body}, nil
	}
	return api.OpenSession201JSONResponse{Body: body}, nil
}

// TouchSession checks ownership before reporting a lapsed lease (access-40).
func (h Handlers) TouchSession(ctx context.Context, req api.TouchSessionRequestObject) (api.TouchSessionResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	v, err := h.s.Delivery.SessionView(ctx, h.d.DB.SQL(), p.IdentityID(), req.SessionId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideSession(&p, "touch_session", v)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "The object was not found.")
	}
	kit.NoteSession(ctx, v)
	hook.Reach(ctx, "delivery.touch.before_lock")
	lease, err := h.s.Delivery.Touch(ctx, p.IdentityID(), v.ID())
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	return api.TouchSession200JSONResponse{Body: api.SessionLease{LeaseExpiresAt: api.Time(lease)}}, nil
}

func mayClose(p access.Principal, v access.SessionView) error {
	dec, err := access.DecideSession(&p, "close_session", v)
	if err != nil {
		return err
	}
	if !dec.Allowed() {
		return problem.New(dec.Code(), "The object was not found.")
	}
	return nil
}

// CloseSession permits a retry against the caller's own tombstone (delivery-07).
func (h Handlers) CloseSession(ctx context.Context, req api.CloseSessionRequestObject) (api.CloseSessionResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	v, err := h.s.Delivery.SessionView(ctx, h.d.DB.SQL(), p.IdentityID(), req.SessionId)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideSession(&p, "close_session", v)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "The object was not found.")
	}
	kit.NoteSession(ctx, v)
	key, fp := kit.Idem(ctx)
	request := ports.IdemRequest{IdentityID: p.IdentityID(), Operation: "close_session", Key: key, Fingerprint: fp}
	res, _, err := h.d.Idem.Run(ctx, request, kit.Authorizer(h.d, &p, func(ctx context.Context) error {
		row, err := h.s.Delivery.SessionView(ctx, h.d.DB.SQL(), p.IdentityID(), req.SessionId)
		if err != nil {
			return err
		}
		return mayClose(p, row)
	}), func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
		lp, _, err := kit.LockCaller(ctx, h.d, tx, p)
		if err != nil {
			return ports.IdemResult{}, err
		}
		// A session cannot change owners. Close checks ownership and the
		// tombstone under the same lock.
		current, err := access.DecideSession(&lp, "close_session", v)
		if err != nil {
			return ports.IdemResult{}, err
		}
		if !current.Allowed() {
			return ports.IdemResult{}, problem.New(current.Code(), "The object was not found.")
		}
		if _, err := h.s.Delivery.Close(ctx, tx, lp.IdentityID(), v.ID()); err != nil {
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
	return api.CloseSession204Response{}, nil
}
