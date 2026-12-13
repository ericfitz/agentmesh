package identity

import (
	"context"
	"strings"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// GetAuthorizationServerMetadata returns the RFC 8414 OAuth 2.0 authorization
// server metadata document (identity-29, ADR 0005 Decisions 7 and 9).
func (h Handlers) GetAuthorizationServerMetadata(_ context.Context, _ api.GetAuthorizationServerMetadataRequestObject) (api.GetAuthorizationServerMetadataResponseObject, error) {
	dec, err := access.Decide(nil, "get_authorization_server_metadata", access.ServerFacts("get_authorization_server_metadata"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Access denied.")
	}
	issuer := strings.TrimRight(h.d.Settings.Issuer, "/")
	algs := []api.AuthorizationServerMetadataTokenEndpointAuthSigningAlgValuesSupported{
		api.AuthorizationServerMetadataTokenEndpointAuthSigningAlgValuesSupportedEdDSA,
		api.AuthorizationServerMetadataTokenEndpointAuthSigningAlgValuesSupportedES256,
	}
	body := api.AuthorizationServerMetadata{
		Issuer:               issuer,
		TokenEndpoint:        issuer + "/oauth/token",
		RegistrationEndpoint: issuer + "/oauth/register",
		RevocationEndpoint:   issuer + "/oauth/revoke",
		GrantTypesSupported: []api.AuthorizationServerMetadataGrantTypesSupported{
			api.AuthorizationServerMetadataGrantTypesSupportedClientCredentials,
		},
		TokenEndpointAuthMethodsSupported: []api.AuthorizationServerMetadataTokenEndpointAuthMethodsSupported{
			api.AuthorizationServerMetadataTokenEndpointAuthMethodsSupportedClientSecretBasic,
			api.AuthorizationServerMetadataTokenEndpointAuthMethodsSupportedPrivateKeyJwt,
		},
		TokenEndpointAuthSigningAlgValuesSupported: &algs,
	}
	return api.GetAuthorizationServerMetadata200JSONResponse{Body: body}, nil
}

// GetInfo returns the API version and enabled features (api-70, api-71).
func (h Handlers) GetInfo(_ context.Context, _ api.GetInfoRequestObject) (api.GetInfoResponseObject, error) {
	dec, err := access.Decide(nil, "get_info", access.ServerFacts("get_info"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Access denied.")
	}
	var body api.Info
	body.ApiVersion = api.V1
	body.Features.Inboxes = h.d.Settings.Access.Inboxes()
	body.Features.SemanticSearch = false
	body.Features.Registration = api.InfoFeaturesRegistration(h.d.Settings.Registration)
	return api.GetInfo200JSONResponse{Body: body}, nil
}
