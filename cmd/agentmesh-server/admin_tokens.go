package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"strconv"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/handlers/identity"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

func runAdminTokens(ctx context.Context, args, env []string, stdout, stderr io.Writer) int {
	if len(args) < 3 {
		return usageError(stderr, "missing admin verb for group: enrollment-token (want create, list, revoke)")
	}
	switch args[2] {
	case "create":
		const cmd = "admin enrollment-token create"
		vals, msg := parseFlagSet(cmd, args, 3, flagSpec{
			required: []string{"uses"},
			optional: []string{"expires-in", "label", "identity-name", "scope"},
		})
		if msg != "" {
			return usageError(stderr, msg)
		}
		uses, msg := parseIntFlag(cmd, "uses", vals["uses"])
		if msg != "" {
			return usageError(stderr, msg)
		}
		var expiresIn *int
		if rawExp, ok := vals["expires-in"]; ok {
			sec, emsg := parseIntFlag(cmd, "expires-in", rawExp)
			if emsg != "" {
				return usageError(stderr, emsg)
			}
			expiresIn = &sec
		}
		var labelPtr, idNamePtr *string
		if l, ok := vals["label"]; ok {
			labelPtr = &l
		}
		if n, ok := vals["identity-name"]; ok {
			idNamePtr = &n
		}
		return adminEnrollCreate(ctx, vals["config"], uses, expiresIn, labelPtr, idNamePtr, vals["scope"], env, stdout, stderr)
	case "list":
		vals, msg := parseFlagSet("admin enrollment-token list", args, 3, flagSpec{})
		if msg != "" {
			return usageError(stderr, msg)
		}
		return adminEnrollList(ctx, vals["config"], env, stdout, stderr)
	case "revoke":
		const cmd = "admin enrollment-token revoke"
		vals, msg := parseFlagSet(cmd, args, 3, flagSpec{
			required: []string{"id"},
		})
		if msg != "" {
			return usageError(stderr, msg)
		}
		id, msg := parseInt64Flag(cmd, "id", vals["id"])
		if msg != "" {
			return usageError(stderr, msg)
		}
		return adminEnrollRevoke(ctx, vals["config"], id, env, stdout, stderr)
	default:
		return usageError(stderr, "unknown admin verb: "+nameOr(args[2], 3)+" (want create, list, revoke)")
	}
}

// adminEnrollCreate issues an enrollment token (identity-60, identity-54,
// log-05) using the API's validation rules and lock order:
// LockForIssue -> ScopeByName (plain read on tx) -> LockScope -> IssueEnrollToken.
func adminEnrollCreate(ctx context.Context, cfgPath string, uses int, expiresIn *int, label, idName *string, scopeName string, env []string, stdout, stderr io.Writer) int {
	const (
		cmd = "admin enrollment-token create"
		op  = "create_enrollment_token"
	)
	lifetime, labelOut, idNameOut, errs := identity.ValidateEnrollmentTokenParams(uses, expiresIn, label, idName)
	if scopeName != "" && !name.Valid(scopeName) {
		errs = append(errs, problem.MemberError{Member: "scope", Reason: "invalid or reserved name"})
	}
	if len(errs) > 0 {
		return failHostProblem(ctx, stderr, cmd, op, "", nil, problem.Validation(errs...), 0)
	}

	db, ids, code := hostAdminStore(ctx, cfgPath, env, cmd, stderr)
	if db == nil {
		return code
	}
	defer func() { _ = db.Close() }()

	txCtx, cancel := context.WithTimeout(ctx, hostAdminTxTimeout)
	defer cancel()

	var (
		tok identities.EnrollToken
		raw secret.String
	)
	err := db.InTx(txCtx, func(tx *sql.Tx) error {
		tok = identities.EnrollToken{}
		raw = secret.String{}
		// Global lock order: lock_rows("admins") before resolveScope (which locks scopes).
		if lerr := ids.LockForIssue(txCtx, tx, store.LockWait); lerr != nil {
			return lerr
		}
		scopePtr, serr := resolveScope(txCtx, tx, ids, scopeName)
		if serr != nil {
			return serr
		}
		var ierr error
		tok, raw, ierr = ids.IssueEnrollToken(txCtx, tx, identities.NewEnrollToken{
			Label:        labelOut,
			IdentityName: idNameOut,
			ScopeID:      scopePtr,
			Uses:         uses,
			Lifetime:     lifetime,
		})
		if errors.Is(ierr, identities.ErrBadInput) {
			return problem.Validation(problem.MemberError{Member: "enrollment_token", Reason: "invalid"})
		}
		return ierr
	})
	if err != nil {
		target := ""
		var allocID int64
		if errors.Is(err, store.ErrCommitUnknown) && tok.ID > 0 {
			allocID = tok.ID
			target = strconv.FormatInt(tok.ID, 10)
		}
		return failHostProblem(txCtx, stderr, cmd, op, target, db, err, allocID)
	}

	hostAudit(ctx, stderr, op, strconv.FormatInt(tok.ID, 10), "ok")
	const secretLost = "committed, but failed writing enrollment token to stdout; the token secret was not printed and cannot be recovered (revoke the token id from the audit log and create a new one)"
	body := api.CreatedEnrollmentToken{
		EnrollmentToken: identity.ToAPIEnrollToken(tok),
		Token:           raw.Reveal(),
	}
	return writeJSON(stdout, stderr, cmd, body, secretLost)
}

