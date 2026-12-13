package fixture

import (
	"context"
	"database/sql"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// Unimplemented is a type of the exempt name in a file of the exempt name, but not at the exempt path.
type Unimplemented struct{}

func (Unimplemented) SendMessage(context.Context, api.SendMessageRequestObject) (api.SendMessageResponseObject, error) {
	return nil, nil
}

// Keep every import used in the fixtures that do not need it.
var _ kit.Deps

var (
	_  access.Principal
	cv access.ChannelView
	sv access.SessionView
	_  = sql.ErrNoRows
	_  = problem.New
	_  = cv
	_  = sv
)
