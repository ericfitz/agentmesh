package identity

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/oauth"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// UpdateClient implements RFC 7592 credential rotation authorized by the
// registration access token (identity-25, identity-67, identity-20, api-32,
// log-05).
func (h Handlers) UpdateClient(ctx context.Context, req api.UpdateClientRequestObject) (api.UpdateClientResponseObject, error) {
	clientID := string(req.ClientId)
	addr := middleware.SourceAddressFrom(ctx)
	if h.s.Attempts != nil && addr != "" {
		if ra, blocked := h.s.Attempts.Blocked(clientID, addr); blocked {
			return nil, oauth.TooManyRequests(ra)
		}
	}
	if h.d.DB == nil || h.s.Identities == nil {
		return nil, problem.New(problem.Internal, problem.DetailInternal)
	}

	presented := oauth.From(ctx)
	var (
		regView access.RegTokenView
		err     error
	)
	if !presented.Basic && !presented.Bearer.IsZero() {
		regView, err = h.s.Identities.LookupRegToken(ctx, h.d.DB.SQL(), presented.Bearer.Reveal())
		if err != nil {
			return nil, oauth.StoreError(h.d.DB, err)
		}
	}

	var target access.IdentityView
	if name.ValidComponent(clientID) {
		target, err = idrow.ViewByName(ctx, h.d.DB.SQL(), h.d.DB.Dialect(), clientID)
		if err != nil && !errors.Is(err, ports.ErrNotFound) {
			return nil, oauth.StoreError(h.d.DB, err)
		}
		if errors.Is(err, ports.ErrNotFound) {
			target = access.IdentityView{}
		}
	}

	dec, err := access.Decide(nil, "update_client", access.ClientUpdateFacts("update_client", target, regView))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		if h.s.Attempts != nil && addr != "" {
			h.s.Attempts.Fail(clientID, addr)
		}
		return nil, oauth.InvalidClient()
	}

	// log-05 / ADR 0005 Decision 34: audit every post-gate attempt by an
	// authorized caller with its outcome, excluding in-transaction auth
	// refusals (ErrTokenInvalid) where the caller's token is no longer valid.
	auditOutcome := string(problem.Internal)
	var auditAttrs []slog.Attr
	defer func() {
		if auditOutcome == "" {
			return
		}
		attrs := make([]slog.Attr, 0, 1+len(auditAttrs))
		attrs = append(attrs, slog.Int64("target_identity_id", target.ID()))
		attrs = append(attrs, auditAttrs...)
		kit.Audit(ctx, h.d.Log, "update_client", target.Name(), auditOutcome, attrs...)
	}()

	// Decode JSON strictly from oauth.Body(ctx), never the generated request body.
	var body api.ClientUpdateRequest
	if oerr := oauth.DecodeJSON(oauth.Body(ctx), &body); oerr != nil {
		auditOutcome = oerr.Code
		return oauthErr(ctx, oerr), nil
	}

	if body.ClientId != clientID {
		oerr := oauth.InvalidClientMetadata()
		auditOutcome = oerr.Code
		return oauthErr(ctx, oerr), nil
	}
	if body.ClientName != nil && *body.ClientName != target.Name() {
		oerr := oauth.InvalidClientMetadata()
		auditOutcome = oerr.Code
		return oauthErr(ctx, oerr), nil
	}

	method := ""
	if body.TokenEndpointAuthMethod != nil {
		switch string(*body.TokenEndpointAuthMethod) {
		case authMethodSecret, authMethodJWT:
			method = string(*body.TokenEndpointAuthMethod)
		default:
			oerr := oauth.InvalidClientMetadata()
			auditOutcome = oerr.Code
			return oauthErr(ctx, oerr), nil
		}
	}

	var keys []credential.JWK
	if body.Jwks != nil {
		if len(body.Jwks.Keys) == 0 {
			oerr := oauth.InvalidClientMetadata()
			auditOutcome = oerr.Code
			return oauthErr(ctx, oerr), nil
		}
		for _, k := range body.Jwks.Keys {
			if (k.Kid != nil && *k.Kid == "") || (k.Y != nil && *k.Y == "") {
				oerr := oauth.InvalidClientMetadata()
				auditOutcome = oerr.Code
				return oauthErr(ctx, oerr), nil
			}
		}
		keys = apiJWKsToCredential(body.Jwks)
	}

	hook.Reach(ctx, "identity.update_client.before_lock")

	var rotated identities.CreatedAgent
	txErr := h.d.DB.InTx(ctx, func(tx *sql.Tx) error {
		v, lerr := idrow.LockLive(ctx, tx, h.d.DB.Dialect(), target.ID())
		if errors.Is(lerr, ports.ErrNotFound) || errors.Is(lerr, ports.ErrRetired) {
			return identities.ErrTokenInvalid
		}
		if lerr != nil {
			return lerr
		}
		var rerr error
		rotated, rerr = h.s.Identities.RotateCredential(ctx, tx, v.ID(), presented.Bearer, method, keys)
		return rerr
	})
	if txErr != nil {
		switch {
		case errors.Is(txErr, identities.ErrTokenInvalid):
			auditOutcome = ""
			h.failAttempt(clientID, addr)
			return oauthErr(ctx, oauth.InvalidClient()), nil
		case errors.Is(txErr, identities.ErrMethodFixed),
			errors.Is(txErr, identities.ErrBadInput),
			errors.Is(txErr, credential.ErrBadKeys):
			oerr := oauth.InvalidClientMetadata()
			auditOutcome = oerr.Code
			return oauthErr(ctx, oerr), nil
		}
		if oerr := oauthStoreError(h.d, txErr); oerr != nil {
			auditOutcome = oerr.Code
			return oauthErr(ctx, oerr), nil
		}
		return nil, txErr
	}

	actualMethod := authMethodSecret
	if rotated.Secret.IsZero() {
		actualMethod = authMethodJWT
	}
	auditOutcome = "ok"
	auditAttrs = append(auditAttrs, slog.String("auth_method", actualMethod))

	issuer := strings.TrimRight(h.d.Settings.Issuer, "/")
	resp := api.ClientRegistration{
		ClientId:                rotated.View.Name(),
		ClientName:              rotated.View.Name(),
		TokenEndpointAuthMethod: api.ClientRegistrationTokenEndpointAuthMethod(actualMethod),
		GrantTypes:              []api.ClientRegistrationGrantTypes{api.ClientRegistrationGrantTypesClientCredentials},
		RegistrationAccessToken: rotated.RegToken.Reveal(),
		RegistrationClientUri:   issuer + "/oauth/register/" + rotated.View.Name(),
	}
	if actualMethod == authMethodSecret {
		sec := rotated.Secret.Reveal()
		exp := 0
		resp.ClientSecret = &sec
		resp.ClientSecretExpiresAt = &exp
	} else {
		resp.Jwks = credentialJWKsToAPI(keys)
	}
	return api.UpdateClient200JSONResponse{Body: resp}, nil
}

