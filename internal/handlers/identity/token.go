package identity

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/oauth"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

const (
	grantClientCredentials = "client_credentials"
	grantTokenExchange     = "urn:ietf:params:oauth:grant-type:token-exchange" //nolint:gosec // RFC 8693 grant type URI, not a credential
)

// IssueToken implements the OAuth 2.0 token endpoint for client_credentials
// (identity-21, identity-22, identity-24, identity-03, identity-08, api-01,
// api-13, api-32).
func (h Handlers) IssueToken(ctx context.Context, _ api.IssueTokenRequestObject) (api.IssueTokenResponseObject, error) {
	dec, err := access.Decide(nil, "issue_token", access.ServerFacts("issue_token"))
	if err != nil {
		return nil, kit.Problem(h.d, err)
	}
	if !dec.Allowed() {
		return nil, problem.New(dec.Code(), "Access denied.")
	}

	// Read strictly from oauth.Form(ctx), never the generated body or r.Form.
	form := oauth.Form(ctx)

	// Token exchange inputs are unimplemented in part 2 (api-13): answer 501
	// naming the input regardless of client credentials and create no token.
	if form["grant_type"] == grantTokenExchange {
		return nil, problem.NotImplementedInput("issue_token", "grant_type", grantTokenExchange)
	}
	if _, ok := form["subject_token"]; ok {
		return nil, problem.NotImplementedInput("issue_token", "subject_token", "")
	}
	if _, ok := form["subject_token_type"]; ok {
		return nil, problem.NotImplementedInput("issue_token", "subject_token_type", "")
	}

	gt := form["grant_type"]
	if gt == "" {
		return oauthErr(ctx, oauth.InvalidRequest()), nil
	}
	if gt != grantClientCredentials {
		return oauthErr(ctx, oauth.UnsupportedGrantType()), nil
	}

	if h.s.Auth == nil {
		return nil, problem.New(problem.Internal, problem.DetailInternal)
	}

	addr := middleware.SourceAddressFrom(ctx)
	client, err := h.s.Auth.Client(ctx, form, addr)
	if err != nil {
		if oerr, ok := errors.AsType[*oauth.Error](err); ok && oerr != nil {
			return oauthErr(ctx, oerr), nil
		}
		if errors.Is(err, oauth.ErrClient) {
			return oauthErr(ctx, oauth.InvalidClient()), nil
		}
		if oerr := oauth.StoreError(ctx, h.d.DB, h.d.Log, "issue_token", err); oerr != nil {
			return oauthErr(ctx, oerr), nil
		}
		return nil, err
	}

	if h.d.DB == nil || h.s.Identities == nil || h.s.Tokens == nil {
		return nil, problem.New(problem.Internal, problem.DetailInternal)
	}

	if !middleware.AcquireClient(ctx, client.View.ID()) {
		return oauthErr(ctx, oauth.TooManyRequests(time.Second)), nil
	}

	// Best-effort bounded purge of expired assertion JTIs in its own transaction
	// (only after a private_key_jwt assertion was verified and recorded).
	if client.Method == authMethodJWT {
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

	hook.Reach(ctx, "identity.token.before_lock")

	rawTok, tokHash, err := credential.New(credential.ServerToken)
	if err != nil {
		return nil, problem.New(problem.Internal, problem.DetailInternal)
	}

	lifetime := h.d.Settings.AgentTokenLifetime
	if lifetime <= 0 {
		return nil, errors.New("identity: agent token lifetime is not configured")
	}

	txErr := h.d.DB.InTx(ctx, func(tx *sql.Tx) error {
		v, lerr := idrow.LockLive(ctx, tx, h.d.DB.Dialect(), client.View.ID())
		if errors.Is(lerr, ports.ErrNotFound) || errors.Is(lerr, ports.ErrRetired) {
			return oauth.ErrClient
		}
		if lerr != nil {
			return lerr
		}
		cred, cerr := h.s.Identities.ValidCredential(ctx, tx, v.ID())
		if errors.Is(cerr, ports.ErrNotFound) || (cerr == nil && cred.ID != client.CredentialID) {
			return oauth.ErrClient
		}
		if cerr != nil {
			return cerr
		}
		// identity-72 (ADR 0005 Decision 42): issuing a server token to a
		// client_secret_basic secret proves the update response arrived and
		// ends every open registration access token grace window, regardless
		// of this replica's grace setting. Runs for every secret client after
		// authentication and the locked credential check so statement count
		// never depends on whether a window is open (identity-21); never runs
		// for private_key_jwt.
		if client.Method == authMethodSecret {
			if eerr := h.s.Identities.EndRegTokenGrace(ctx, tx, v.ID()); eerr != nil {
				return eerr
			}
		}
		_, _, ierr := h.s.Tokens.Insert(ctx, tx, v.ID(), tokHash, lifetime)
		return ierr
	})
	if txErr != nil {
		if errors.Is(txErr, oauth.ErrClient) {
			return oauthErr(ctx, oauth.InvalidClient()), nil
		}
		if oerr := oauth.StoreError(ctx, h.d.DB, h.d.Log, "issue_token", txErr); oerr != nil {
			return oauthErr(ctx, oerr), nil
		}
		return nil, txErr
	}

	return api.IssueToken200JSONResponse{
		Body: api.TokenResponse{
			AccessToken: rawTok.Reveal(),
			TokenType:   api.Bearer,
			ExpiresIn:   int(lifetime / time.Second),
		},
	}, nil
}