// adminEnrollList walks every page of enrollment tokens with a direct cursor
// position (no snapshot transaction; spans several READ COMMITTED queries) and
// prints one API EnrollmentTokenPage JSON document on stdout.
func adminEnrollList(ctx context.Context, cfgPath string, env []string, stdout, stderr io.Writer) int {
	const cmd = "admin enrollment-token list"
	db, ids, code := hostAdminStore(ctx, cfgPath, env, cmd, stderr)
	if db == nil {
		return code
	}
	defer func() { _ = db.Close() }()

	out := make([]api.EnrollmentToken, 0)
	var after *cursor.Position
	for {
		items, more, err := ids.ListEnrollTokens(ctx, db.SQL(), after, identity.MaxListLimit)
		if err != nil {
			return failHostProblem(ctx, stderr, cmd, "", "", db, err, 0)
		}
		for _, it := range items {
			out = append(out, identity.ToAPIEnrollToken(it))
		}
		if !more || len(items) == 0 {
			break
		}
		pos := cursor.Position{ID: items[len(items)-1].ID}
		after = &pos
	}
	return writeJSON(stdout, stderr, cmd, api.EnrollmentTokenPage{Items: out}, "")
}

// adminEnrollRevoke revokes an enrollment token by numeric id (identity-60,
// identity-54, log-05) using the API's lock order:
// LockEnrollToken -> RevokeEnrollToken.
func adminEnrollRevoke(ctx context.Context, cfgPath string, id int64, env []string, stdout, stderr io.Writer) int {
	const (
		cmd = "admin enrollment-token revoke"
		op  = "revoke_enrollment_token"
	)
	if id < 1 {
		return failHostProblem(ctx, stderr, cmd, op, "", nil,
			problem.Validation(problem.MemberError{Member: "id", Reason: "must be a positive integer"}), 0)
	}
	target := strconv.FormatInt(id, 10)

	db, ids, code := hostAdminStore(ctx, cfgPath, env, cmd, stderr)
	if db == nil {
		return code
	}
	defer func() { _ = db.Close() }()

	txCtx, cancel := context.WithTimeout(ctx, hostAdminTxTimeout)
	defer cancel()

	var tok identities.EnrollToken
	err := db.InTx(txCtx, func(tx *sql.Tx) error {
		tok = identities.EnrollToken{}
		if lerr := ids.LockEnrollToken(txCtx, tx, id); lerr != nil {
			return lerr
		}
		var rerr error
		tok, rerr = ids.RevokeEnrollToken(txCtx, tx, id)
		if errors.Is(rerr, ports.ErrNotFound) {
			return problem.New(problem.NotFound, "The enrollment token was not found.")
		}
		return rerr
	})
	if err != nil {
		return failHostProblem(txCtx, stderr, cmd, op, target, db, err, 0)
	}

	hostAudit(ctx, stderr, op, target, "ok")
	return writeJSON(stdout, stderr, cmd, identity.ToAPIEnrollToken(tok), "")
}
