package handlers

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/chat"
	"github.com/ericfitz/agentmesh/internal/handlers/delivery"
	"github.com/ericfitz/agentmesh/internal/handlers/identity"
	"github.com/ericfitz/agentmesh/internal/opmeta"
)

// unimplemented holds Unimplemented one level down, so every operation of the
// three stream packages, embedded beside it, is shallower and wins: a
// method promoted from a stream is at depth 1, one from Unimplemented at 2.
// Two streams defining the same method make it ambiguous at depth 1, and
// Server then no longer satisfies api.StrictServerInterface.
type unimplemented struct{ Unimplemented }

type (
	identityHandlers = identity.Handlers // Stream A
	chatHandlers     = chat.Handlers     // Stream B
	deliveryHandlers = delivery.Handlers // Stream B
)

// Server is the production implementation: the three streams' handlers by
// composition, with every other operation answering not_implemented through
// Unimplemented.
type Server struct {
	unimplemented
	identityHandlers
	chatHandlers
	deliveryHandlers
}

var _ api.StrictServerInterface = Server{}

// New composes the server from the three streams' handlers.
func New(i identity.Handlers, c chat.Handlers, d delivery.Handlers) Server {
	return Server{identityHandlers: i, chatHandlers: c, deliveryHandlers: d}
}

// GetLiveness answers 200 with no body (health-01): it touches nothing.
func (Server) GetLiveness(context.Context, api.GetLivenessRequestObject) (api.GetLivenessResponseObject, error) {
	return api.GetLiveness200Response{}, nil
}

// Implemented names, by exact operationId, the operations Server implements:
// getLiveness and the three streams' lists. An operationId listed twice, or
// one that names no operation, is an error.
func Implemented() (map[string]bool, error) {
	return union([]string{"getLiveness"}, identity.Implemented, chat.Implemented, delivery.Implemented)
}

func union(lists ...[]string) (map[string]bool, error) {
	known := api.OperationIDs()
	out := map[string]bool{}
	var dup, unknown []string
	for _, l := range lists {
		for _, id := range l {
			switch {
			case out[id]:
				dup = append(dup, id)
			case !slices.Contains(known, id):
				unknown = append(unknown, id)
			}
			out[id] = true
		}
	}
	slices.Sort(dup)
	slices.Sort(unknown)
	switch {
	case len(dup) > 0:
		return nil, fmt.Errorf("handlers: operationId listed twice: %s", strings.Join(dup, ", "))
	case len(unknown) > 0:
		return nil, fmt.Errorf("handlers: Implemented names no operationId: %s", strings.Join(unknown, ", "))
	}
	return out, nil
}

// Unsupported lists the inputs of implemented operations that the server does
// not implement (api-13): the three streams' lists in order.
func Unsupported() []opmeta.Input {
	return slices.Concat(identity.Unsupported, chat.Unsupported, delivery.Unsupported)
}
