// Package chat holds the chat stream's handlers. Stream B owns it: channels and messages (6 operations).
// It never imports internal/handlers: the server composes it.
package chat

import (
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/messages"
)

// Handlers implements the stream's operations. Every exported method is one
// operation, named by its operationId with the first letter in upper case.
type Handlers struct {
	d kit.Deps
	s Stores
}

// Stores are the stream's store pointers and seams.
type Stores struct {
	Channels *channels.Store
	Messages *messages.Store
}

// Implemented names, by exact operationId, the operations Handlers implements.
var Implemented []string

// Unsupported lists the inputs of those operations that the server does not
// implement (api-13).
var Unsupported []opmeta.Input

// New builds the stream's handlers.
func New(d kit.Deps, s Stores) Handlers { return Handlers{d: d, s: s} }
