package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/handlers/identity"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/oauth"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/applier"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/schema"
)

const (
	// hostAdminTxTimeout bounds every mutating host admin transaction on both
	// engines (Oracle DML has no WAIT clause; SIGINT/SIGTERM also cancels).
	hostAdminTxTimeout = 3 * store.LockWait

	// maxJWKSFileBytes caps --jwks-file reads before JSON parsing.
	maxJWKSFileBytes = 64 << 10 // 64 KiB

	// The bounds of admin schema apply --lease. The applier needs the lease
	// above its lock wait plus a margin (45s); a dead run's lease has to
	// expire before --take-over, so it is at most a day.
	minSchemaLease = time.Minute
	maxSchemaLease = 24 * time.Hour

	// hostAdminMaxOpenConns keeps the one-shot CLI pool small so running a
	// host command alongside serving replicas stays well within ADB limits.
	hostAdminMaxOpenConns = 2
	hostAdminMaxIdleConns = 1
)

// runAdmin dispatches `agentmesh-server admin <group> <verb> ...`.
func runAdmin(ctx context.Context, args, env []string, stdout, stderr io.Writer) int {
	if len(args) < 2 {
		return usageError(stderr, "unknown admin command: admin (want group: schema, identity, enrollment-token, admins)")
	}
	group := args[1]
	switch group {
	case "schema":
		if len(args) < 3 {
			return usageError(stderr, "unknown admin command: admin schema (want apply)")
		}
		if args[2] != "apply" {
			return usageError(stderr, "unknown admin command: "+nameOr(args[2], 3)+" (want admin schema apply)")
		}
		vals, msg := parseFlagSet("admin schema apply", args, 3, flagSpec{
			optional: []string{"take-over", "lease"},
		})
		if msg != "" {
			return usageError(stderr, msg)
		}
		var lease time.Duration // zero: applier.DefaultLease
		if v := vals["lease"]; v != "" {
			d, err := time.ParseDuration(v)
			if err != nil || d < minSchemaLease || d > maxSchemaLease {
				return usageError(stderr, "admin schema apply: --lease needs a duration from 1m to 24h")
			}
			lease = d
		}
		return adminApply(ctx, vals["config"], vals["take-over"], lease, env, stdout, stderr)
	case "identity":
		return runAdminIdentity(ctx, args, env, stdout, stderr)
	case "enrollment-token":
		return runAdminTokens(ctx, args, env, stdout, stderr)
	case "admins":
		return runAdminAdmins(ctx, args, env, stdout, stderr)
	default:
		return usageError(stderr, "unknown admin group: "+nameOr(group, 2)+" (want schema, identity, enrollment-token, admins)")
	}
}

// adminApply applies the schema as the owner (db_user is the owner's
// login). It prints its holder before the first statement, then the
// versions and the statement count. It never takes over a lease by itself.
func adminApply(ctx context.Context, cfgPath, takeOver string, lease time.Duration, env []string, stdout, stderr io.Writer) int {
	const cmd = "admin schema apply"
	cfg, err := config.Load(cfgPath, env)
	if err != nil {
		return fail(stderr, cmd, "configuration", err)
	}
	if cfg.DBRuntimeRole == "" {
		return fail(stderr, cmd, "configuration", errors.New("db_runtime_role is required"))
	}
	files, err := schema.Load(cfg.DBEngine)
	if err != nil {
		return fail(stderr, cmd, "schema files", err)
	}
	warnPlaintext(stderr, cfg)
	db, code := openStore(ctx, cfg, cmd, stderr)
	if db == nil {
		return code
	}
	defer func() { _ = db.Close() }()
	holder := applier.NewHolder()
	_, _ = fmt.Fprintf(stdout, "holder %s\n", holder)
	res, err := applier.Apply(ctx, db.SQL(), db.Dialect(), db.Dialect().Catalog(cfg.DBOwner), applier.Options{
		Owner: cfg.DBOwner, RuntimeRole: cfg.DBRuntimeRole, Holder: holder, TakeOver: takeOver, Lease: lease, Files: files,
		Log: middleware.NewLogger(stdout, cfg.LogLevel),
	})
	if held, ok := errors.AsType[*applier.LeaseHeldError](err); ok {
		at := held.ExpiresAt.UTC().Format(time.RFC3339)
		if !held.Expired {
			return fail(stderr, cmd, fmt.Sprintf("the schema lease is held by %s until %s; another apply is running; nothing changed", held.Holder, at), nil)
		}
		return fail(stderr, cmd, fmt.Sprintf("the schema lease is held by %s and expired at %s; nothing changed. "+
			"Confirm first that the old run has stopped, then run: %s",
			held.Holder, at, takeOverCommand(cfgPath, held.Holder, lease)), nil)
	}
	if err != nil {
		return applyFailed(stderr, db.Dialect(), res.Started, err)
	}
	_, _ = fmt.Fprintf(stdout, "applied %d -> %d, %d statements\n", res.FromVersion, res.ToVersion, res.Statements)
	return exitOK
}

