// Package delivery holds the delivery stream's handlers. Stream B owns it: subscriptions, sessions, receive and watch (6 operations), and the watch registry.
// It never imports internal/handlers: the server composes it.
package delivery

import (
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
)

// Handlers implements the stream's operations. Every exported method is one
// operation, named by its operationId with the first letter in upper case.
type Handlers struct {
	d kit.Deps
	s Stores
}

// Stores are the stream's store pointers and seams.
type Stores struct {
	Watches  *Registry
	Delivery *delivery.Store
	Channels *channels.Store
}

// Implemented names, by exact operationId, the operations Handlers implements.
var Implemented = []string{"subscribe", "unsubscribe", "openSession", "closeSession", "touchSession", "receive", "watch"}

// Unsupported lists the inputs of those operations that the server does not
// implement (api-13).
var Unsupported = []opmeta.Input{
	{Operation: "openSession", In: "body", Name: "context"},
	{Operation: "receive", In: "body", Name: "exclude_origin_system"},
	{Operation: "watch", In: "query", Name: "exclude_origin_system"},
}

// New builds the stream's handlers.
func New(d kit.Deps, s Stores) Handlers { return Handlers{d: d, s: s} }
