package fixture

import (
	"context"
	"database/sql"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// Handlers is a fixture for the guard test: a view read as an argument to an access function, before the gate.
type Handlers struct{ d kit.Deps }

func (h Handlers) ListIdentities(ctx context.Context, req api.ListIdentitiesRequestObject) (api.ListIdentitiesResponseObject, error) {
	p, err := kit.Principal(ctx)
	if err != nil {
		return nil, err
	}
	_ = access.CanSeeIdentity(p, self.Kind(), self.Admin(), nil)
	dec, err := access.Decide(&p, "list_identities", access.ServerFacts("list_identities"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "refused")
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

var self access.IdentityView
