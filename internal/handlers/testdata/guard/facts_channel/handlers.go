package fixture

import (
	"context"
	"database/sql"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// Handlers is a fixture for the guard test: a handler builds channel facts.
type Handlers struct{ d kit.Deps }

func (h Handlers) SendMessage(ctx context.Context, req api.SendMessageRequestObject) (api.SendMessageResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	_ = access.ChannelFacts(p, "send_message", access.ChannelView{}, nil, false, h.d.Settings.Access)
	dec, err := access.DecideChannel(&p, "send_message", access.ChannelView{}, nil, false, h.d.Settings.Access)
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed {
		return nil, problem.New(dec.Code, "refused")
	}
	err = h.d.DB.InTx(ctx, func(tx *sql.Tx) error {
		_, _, lerr := kit.LockCaller(ctx, h.d, tx, p)
		return lerr
	})
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	_ = req
	return nil, nil
}

// Keep every import used in the fixtures that do not need it.
var (
	_ = access.Principal{}
	_ = sql.ErrNoRows
	_ = problem.New
)
