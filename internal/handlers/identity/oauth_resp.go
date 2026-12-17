package identity

import (
	"context"
	"net/http"

	"github.com/ericfitz/agentmesh/internal/oauth"
)

// oauthErrorResponse writes an RFC 6749 JSON error body (with Cache-Control:
// no-store, Retry-After, and access-log error code tracking via oauth.Write)
// while implementing the generated OAuth ResponseObject interfaces.
type oauthErrorResponse struct {
	ctx context.Context
	err *oauth.Error
}

func oauthErr(ctx context.Context, err *oauth.Error) oauthErrorResponse {
	return oauthErrorResponse{ctx: ctx, err: err}
}

func (r oauthErrorResponse) write(w http.ResponseWriter) error {
	oauth.Write(w, new(http.Request).WithContext(r.ctx), r.err)
	return nil
}

func (r oauthErrorResponse) VisitRegisterClientResponse(w http.ResponseWriter) error {
	return r.write(w)
}

func (r oauthErrorResponse) VisitUpdateClientResponse(w http.ResponseWriter) error {
	return r.write(w)
}

func (r oauthErrorResponse) VisitIssueTokenResponse(w http.ResponseWriter) error {
	return r.write(w)
}

func (r oauthErrorResponse) VisitRevokeTokenResponse(w http.ResponseWriter) error {
	return r.write(w)
}
