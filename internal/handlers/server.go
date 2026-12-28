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
	"github.com/ericfitz/agentmesh/internal/handlers/memories"
	"github.com/ericfitz/agentmesh/internal/handlers/search"
	"github.com/ericfitz/agentmesh/internal/handlers/tasks"
	"github.com/ericfitz/agentmesh/internal/opmeta"
)

// unimplemented holds Unimplemented one level down, so every operation of the
// handler packages, embedded beside it, is shallower and wins: a
// method promoted from a stream is at depth 1, one from Unimplemented at 2.
// Two streams defining the same method make it ambiguous at depth 1, and
// Server then no longer satisfies api.StrictServerInterface.
type unimplemented struct{ Unimplemented }

type (
	identityHandlers = identity.Handlers // Stream A
	chatHandlers     = chat.Handlers     // Stream B
	deliveryHandlers = delivery.Handlers // Stream B
	taskHandlers     = tasks.Handlers
	memoryHandlers   = memories.Handlers
	searchHandlers   = search.Handlers
)

// Server is the production implementation: the handler packages' handlers by
// composition, with every other operation answering not_implemented through
// Unimplemented.
type Server struct {
	unimplemented
	identityHandlers
	chatHandlers
	deliveryHandlers
	taskHandlers
	memoryHandlers
	searchHandlers
}

var _ api.StrictServerInterface = Server{}

// New composes the server from the handler packages.
func New(i identity.Handlers, c chat.Handlers, d delivery.Handlers, t tasks.Handlers, m memories.Handlers, s search.Handlers) Server {
	return Server{identityHandlers: i, chatHandlers: c, deliveryHandlers: d, taskHandlers: t, memoryHandlers: m, searchHandlers: s}
}

// GetLiveness answers 200 with no body (health-01): it touches nothing.
func (Server) GetLiveness(context.Context, api.GetLivenessRequestObject) (api.GetLivenessResponseObject, error) {
	return api.GetLiveness200Response{}, nil
}

// Implemented names, by exact operationId, the operations Server implements:
// getLiveness and the handler packages' lists. An operationId listed twice, or
// one that names no operation, is an error.
func Implemented() (map[string]bool, error) {
	return union([]string{"getLiveness"}, identity.Implemented, chat.Implemented, delivery.Implemented, tasks.Implemented, memories.Implemented, search.Implemented)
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
// not implement (api-13): the handler packages' lists in order.
func Unsupported() []opmeta.Input {
	return slices.Concat(identity.Unsupported, chat.Unsupported, delivery.Unsupported)
}