// RevokeToken implements RFC 7009 token revocation (identity-26, identity-23,
// identity-28, api-32).
func (h Handlers) RevokeToken(ctx context.Context, _ api.RevokeTokenRequestObject) (api.RevokeTokenResponseObject, error) {
	form := oauth.Form(ctx)
	addr := middleware.SourceAddressFrom(ctx)
	presented := oauth.From(ctx)

	_, hasClientID := form["client_id"]
	_, hasAssertion := form["client_assertion"]
	_, hasAssertionType := form["client_assertion_type"]
	hasClientAuth := presented.Basic || !presented.Bearer.IsZero() || hasClientID || hasAssertion || hasAssertionType

	if hasClientAuth {
		if h.s.Auth == nil {
			return nil, problem.New(problem.Internal, problem.DetailInternal)
		}
		client, err := h.s.Auth.Client(ctx, form, addr)
		if err != nil {
			if oerr, ok := errors.AsType[*oauth.Error](err); ok && oerr != nil {
				return nil, oerr
			}
			if errors.Is(err, oauth.ErrClient) {
				return nil, oauth.InvalidClient()
			}
			return nil, oauth.StoreError(h.d.DB, err)
		}
		// Best-effort bounded purge of expired assertion JTIs in its own
		// transaction after a private_key_jwt assertion was recorded.
		if client.Method == authMethodJWT && h.s.Identities != nil {
			if _, perr := h.s.Identities.PurgeJTIs(ctx); perr != nil && h.d.Log != nil {
				class := dialect.Other
				if h.d.DB != nil {
					class = h.d.DB.Class(perr)
				}
				h.d.Log.LogAttrs(ctx, slog.LevelWarn, "jti purge failed",
					slog.String("request_id", middleware.RequestIDFrom(ctx)),
					slog.String("error_class", class.String()))
			}
		}
	}

	rawToken := form["token"]
	if rawToken == "" {
		return nil, oauth.InvalidRequest()
	}
	if hint, ok := form["token_type_hint"]; ok && hint != "access_token" {
		return nil, oauth.InvalidRequest()
	}

	if h.d.DB == nil || h.s.Tokens == nil {
		return nil, problem.New(problem.Internal, problem.DetailInternal)
	}

	var (
		tokView access.ServerTokenView
		tokHash string
		err     error
	)
	if credential.WellFormed(credential.ServerToken, rawToken) {
		tokHash = credential.Hash(rawToken)
		tokView, err = h.s.Tokens.View(ctx, h.d.DB.SQL(), tokHash)
		if err != nil {
			return nil, oauth.StoreError(h.d.DB, err)
		}
	}

	dec, err := access.Decide(nil, "revoke_token", access.RevocationFacts("revoke_token", tokView))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, oauth.RevokeNoop()
	}

	txErr := h.d.DB.InTx(ctx, func(tx *sql.Tx) error {
		_, derr := h.s.Tokens.Delete(ctx, tx, tokHash)
		return derr
	})
	if txErr != nil {
		if oerr := oauthStoreError(h.d, txErr); oerr != nil {
			return oauthErr(ctx, oerr), nil
		}
		return nil, txErr
	}

	return api.RevokeToken200Response{}, nil
}
