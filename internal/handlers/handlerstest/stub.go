// Package handlerstest holds a stub implementation of the API for the HTTP
// tests: six operations answer a fixed success and record their requests, and
// four OAuth operations do the same once a test lists them (WithOAuth); every
// other operation answers not_implemented.
package handlerstest

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// Implemented names, by exact operationId, the operations Stub implements.
var Implemented = map[string]bool{
	"getLiveness":   true,
	"createChannel": true,
	"listChannels":  true,
	"updateTask":    true,
	"sendMessage":   true,
	"whoami":        true,
}

// OAuthImplemented names the four OAuth operations Stub can answer. They are
// not in Implemented, so the tests that expect them to answer not_implemented
// keep passing; a test that sends them a body uses WithOAuth.
var OAuthImplemented = []string{"registerClient", "updateClient", "revokeToken", "issueToken"}

// WithOAuth returns Implemented and the four OAuth operations.
func WithOAuth() map[string]bool {
	m := maps.Clone(Implemented)
	for _, id := range OAuthImplemented {
		m[id] = true
	}
	return m
}

// Stub records each request an implemented operation was given in Calls,
// keyed by operationId. Read Calls through CallsOf while a server runs.
type Stub struct {
	handlers.Unimplemented
	mu    sync.Mutex
	Calls map[string][]any
}

var _ api.StrictServerInterface = (*Stub)(nil)

// New returns an empty stub.
func New() *Stub { return &Stub{Calls: map[string][]any{}} }

func (s *Stub) record(id string, req any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Calls == nil {
		s.Calls = map[string][]any{}
	}
	s.Calls[id] = append(s.Calls[id], req)
}

// CallsOf returns a copy of the requests recorded for an operationId.
func (s *Stub) CallsOf(id string) []any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]any(nil), s.Calls[id]...)
}

// GetLiveness answers 200.
func (s *Stub) GetLiveness(_ context.Context, req api.GetLivenessRequestObject) (api.GetLivenessResponseObject, error) {
	s.record("getLiveness", req)
	return api.GetLiveness200Response{}, nil
}

// CreateChannel answers 201 with a fixed receipt.
func (s *Stub) CreateChannel(_ context.Context, req api.CreateChannelRequestObject) (api.CreateChannelResponseObject, error) {
	s.record("createChannel", req)
	var body api.CreateChannel201JSONResponseBody
	if err := body.FromChannelReceipt(api.ChannelReceipt{Id: 12}); err != nil {
		return nil, err
	}
	return api.CreateChannel201JSONResponse{Body: body}, nil
}

// ListChannels answers 200 with an empty page.
func (s *Stub) ListChannels(_ context.Context, req api.ListChannelsRequestObject) (api.ListChannelsResponseObject, error) {
	s.record("listChannels", req)
	return api.ListChannels200JSONResponse{Body: api.ChannelPage{Items: []api.ChannelSummary{}}}, nil
}

// UpdateTask answers 200 with a fixed receipt.
func (s *Stub) UpdateTask(_ context.Context, req api.UpdateTaskRequestObject) (api.UpdateTaskResponseObject, error) {
	s.record("updateTask", req)
	var body api.UpdateTask200JSONResponseBody
	if err := body.FromRevisionReceipt(api.RevisionReceipt{Id: 301, Revision: 2}); err != nil {
		return nil, err
	}
	return api.UpdateTask200JSONResponse{Body: body}, nil
}

// SendMessage answers 201 with a fixed result.
func (s *Stub) SendMessage(_ context.Context, req api.SendMessageRequestObject) (api.SendMessageResponseObject, error) {
	s.record("sendMessage", req)
	return api.SendMessage201JSONResponse{Body: api.SendResult{Seq: 1042, CreatedAt: api.Time(time.Date(2026, 12, 6, 14, 3, 7, 123e6, time.UTC))}}, nil
}

// Whoami answers the principal's name, or unauthenticated when the context holds none.
func (s *Stub) Whoami(ctx context.Context, req api.WhoamiRequestObject) (api.WhoamiResponseObject, error) {
	s.record("whoami", req)
	p, ok := access.PrincipalFrom(ctx)
	if !ok {
		return nil, problem.New(problem.Unauthenticated, "No valid token was presented.")
	}
	return api.Whoami200JSONResponse{Body: api.WhoAmI{
		Id: p.IdentityID(), Name: p.Name(), Kind: api.WhoAmIKind(p.Kind()), Admin: p.Admin(), ExpiresAt: api.Time(p.TokenExpiresAt()),
	}}, nil
}

// RegisterClient answers 201 with a fixed registration.
func (s *Stub) RegisterClient(_ context.Context, req api.RegisterClientRequestObject) (api.RegisterClientResponseObject, error) {
	s.record("registerClient", req)
	return api.RegisterClient201JSONResponse{Body: fixedRegistration()}, nil
}

// UpdateClient answers 200 with a fixed registration.
func (s *Stub) UpdateClient(_ context.Context, req api.UpdateClientRequestObject) (api.UpdateClientResponseObject, error) {
	s.record("updateClient", req)
	return api.UpdateClient200JSONResponse{Body: fixedRegistration()}, nil
}

// RevokeToken answers 200.
func (s *Stub) RevokeToken(_ context.Context, req api.RevokeTokenRequestObject) (api.RevokeTokenResponseObject, error) {
	s.record("revokeToken", req)
	return api.RevokeToken200Response{}, nil
}

// IssueToken answers 200 with a fixed token.
func (s *Stub) IssueToken(_ context.Context, req api.IssueTokenRequestObject) (api.IssueTokenResponseObject, error) {
	s.record("issueToken", req)
	return api.IssueToken200JSONResponse{Body: api.TokenResponse{
		AccessToken: "amtok_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", ExpiresIn: 3600, TokenType: api.Bearer,
	}}, nil
}

func fixedRegistration() api.ClientRegistration {
	return api.ClientRegistration{
		ClientId:                "pai",
		ClientName:              "pai",
		GrantTypes:              []api.ClientRegistrationGrantTypes{api.ClientRegistrationGrantTypesClientCredentials},
		RegistrationAccessToken: "amreg_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		RegistrationClientUri:   "http://localhost/oauth/register/pai",
		TokenEndpointAuthMethod: api.ClientRegistrationTokenEndpointAuthMethodClientSecretBasic,
	}
}
