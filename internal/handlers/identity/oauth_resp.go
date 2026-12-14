package identity

import (
	"context"
	"errors"
	"net/http"

	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/oauth"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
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

// oauthStoreError maps a retryable store error on an OAuth endpoint to 503
// temporarily_unavailable (api-01). Non-retryable errors return nil so the
// caller answers 500 application/problem+json as OpenAPI declares.
func oauthStoreError(d kit.Deps, err error) *oauth.Error {
	if err == nil {
		return nil
	}
	class := dialect.Other
	if d.DB != nil {
		class = d.DB.Class(err)
	} else if c, ok := dialect.ClassifyGo(err); ok {
		class = c
	}
	if class == dialect.Other && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		class = dialect.LostConnection
	}
	return oauth.Unavailable(class)
}