// applyFailed reports a failed apply. Once started it may have run statements
// (Oracle's DDL commits by itself), and the message says so.
func applyFailed(w io.Writer, d dialect.Dialect, started bool, err error) int {
	const cmd = "admin schema apply"
	partly := "; no statement of a schema file ran"
	if started {
		partly = "; the schema may be partly applied"
	}
	if unreachable(d.Engine(), err) {
		return fail(w, cmd, "store unreachable"+partly, store.Describe(d, "apply", err))
	}
	return fail(w, cmd, "apply failed"+partly, err)
}

// takeOverCommand is the recovery command, quoted for POSIX sh. It keeps this
// run's --lease, so the resumed run does not fall back to the default.
func takeOverCommand(cfgPath, holder string, lease time.Duration) string {
	cmd := "agentmesh-server admin schema apply --config " + shQuote(cfgPath) + " --take-over " + shQuote(holder)
	if lease > 0 {
		cmd += " --lease " + lease.String()
	}
	return cmd
}

// shQuote single-quotes s for POSIX sh: each ' becomes four characters
// (quote, backslash, quote, quote) that close, escape and reopen the quoting.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// hostAdminStore opens the store as the runtime user, runs store.CheckStartup
// (no DDL, bootstrap, or backfill), and builds the minimal identities store
// with a capped pool suitable for a one-shot CLI process.
func hostAdminStore(ctx context.Context, cfgPath string, env []string, cmd string, stderr io.Writer) (*store.DB, *identities.Store, int) {
	cfg, err := config.Load(cfgPath, env)
	if err != nil {
		return nil, nil, fail(stderr, cmd, "configuration", err)
	}
	warnPlaintext(stderr, cfg)
	if cfg.DBMaxOpenConns > hostAdminMaxOpenConns {
		cfg.DBMaxOpenConns = hostAdminMaxOpenConns
	}
	if cfg.DBMaxIdleConns > hostAdminMaxIdleConns {
		cfg.DBMaxIdleConns = hostAdminMaxIdleConns
	}
	db, code := openStore(ctx, cfg, cmd, stderr)
	if db == nil {
		return nil, nil, code
	}
	if err := store.CheckStartup(ctx, db); err != nil {
		_ = db.Close()
		if unreachable(cfg.DBEngine, err) {
			return nil, nil, fail(stderr, cmd, "store unreachable"+oraCode(err), nil)
		}
		return nil, nil, fail(stderr, cmd, "start check", err)
	}
	// Host commands reach only the delivery store's inbox, retire and reset
	// seams, which read just these two options.
	ch := channels.NewStore(db)
	del := storedelivery.NewStore(db, ch, storedelivery.Options{
		Log:     middleware.NewLogger(stderr, cfg.LogLevel),
		Inboxes: cfg.InboxesEnabled,
	})
	ids := identities.NewStore(db, identities.Seams{Inbox: del, Retire: del, Reset: del})
	return db, ids, exitOK
}

// hostIdentityCommand runs the shared steps of a host command on the existing
// identity idName: it checks the name, opens the store and, in one transaction,
// locks the administrator list, finds the identity and calls fn with its id;
// then it audits the outcome (log-05). fn answers ports.ErrNotFound for an
// identity that has gone, and the id of a row it inserted, or 0, which is
// reported when the commit's outcome is unknown. okAttrs are added to the audit
// line of a success; fn may set them.
//
// Global lock order: lock_rows("admins") -> ViewByName (on tx) -> fn's locks.
func hostIdentityCommand(ctx context.Context, cfgPath, idName, cmd, op string, env []string, stderr io.Writer,
	fn func(ctx context.Context, tx *sql.Tx, db *store.DB, ids *identities.Store, id int64) (inserted int64, err error),
	okAttrs ...*slog.Attr,
) int {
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

	var targetID, inserted int64
	err := db.InTx(txCtx, func(tx *sql.Tx) error {
		targetID, inserted = 0, 0
		if err := locks.Acquire(txCtx, tx, db.Dialect(), "admins", store.LockWait); err != nil {
			return err
		}
		v, err := idrow.ViewByName(txCtx, tx, db.Dialect(), idName)
		if err == nil {
			targetID = v.ID()
			inserted, err = fn(txCtx, tx, db, ids, targetID)
		}
		if errors.Is(err, ports.ErrNotFound) {
			return problem.New(problem.NotFound, "identity "+idName+" not found")
		}
		return err
	})
	// As the API records it: the id is the target ("" until the name resolves)
	// and the name goes in target_name.
	target, targetName := "", slog.String("target_name", idName)
	if targetID > 0 {
		target = strconv.FormatInt(targetID, 10)
	}
	if err != nil {
		return failHostProblem(txCtx, stderr, cmd, op, target, db, err, inserted, targetName)
	}
	attrs := []slog.Attr{targetName}
	for _, a := range okAttrs {
		attrs = append(attrs, *a)
	}
	hostAudit(ctx, stderr, op, target, "ok", attrs...)
	return exitOK
}

