// Package delivery holds the delivery stream's handlers. Stream B owns it: subscriptions, sessions, receive and watch (6 operations), and the watch registry.
// It never imports internal/handlers: the server composes it.
package delivery

import (
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/opmeta"
)

// Handlers implements the stream's operations. Every exported method is one
// operation, named by its operationId with the first letter in upper case.
type Handlers struct{}

// Stores are the stream's store pointers and seams.
type Stores struct{}

// Implemented names, by exact operationId, the operations Handlers implements.
var Implemented []string

// Unsupported lists the inputs of those operations that the server does not
// implement (api-13).
var Unsupported []opmeta.Input

// New builds the stream's handlers.
func New(kit.Deps, Stores) Handlers { return Handlers{} }
