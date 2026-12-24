package identity

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/oauth"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
)

const (
	authMethodSecret = "client_secret_basic" //nolint:gosec // OAuth 2.0 auth method name, not a secret
	authMethodJWT    = "private_key_jwt"     //nolint:gosec // OAuth 2.0 auth method name, not a secret
)

func credentialJWKsToAPI(keys []credential.JWK) *api.Jwks {
	out := make([]api.Jwk, len(keys))
	for i, k := range keys {
		j := api.Jwk{
			Kty: api.JwkKty(k.Kty),
			Crv: api.JwkCrv(k.Crv),
			X:   k.X,
		}
		if k.Alg != "" {
			alg := api.JwkAlg(k.Alg)
			j.Alg = &alg
		}
		if k.Kid != "" {
			kid := k.Kid
			j.Kid = &kid
		}
		if k.Y != "" {
			y := k.Y
			j.Y = &y
		}
		out[i] = j
	}
	return &api.Jwks{Keys: out}
}

func (h Handlers) failAttempt(clientID, addr string) {
	if h.s.Attempts != nil {
		h.s.Attempts.Fail(clientID, addr)
	}
}

// RegisterClient implements RFC 7591 dynamic client registration
// (identity-10 to identity-14, identity-52, identity-67, access-34, log-05).
func (h Handlers) RegisterClient(ctx context.Context, _ api.RegisterClientRequestObject) (api.RegisterClientResponseObject, error) {
	dec, err := access.Decide(nil, "register_client", access.ServerFacts("register_client"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Access denied.")
	}

	addr := middleware.SourceAddressFrom(ctx)
	if h.s.Attempts != nil {
		// An empty address means AddressLimit is not in the chain: never run
		// an authentication endpoint without the failed-attempt limit (api-32).
		if addr == "" {
			return nil, errors.New("identity: no source address for the attempt limit")
		}
		if ra, blocked := h.s.Attempts.Blocked("", addr); blocked {
			return oauthErr(ctx, oauth.TooManyRequests(ra)), nil
		}
	}

	// Read Authorization only from oauth.From(ctx), never the generated header param.
	presented := oauth.From(ctx)
	if presented.Basic {
		h.failAttempt("", addr)
		return oauthErr(ctx, oauth.InvalidClient()), nil
	}

	// The enrollment token is judged before the metadata (api-13), so a bad
	// token is charged as a failed attempt whatever the body holds. Register
	// rechecks it in the transaction before spending it.
	if presented.Bearer.IsZero() {
		if h.d.Settings.Registration == identities.ModeEnrollment {
			return h.registerTxError(ctx, addr, "", 0, "", false, identities.ErrTokenRequired)
		}
	} else {
		if h.d.DB == nil || h.s.Identities == nil {
			return nil, problem.New(problem.Internal, problem.DetailInternal)
		}
		token, err := h.s.Identities.PeekEnrollToken(ctx, h.d.DB.SQL(), presented.Bearer.Reveal())
		if err != nil {
			return h.registerTxError(ctx, addr, "", 0, "", false, err)
		}
		if token.Replaces && token.IdentityID != nil && !middleware.AcquireClient(ctx, *token.IdentityID) {
			return oauthErr(ctx, oauth.TooManyRequests(time.Second)), nil
		}
	}

	// The body the oauth middleware checked, never the generated request body.
	var body api.RegistrationRequest
	if oerr := oauth.DecodeBody(ctx, &body); oerr != nil {
		return oauthErr(ctx, oerr), nil
	}

	method := authMethodSecret
	if body.TokenEndpointAuthMethod != nil {
		switch string(*body.TokenEndpointAuthMethod) {
		case authMethodSecret, authMethodJWT:
			method = string(*body.TokenEndpointAuthMethod)
		default:
			return oauthErr(ctx, oauth.InvalidClientMetadata()), nil
		}
	}

	var keys []credential.JWK
	switch method {
	case authMethodSecret:
		if body.Jwks != nil {
			return oauthErr(ctx, oauth.InvalidClientMetadata()), nil
		}
	case authMethodJWT:
		if body.Jwks == nil {
			return oauthErr(ctx, oauth.InvalidClientMetadata()), nil
		}
		for _, k := range body.Jwks.Keys {
			if (k.Kid != nil && *k.Kid == "") || (k.Y != nil && *k.Y == "") {
				return oauthErr(ctx, oauth.InvalidClientMetadata()), nil
			}
		}
		keys = APIToCredentialJWKs(body.Jwks)
	}

	if h.d.DB == nil || h.s.Identities == nil {
		return nil, problem.New(problem.Internal, problem.DetailInternal)
	}

	reg := identities.Registration{
		Name:   body.ClientName,
		Method: method,
		Keys:   keys,
		Token:  presented.Bearer,
	}

	hook.Reach(ctx, "identity.register.before_lock")
	var out identities.Registered
	txErr := h.d.DB.InTx(ctx, func(tx *sql.Tx) error {
		var rerr error
		out, rerr = h.s.Identities.Register(ctx, tx, reg, h.d.Settings.Registration)
		return rerr
	})
	if txErr != nil {
		return h.registerTxError(ctx, addr, method, out.Agent.View.ID(), out.Agent.View.Name(), out.Replaced, txErr)
	}

	kit.Audit(ctx, h.d.Log, "register_client", strconv.FormatInt(out.Agent.View.ID(), 10), "ok",
		slog.String("target_name", out.Agent.View.Name()),
		slog.String("auth_method", method),
		slog.Bool("replaced", out.Replaced))

	issuer := strings.TrimRight(h.d.Settings.Issuer, "/")
	resp := api.ClientRegistration{
		ClientId:                out.Agent.View.Name(),
		ClientName:              out.Agent.View.Name(),
		TokenEndpointAuthMethod: api.ClientRegistrationTokenEndpointAuthMethod(method),
		GrantTypes:              []api.ClientRegistrationGrantTypes{api.ClientRegistrationGrantTypesClientCredentials},
		RegistrationAccessToken: out.Agent.RegToken.Reveal(),
		RegistrationClientUri:   issuer + "/oauth/register/" + out.Agent.View.Name(),
	}
	if method == authMethodSecret {
		sec := out.Agent.Secret.Reveal()
		exp := 0
		resp.ClientSecret = &sec
		resp.ClientSecretExpiresAt = &exp
	} else {
		resp.Jwks = credentialJWKsToAPI(keys)
	}
	return api.RegisterClient201JSONResponse{Body: resp}, nil
}

// registerTxError maps a Register transaction error to its OAuth/problem
// response and emits one register_client audit line with commit_unknown=true
// when—and only when—txErr wraps store.ErrCommitUnknown (#132). It takes only
// validated non-secret metadata from the store result, never secrets.
func (h Handlers) registerTxError(ctx context.Context, addr, method string, targetID int64, targetName string, replaced bool, txErr error) (api.RegisterClientResponseObject, error) {
	switch {
	case errors.Is(txErr, identities.ErrTokenInvalid), errors.Is(txErr, identities.ErrTokenRequired):
		h.failAttempt("", addr)
		return oauthErr(ctx, oauth.InvalidClient()), nil
	case errors.Is(txErr, identities.ErrNameTaken):
		return oauthErr(ctx, oauth.ConflictMetadata()), nil
	case errors.Is(txErr, identities.ErrNameReserved),
		errors.Is(txErr, identities.ErrTokenName),
		errors.Is(txErr, identities.ErrMethodFixed),
		errors.Is(txErr, identities.ErrBadInput),
		errors.Is(txErr, identities.ErrScopeNotOpen),
		errors.Is(txErr, credential.ErrBadKeys):
		return oauthErr(ctx, oauth.InvalidClientMetadata()), nil
	}
	oerr := oauth.StoreError(ctx, h.d.DB, h.d.Log, "register_client", txErr)
	if errors.Is(txErr, store.ErrCommitUnknown) {
		attrs := []slog.Attr{
			slog.Bool("commit_unknown", true),
			slog.String("auth_method", method),
			slog.Bool("replaced", replaced),
		}
		target := ""
		if targetID > 0 { // the id and the name come from one view
			target = strconv.FormatInt(targetID, 10)
			attrs = append(attrs, slog.String("target_name", targetName))
		}
		// oauth.StoreError always returns non-nil 503 temporarily_unavailable for store.ErrCommitUnknown.
		kit.Audit(ctx, h.d.Log, "register_client", target, oerr.Code, attrs...)
	}
	if oerr != nil {
		return oauthErr(ctx, oerr), nil
	}
	// Unexpected: the response error handler logs its type and answers 500.
	return nil, txErr
}
