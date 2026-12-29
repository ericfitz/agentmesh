// Package chat holds the chat stream's handlers. Stream B owns it: channels, messages and scope creation.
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
var Implemented = []string{"createChannel", "getChannel", "listChannels", "sendMessage", "getHistory", "createScope", "getAcl", "changeAcl",
	"renameChannel", "deleteChannel", "setChannelCatchupBound", "setChannelRetention", "redactMessage",
	"listScopes", "markScopeDone"}

// Unsupported lists the inputs of those operations that the server does not
// implement (api-13).
var Unsupported = []opmeta.Input{
	{Operation: "sendMessage", In: "body", Name: "tags"},
	{Operation: "sendMessage", In: "body", Name: "on_behalf_of"},
	{Operation: "sendMessage", In: "body", Name: "origin"},
	{Operation: "getHistory", In: "query", Name: "tags"},
	{Operation: "getHistory", In: "query", Name: "exclude_origin_system"},
	{Operation: "createChannel", In: "body", Name: "acl[].permissions", Values: []string{"relay"}},
	{Operation: "changeAcl", In: "body", Name: "entries[].permissions", Values: []string{"relay"}},
}

// New builds the stream's handlers.
func New(d kit.Deps, s Stores) Handlers { return Handlers{d: d, s: s} }