// hostAudit writes one administrative-action line (log-05) to stderr at level
// info with audit: true, actor: "host", and os_uid so log_level cannot hide it.
func hostAudit(ctx context.Context, stderr io.Writer, operation, target, outcome string, attrs ...slog.Attr) {
	if stderr == nil {
		return
	}
	a := make([]slog.Attr, 0, 6+len(attrs))
	a = append(a,
		slog.Bool("audit", true),
		slog.String("actor", "host"),
		slog.Int("os_uid", os.Geteuid()),
		slog.String("operation", operation),
		slog.String("target", target),
		slog.String("outcome", outcome),
	)
	for _, at := range attrs {
		switch at.Key {
		case "audit", "actor", "os_uid", "operation", "target", "outcome":
			continue
		}
		a = append(a, at)
	}
	middleware.NewLogger(stderr, slog.LevelInfo).LogAttrs(context.WithoutCancel(ctx), slog.LevelInfo, "audit", a...)
}

// hostProblem maps a store or domain error from a host admin command into a
// *problem.Error. Unlike kit.Problem (which maps ports.ErrRetired to
// unauthenticated for an HTTP caller), host admin commands map target-state
// errors (ErrRetired, ErrScoped, ErrReserved, ErrNameTaken, ErrScopeNotOpen)
// to conflict first, and lock timeouts/lost connections/ended tx contexts to
// retryable unavailable via middleware.StoreProblem.
//
// ctxEnded is true when the command's transaction context ended (timeout or
// SIGINT/SIGTERM) before returning; on Oracle, go-ora reports that as
// ORA-01013 or network.ErrConnReset without wrapping context.DeadlineExceeded.
// ErrCommitUnknown always takes precedence over ctxEnded.
func hostProblem(db *store.DB, err error, ctxEnded bool) *problem.Error {
	if pe, ok := errors.AsType[*problem.Error](err); ok && pe != nil {
		return pe
	}
	switch {
	case errors.Is(err, ports.ErrNotFound):
		return problem.New(problem.NotFound, "The object was not found.")
	case errors.Is(err, identities.ErrNameTaken):
		return problem.New(problem.Conflict, "The identity name is already taken.")
	case errors.Is(err, identities.ErrScopeNotOpen):
		return problem.New(problem.Conflict, "The scope is not open.")
	case errors.Is(err, ports.ErrRetired):
		return problem.New(problem.Conflict, "The identity is retired.")
	case errors.Is(err, identities.ErrScoped):
		return problem.New(problem.Conflict, "A scoped identity cannot be an administrator.")
	case errors.Is(err, identities.ErrReserved):
		return problem.New(problem.Conflict, "The server identity cannot be modified.")
	case errors.Is(err, identities.ErrBadInput):
		return problem.New(problem.Conflict, "The identity cannot be modified by this operation.")
	case errors.Is(err, credential.ErrBadKeys):
		return problem.Validation(problem.MemberError{Member: "jwks", Reason: "invalid key set"})
	}
	if err == nil {
		return problem.New(problem.Internal, problem.DetailInternal)
	}
	commitUnknown := errors.Is(err, store.ErrCommitUnknown)
	class := dialect.Other
	if db != nil {
		class = db.Class(err)
	} else if c, ok := dialect.ClassifyGo(err); ok {
		class = c
	}
	if !commitUnknown && class == dialect.Other && (ctxEnded || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		class = dialect.LostConnection
	}
	return middleware.StoreProblem(class, commitUnknown)
}

