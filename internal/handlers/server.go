package handlers

import (
	"context"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/opmeta"
)

// Server is the production implementation: every operation not overridden
// here answers not_implemented through Unimplemented.
type Server struct{ Unimplemented }

var _ api.StrictServerInterface = Server{}

// Implemented names, by exact operationId, the operations Server implements.
var Implemented = map[string]bool{"getLiveness": true}

// GetLiveness answers 200 with no body (health-01): it touches nothing.
func (Server) GetLiveness(context.Context, api.GetLivenessRequestObject) (api.GetLivenessResponseObject, error) {
	return api.GetLiveness200Response{}, nil
}

// Unsupported lists the inputs of implemented operations that the server
// does not implement (api-13). Empty in part 1: getLiveness takes no body
// and no query parameter.
var Unsupported []opmeta.Input
