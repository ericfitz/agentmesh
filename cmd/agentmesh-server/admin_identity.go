package main

import (
	"context"
	"database/sql"
	"errors"
	"io"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/handlers/identity"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

func runAdminIdentity(ctx context.Context, args, env []string, stdout, stderr io.Writer) int {
	if len(args) < 3 {
		return usageError(stderr, "missing admin verb for group: identity (want create, reset-credential)")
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
	case "reset-credential":
		vals, msg := parseFlagSet("admin identity reset-credential", args, 3, flagSpec{
			required: []string{"name"},
		})
		if msg != "" {
			return usageError(stderr, msg)
		}
		return adminIdentityReset(ctx, vals["config"], vals["name"], env, stdout, stderr)
	default:
		return usageError(stderr, "unknown admin verb: "+nameOr(args[2], 3)+" (want create, reset-credential)")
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
	auditTarget := ""
	if name.Valid(idName) {
		auditTarget = idName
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
		return failHostProblem(ctx, stderr, cmd, op, auditTarget, nil, problem.Validation(errs...), 0)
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
		if errors.Is(err, store.ErrCommitUnknown) && created.View.ID() > 0 {
			allocID = created.View.ID()
		}
		return failHostProblem(txCtx, stderr, cmd, op, auditTarget, db, err, allocID)
	}

	hostAudit(ctx, stderr, op, created.View.Name(), "ok")
	const secretLost = "committed, but failed writing credentials to stdout; the secret and registration access token were not printed and cannot be recovered (run 'agentmesh-server admin identity reset-credential' to issue a new credential)"
	return writeJSON(stdout, stderr, cmd, identity.ToAPICreatedIdentity(created), secretLost)
}

// adminIdentityReset revokes an agent's credentials, registration access token,
// server tokens, and earlier unspent reset tokens, issuing a single-use reset
// enrollment token (identity-60, identity-52, log-05).
//
// Global lock order: lock_rows("admins") -> ViewByName (on tx) -> LockForReset
// (admins no-op + bound reset enroll_tokens) -> idrow.Lock(target) ->
// ResetCredential (passing the locked view, never ViewByName's view).
func adminIdentityReset(ctx context.Context, cfgPath, idName string, env []string, stdout, stderr io.Writer) int {
	const (
		cmd = "admin identity reset-credential"
		op  = "reset_credential"
	)
	if !name.ValidComponent(idName) {
		return failHostProblem(ctx, stderr, cmd, op, "", nil,
			problem.Validation(problem.MemberError{Member: "name", Reason: "invalid name"}), 0)
	}

	db, ids, code := hostAdminStore(ctx, cfgPath, env, cmd, stderr)
	if db == nil {
		return code
	}
	defer func() { _ = db.Close() }()

	txCtx, cancel := context.WithTimeout(ctx, hostAdminTxTimeout)
	defer cancel()

	var (
		tok        identities.EnrollToken
		rawTok     secret.String
		targetName string
	)
	err := db.InTx(txCtx, func(tx *sql.Tx) error {
		tok = identities.EnrollToken{}
		rawTok = secret.String{}
		targetName = ""
		if lerr := locks.Acquire(txCtx, tx, db.Dialect(), "admins", store.LockWait); lerr != nil {
			return lerr
		}
		v, verr := idrow.ViewByName(txCtx, tx, db.Dialect(), idName)
		if errors.Is(verr, ports.ErrNotFound) {
			return problem.New(problem.NotFound, "identity "+idName+" not found")
		}
		if verr != nil {
			return verr
		}
		if lerr := ids.LockForReset(txCtx, tx, v.ID()); lerr != nil {
			return lerr
		}
		locked, lerr := idrow.Lock(txCtx, tx, db.Dialect(), v.ID())
		if errors.Is(lerr, ports.ErrNotFound) {
			return problem.New(problem.NotFound, "identity "+idName+" not found")
		}
		if lerr != nil {
			return lerr
		}
		var rerr error
		tok, rawTok, rerr = ids.ResetCredential(txCtx, tx, locked)
		if rerr != nil {
			return rerr
		}
		targetName = locked.Name()
		return nil
	})
	if err != nil {
		var allocID int64
		if errors.Is(err, store.ErrCommitUnknown) && tok.ID > 0 {
			allocID = tok.ID
		}
		return failHostProblem(txCtx, stderr, cmd, op, idName, db, err, allocID)
	}

	hostAudit(ctx, stderr, op, targetName, "ok")
	const secretLost = "committed, but failed writing enrollment token to stdout; the token was not printed and cannot be recovered (run 'agentmesh-server admin identity reset-credential' again to issue a replacement)"
	return writeJSON(stdout, stderr, cmd, identity.ToAPIResetCredentialResult(tok, rawTok), secretLost)
}
