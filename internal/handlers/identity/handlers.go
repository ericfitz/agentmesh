// Package identity holds the identity stream's handlers. Stream A owns it: its 15 operations, getInfo and getAuthorizationServerMetadata included.
// It never imports internal/handlers: the server composes it.
package identity

import (
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/oauth"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

// Handlers implements the stream's operations. Every exported method is one
// operation, named by its operationId with the first letter in upper case.
type Handlers struct {
	d kit.Deps
	s Stores
}

// Stores are the stream's store pointers and seams.
type Stores struct {
	Identities *identities.Store
	Channels   *channels.Store
	Tokens     *tokens.Store
	Attempts   *oauth.Attempts
	Auth       *oauth.Authenticator
}

// Implemented names, by exact operationId, the operations Handlers implements.
var Implemented = []string{
	"createEnrollmentToken",
	"createIdentity",
	"getAuthorizationServerMetadata",
	"getInfo",
	"issueToken",
	"listEnrollmentTokens",
	"listIdentities",
	"registerClient",
	"resetCredential",
	"retireIdentity",
	"retireScope",
	"revokeEnrollmentToken",
	"revokeToken",
	"updateClient",
	"whoami",
}

// Unsupported lists the inputs of those operations that the server does not
// implement (api-13).
var Unsupported = []opmeta.Input{
	{Operation: "createIdentity", In: "body", Name: "kind", Values: []string{"human"}},
	{Operation: "createIdentity", In: "body", Name: "issuer"},
	{Operation: "createIdentity", In: "body", Name: "email"},
	{Operation: "listIdentities", In: "query", Name: "kind", Values: []string{"human"}},
}

// New builds the stream's handlers.
func New(d kit.Deps, s Stores) Handlers { return Handlers{d: d, s: s} }
