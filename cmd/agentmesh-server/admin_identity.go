package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"strconv"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/handlers/identity"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

func runAdminIdentity(ctx context.Context, args, env []string, stdout, stderr io.Writer) int {
	if len(args) < 3 {
		return usageError(stderr, "missing admin verb for group: identity (want create, retire, reset-credential)")
	}
	switch args[2] {
	case "create":
		vals, msg := parseFlagSet("admin identity create", args, 3, flagSpec{
			required: []string{"name"},
			optional: []string{"scope", "jwks-file"},
		})
		if msg != "" {
			return usageError(stderr, msg)
		}
		return adminIdentityCreate(ctx, vals["config"], vals["name"], vals["scope"], vals["jwks-file"], env, stdout, stderr)
	case "retire":
		vals, msg := parseFlagSet("admin identity retire", args, 3, flagSpec{
			required: []string{"name"},
		})
		if msg != "" {
			return usageError(stderr, msg)
		}
		return adminIdentityRetire(ctx, vals["config"], vals["name"], env, stdout, stderr)
	case "reset-credential":
		vals, msg := parseFlagSet("admin identity reset-credential", args, 3, flagSpec{
			required: []string{"name"},
		})
		if msg != "" {
			return usageError(stderr, msg)
		}
		return adminIdentityReset(ctx, vals["config"], vals["name"], env, stdout, stderr)
	default:
		return usageError(stderr, "unknown admin verb: "+nameOr(args[2], 3)+" (want create, retire, reset-credential)")
	}
}

// adminIdentityCreate creates an agent identity (identity-60, identity-50,
// identity-67, log-05) using the same validation and lock order as the API:
// ScopeByName (plain read on tx) -> LockScope -> CreateAgent.
func adminIdentityCreate(ctx context.Context, cfgPath, idName, scopeName, jwksPath string, env []string, stdout, stderr io.Writer) int {
	const (
		cmd = "admin identity create"
		op  = "create_identity"
	)
	var errs []problem.MemberError
	// As the API records it: the target is the new identity's id, empty until
	// it exists, and the name goes in target_name.
	var nameAttrs []slog.Attr
	if name.Valid(idName) {
		nameAttrs = []slog.Attr{slog.String("target_name", idName)}
	} else {
		errs = append(errs, problem.MemberError{Member: "name", Reason: "invalid or reserved name"})
	}
	if scopeName != "" && !name.Valid(scopeName) {
		errs = append(errs, problem.MemberError{Member: "scope", Reason: "invalid or reserved name"})
	}
	method := string(api.CreateIdentityRequestTokenEndpointAuthMethodClientSecretBasic)
	var keys []credential.JWK
	if jwksPath != "" {
		method = string(api.CreateIdentityRequestTokenEndpointAuthMethodPrivateKeyJwt)
		var reason string
		keys, reason = loadJWKSFile(jwksPath)
		if reason != "" {
			errs = append(errs, problem.MemberError{Member: "jwks_file", Reason: reason})
		}
	}
	if len(errs) > 0 {
		return failHostProblem(ctx, stderr, cmd, op, "", nil, problem.Validation(errs...), 0, nameAttrs...)
	}

	db, ids, code := hostAdminStore(ctx, cfgPath, env, cmd, stderr)
	if db == nil {
		return code
	}
	defer func() { _ = db.Close() }()

	txCtx, cancel := context.WithTimeout(ctx, hostAdminTxTimeout)
	defer cancel()

	var created identities.CreatedAgent
	err := db.InTx(txCtx, func(tx *sql.Tx) error {
		created = identities.CreatedAgent{}
		scopePtr, serr := resolveScope(txCtx, tx, ids, scopeName)
		if serr != nil {
			return serr
		}
		var cerr error
		created, cerr = ids.CreateAgent(txCtx, tx, identities.NewAgent{
			Name:     idName,
			ScopeID:  scopePtr,
			Method:   method,
			Keys:     keys,
			RegToken: true,
		})
		if errors.Is(cerr, identities.ErrBadInput) {
			return problem.Validation(problem.MemberError{Member: "name", Reason: "invalid or reserved name"})
		}
		return cerr
	})
	if err != nil {
		var allocID int64
		target := ""
		if errors.Is(err, store.ErrCommitUnknown) && created.View.ID() > 0 {
			allocID = created.View.ID()
			target = strconv.FormatInt(allocID, 10)
		}
		return failHostProblem(txCtx, stderr, cmd, op, target, db, err, allocID, nameAttrs...)
	}

	hostAudit(ctx, stderr, op, strconv.FormatInt(created.View.ID(), 10), "ok", nameAttrs...)
	const secretLost = "committed, but failed writing credentials to stdout; the secret and registration access token were not printed and cannot be recovered (run 'agentmesh-server admin identity reset-credential' to issue a new credential)"
	return writeJSON(stdout, stderr, cmd, identity.ToAPICreatedIdentity(created), secretLost)
}

