package fixture

import (
	"context"
	"database/sql"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// Handlers is a fixture for the guard test: a Principal converted from a look-alike struct.
type Handlers struct{ d kit.Deps }

type look struct {
	IdentityID     int64
	Name           string
	Kind           access.Kind
	Admin          bool
	ScopeID        *int64
	TokenExpiresAt time.Time
}

func (h Handlers) SendMessage(ctx context.Context, req api.SendMessageRequestObject) (api.SendMessageResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	_ = access.Principal(look{})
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
		if derr != nil || !d2.Allowed() {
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
	_  = sql.ErrNoRows
	_  = problem.New
	_  = cv
)
