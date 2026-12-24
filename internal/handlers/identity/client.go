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
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/oauth"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// UpdateClient implements RFC 7592 credential rotation authorized by a valid
// registration access token (identity-25, identity-67, identity-72,
// identity-20, api-32, log-05).
//
// Client rule (identity-25, identity-72): a client keeps the registration
// access token it sent until the new credential has worked once, and repeats
// the update with that token when the update fails, is not answered, or
// returns a credential that is then refused.
func (h Handlers) UpdateClient(ctx context.Context, req api.UpdateClientRequestObject) (api.UpdateClientResponseObject, error) {
	clientID := string(req.ClientId)
	addr := middleware.SourceAddressFrom(ctx)
	if h.s.Attempts != nil {
		// As in RegisterClient: never run without the failed-attempt limit.
		if addr == "" {
			return nil, errors.New("identity: no source address for the attempt limit")
		}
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
			if oerr := oauth.StoreError(ctx, h.d.DB, h.d.Log, "update_client", err); oerr != nil {
				return nil, oerr
			}
			return nil, err
		}
	}

	var target access.IdentityView
	if name.ValidComponent(clientID) {
		target, err = idrow.ViewByName(ctx, h.d.DB.SQL(), h.d.DB.Dialect(), clientID)
		if err != nil && !errors.Is(err, ports.ErrNotFound) {
			if oerr := oauth.StoreError(ctx, h.d.DB, h.d.Log, "update_client", err); oerr != nil {
				return nil, oerr
			}
			return nil, err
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
		if h.s.Attempts != nil {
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
		attrs = append(attrs, slog.String("target_name", target.Name()))
		attrs = append(attrs, auditAttrs...)
		kit.Audit(ctx, h.d.Log, "update_client", strconv.FormatInt(target.ID(), 10), auditOutcome, attrs...)
	}()

	// The body the oauth middleware checked, never the generated request body.
	var body api.ClientUpdateRequest
	if oerr := oauth.DecodeBody(ctx, &body); oerr != nil {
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
		keys = APIToCredentialJWKs(body.Jwks)
	}

	if !middleware.AcquireClient(ctx, target.ID()) {
		oerr := oauth.TooManyRequests(time.Second)
		auditOutcome = oerr.Code
		return oauthErr(ctx, oerr), nil
	}

	hook.Reach(ctx, "identity.update_client.before_lock")

	var rotated identities.RotatedAgent
	txErr := h.d.DB.InTx(ctx, func(tx *sql.Tx) error {
		// Reset per attempt so a retry cannot carry stale Decision 47 state
		// from an earlier attempt whose RotateCredential succeeded before a
		// later error.
		rotated = identities.RotatedAgent{}
		v, lerr := idrow.LockLive(ctx, tx, h.d.DB.Dialect(), target.ID())
		if errors.Is(lerr, ports.ErrNotFound) || errors.Is(lerr, ports.ErrRetired) {
			return identities.ErrTokenInvalid
		}
		if lerr != nil {
			return lerr
		}
		var rerr error
		rotated, rerr = h.s.Identities.RotateCredential(ctx, tx, v.ID(), presented.Bearer, method, keys, h.d.Settings.RegistrationTokenGrace)
		return rerr
	})
	if txErr != nil {
		var resp api.UpdateClientResponseObject
		var err error
		auditOutcome, auditAttrs, resp, err = h.updateTxError(ctx, clientID, addr, rotated.TokenSource, txErr)
		return resp, err
	}

	actualMethod := authMethodSecret
	if rotated.Secret.IsZero() {
		actualMethod = authMethodJWT
	}
	auditOutcome = "ok"
	auditAttrs = append(auditAttrs,
		slog.String("auth_method", actualMethod),
		slog.String("reg_token_source", string(rotated.TokenSource)))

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

// updateTxError maps an UpdateClient transaction error into its audit outcome,
// audit attributes (commit_unknown and, when RotateCredential returned before
// an unknown commit outcome, reg_token_source per ADR 0005 Decisions 46 & 47),
// and OAuth/problem response. Shaped so unit tests exercise it without a store.
func (h Handlers) updateTxError(
	ctx context.Context,
	clientID, addr string,
	tokenSource identities.RegTokenSource,
	txErr error,
) (auditOutcome string, auditAttrs []slog.Attr, resp api.UpdateClientResponseObject, err error) {
	switch {
	case errors.Is(txErr, identities.ErrTokenInvalid):
		h.failAttempt(clientID, addr)
		return "", nil, oauthErr(ctx, oauth.InvalidClient()), nil
	case errors.Is(txErr, identities.ErrMethodFixed),
		errors.Is(txErr, identities.ErrBadInput),
		errors.Is(txErr, credential.ErrBadKeys):
		oerr := oauth.InvalidClientMetadata()
		return oerr.Code, nil, oauthErr(ctx, oerr), nil
	}
	oerr := oauth.StoreError(ctx, h.d.DB, h.d.Log, "update_client", txErr)
	var attrs []slog.Attr
	if errors.Is(txErr, store.ErrCommitUnknown) {
		attrs = append(attrs, slog.Bool("commit_unknown", true))
		if tokenSource != "" {
			attrs = append(attrs, slog.String("reg_token_source", string(tokenSource)))
		}
	}
	if oerr != nil {
		return oerr.Code, attrs, oauthErr(ctx, oerr), nil
	}
	return string(problem.Internal), attrs, nil, txErr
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
		// ADR 0005 Decision 27: Auth.Client records the assertion's jti on
		// both /oauth/token and /oauth/revoke, while PurgeJTIs runs on the
		// token endpoint only.
		if _, err := h.s.Auth.Client(ctx, form, addr); err != nil {
			if oerr, ok := errors.AsType[*oauth.Error](err); ok && oerr != nil {
				return nil, oerr
			}
			if errors.Is(err, oauth.ErrClient) {
				return nil, oauth.InvalidClient()
			}
			if oerr := oauth.StoreError(ctx, h.d.DB, h.d.Log, "revoke_token", err); oerr != nil {
				return nil, oerr
			}
			return nil, err
		}
	}

	rawToken := form["token"]
	if rawToken == "" {
		return nil, oauth.InvalidRequest()
	}
	// RFC 7009 section 2.2 / ADR 0005 Decision 50: any token_type_hint within
	// oauth.Decode's 64-byte form bound (empty included) is ignored and the
	// token is looked up as an access token. Hints over the bound were already
	// refused with 400 invalid_request by oauth.Decode.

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
			if oerr := oauth.StoreError(ctx, h.d.DB, h.d.Log, "revoke_token", err); oerr != nil {
				return nil, oerr
			}
			return nil, err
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
		if oerr := oauth.StoreError(ctx, h.d.DB, h.d.Log, "revoke_token", txErr); oerr != nil {
			return oauthErr(ctx, oerr), nil
		}
		return nil, txErr
	}

	return api.RevokeToken200Response{}, nil
}