// adminIdentityReset revokes an agent's credentials, registration access token,
// server tokens, and earlier unspent reset tokens, issuing a single-use reset
// enrollment token (identity-60, identity-52, log-05).
//
// Lock order after hostIdentityCommand's: LockForReset (admins no-op + bound
// reset enroll_tokens) -> idrow.Lock(target) -> ResetCredential (passing the
// locked view).
func adminIdentityReset(ctx context.Context, cfgPath, idName string, env []string, stdout, stderr io.Writer) int {
	const cmd = "admin identity reset-credential"
	var (
		tok    identities.EnrollToken
		rawTok secret.String
	)
	code := hostIdentityCommand(ctx, cfgPath, idName, cmd, "reset_credential", env, stderr,
		func(ctx context.Context, tx *sql.Tx, db *store.DB, ids *identities.Store, id int64) (int64, error) {
			if err := ids.LockForReset(ctx, tx, id); err != nil {
				return 0, err
			}
			locked, err := idrow.Lock(ctx, tx, db.Dialect(), id)
			if err != nil {
				return 0, err
			}
			tok, rawTok, err = ids.ResetCredential(ctx, tx, locked)
			return tok.ID, err
		})
	if code != exitOK {
		return code
	}
	const secretLost = "committed, but failed writing enrollment token to stdout; the token was not printed and cannot be recovered (run 'agentmesh-server admin identity reset-credential' again to issue a replacement)"
	return writeJSON(stdout, stderr, cmd, identity.ToAPIResetCredentialResult(tok, rawTok), secretLost)
}

// adminIdentityRetire permanently retires an identity and revokes all of its
// credentials, registration access tokens, server tokens, bound enrollment
// tokens, sessions, subscriptions, and inbox in one transaction (identity-60,
// identity-51, identity-57, identity-07, identity-43 host exemption, log-05).
//
// Lock order after hostIdentityCommand's: LockForRetire (admins no-op + bound
// enroll_tokens; refuses if !found) -> idrow.Lock(target) ->
// Retire(tx, locked, host=true) -> RecordByID (on tx).
func adminIdentityRetire(ctx context.Context, cfgPath, idName string, env []string, stdout, stderr io.Writer) int {
	const cmd = "admin identity retire"
	var rec identities.Record
	changed := slog.Bool("changed", false)
	code := hostIdentityCommand(ctx, cfgPath, idName, cmd, "retire_identity", env, stderr,
		func(ctx context.Context, tx *sql.Tx, db *store.DB, ids *identities.Store, id int64) (int64, error) {
			found, err := ids.LockForRetire(ctx, tx, id)
			if err != nil {
				return 0, err
			}
			if !found {
				return 0, ports.ErrNotFound
			}
			locked, err := idrow.Lock(ctx, tx, db.Dialect(), id)
			if err != nil {
				return 0, err
			}
			_, chg, err := ids.Retire(ctx, tx, locked, true)
			if err != nil {
				return 0, err
			}
			changed = slog.Bool("changed", chg)
			rec, err = ids.RecordByID(ctx, tx, locked.ID())
			return 0, err
		}, &changed)
	if code != exitOK {
		return code
	}
	return writeJSON(stdout, stderr, cmd, identity.ToAPIIdentity(rec), "")
}