// failHostProblem emits the host audit line (when operation != "") and writes
// the problem code and safe message to stderr, returning exitFailure.
// On store.ErrCommitUnknown it reports the outcome as unknown (never "refused")
// and includes allocatedID when positive so the operator can inspect or clean
// up without ever printing a secret. Pass txCtx for transaction failures so
// ctx.Err() detects ended deadlines/signals on Oracle; hostAudit detaches
// cancellation via context.WithoutCancel.
func failHostProblem(ctx context.Context, stderr io.Writer, cmd, operation, target string, db *store.DB, err error, allocatedID int64, extraAttrs ...slog.Attr) int {
	pe := hostProblem(db, err, ctx != nil && ctx.Err() != nil)
	commitUnknown := errors.Is(err, store.ErrCommitUnknown)
	attrs := append([]slog.Attr(nil), extraAttrs...)
	if commitUnknown {
		attrs = append(attrs, slog.Bool("commit_unknown", true))
		if allocatedID > 0 {
			attrs = append(attrs, slog.Int64("allocated_id", allocatedID))
		}
	} else if pe.Code == problem.Unavailable && ((ctx != nil && ctx.Err() != nil) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		cause := "canceled"
		if (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) || errors.Is(err, context.DeadlineExceeded) {
			cause = "deadline_exceeded"
		}
		attrs = append(attrs, slog.String("cancel_cause", cause))
	}
	if operation != "" {
		hostAudit(ctx, stderr, operation, target, string(pe.Code), attrs...)
	}
	if commitUnknown {
		var ids []string
		if target != "" {
			ids = append(ids, "target "+target)
		}
		if allocatedID > 0 {
			ids = append(ids, fmt.Sprintf("allocated id %d", allocatedID))
		}
		msg := string(pe.Code) + ": commit outcome unknown"
		if len(ids) > 0 {
			msg += " (" + strings.Join(ids, ", ") + ")"
		}
		return fail(stderr, cmd, msg+"; inspect database state before retrying", nil)
	}
	msg := string(pe.Code)
	if len(pe.Errors) > 0 {
		parts := make([]string, 0, len(pe.Errors))
		for _, e := range pe.Errors {
			parts = append(parts, e.Member+": "+e.Reason)
		}
		msg += ": " + strings.Join(parts, "; ")
	} else if pe.Detail != "" {
		msg += ": " + pe.Detail
	}
	if pe.Retryable {
		msg += " (retryable)"
	}
	return fail(stderr, cmd, msg, nil)
}

// writeJSON marshals v as one JSON document (ending in a newline) and writes it
// to stdout. If writing fails and secretLostNote is non-empty, it writes the
// fixed recovery note to stderr without printing v or any secret.
func writeJSON(stdout, stderr io.Writer, cmd string, v any, secretLostNote string) int {
	b, err := json.Marshal(v)
	if err != nil {
		return fail(stderr, cmd, string(problem.Internal), nil)
	}
	b = append(b, '\n')
	if _, err := stdout.Write(b); err != nil {
		if secretLostNote != "" {
			return fail(stderr, cmd, secretLostNote, nil)
		}
		return fail(stderr, cmd, "write stdout", err)
	}
	return exitOK
}

// resolveScope resolves a validated scope name inside tx and locks its scope
// row (matching the API lock order: scopes before identities).
func resolveScope(ctx context.Context, tx *sql.Tx, ids *identities.Store, scopeName string) (*int64, error) {
	if scopeName == "" {
		return nil, nil
	}
	scID, _, err := ids.ScopeByName(ctx, tx, scopeName)
	if errors.Is(err, ports.ErrNotFound) {
		return nil, problem.New(problem.NotFound, "scope "+scopeName+" not found")
	}
	if err != nil {
		return nil, err
	}
	if err := ids.LockScope(ctx, tx, scID); err != nil {
		return nil, err
	}
	return &scID, nil
}

// loadJWKSFile reads path up to maxJWKSFileBytes (64 KiB) before JSON parsing,
// decodes it strictly as an API Jwks object, and validates the key set with
// credential.CheckJWKS. On error it returns a fixed reason naming only
// --jwks-file, never quoting any bytes from the file.
func loadJWKSFile(path string) ([]credential.JWK, string) {
	f, err := os.Open(path) //nolint:gosec // operator-supplied CLI path for host admin command
	if err != nil {
		return nil, "--jwks-file: cannot open file"
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxJWKSFileBytes+1))
	if err != nil {
		return nil, "--jwks-file: cannot read file"
	}
	if len(data) > maxJWKSFileBytes {
		return nil, "--jwks-file: exceeds 64 KiB limit"
	}
	var jwks api.Jwks
	if oerr := oauth.DecodeJWKS(data, &jwks); oerr != nil {
		return nil, "--jwks-file: invalid key set"
	}
	keys := identity.APIToCredentialJWKs(&jwks)
	if err := credential.CheckJWKS(keys); err != nil {
		return nil, "--jwks-file: invalid key set"
	}
	return keys, ""
}
