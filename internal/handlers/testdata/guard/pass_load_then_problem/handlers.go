package fixture

import (
	"context"
	"database/sql"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// Handlers is a fixture for the guard test: a load error is mapped with kit.Problem before the decision.
type Handlers struct{ d kit.Deps }

func (h Handlers) SendMessage(ctx context.Context, req api.SendMessageRequestObject) (api.SendMessageResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.d.DB.SQL().PingContext(ctx); err != nil {
		return nil, kit.Problem(h.d, err)
	}
	dec, err := access.DecideChannel(&p, "send_message", cv, nil, false, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "refused")
	}
	err = h.d.DB.InTx(ctx, func(tx *sql.Tx) error {
		lp, _, lerr := kit.LockCaller(ctx, h.d, tx, p)
		if lerr != nil {
			return lerr
		}
		d2, derr := access.DecideChannel(&lp, "send_message", cv, nil, false, h.d.Settings.Access)
		if derr != nil {
			return derr
		}
		if !d2.Allowed() {
			return problem.New(d2.Code(), "refused")
		}
		return nil
	})
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	_ = req
	return nil, nil
}

// Keep every import used in the fixtures that do not need it.
var (
	_  access.Principal
	cv access.ChannelView
	sv access.SessionView
	_  = sql.ErrNoRows
	_  = problem.New
	_  = cv
	_  = sv
)
