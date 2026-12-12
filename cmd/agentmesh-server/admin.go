package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/store/applier"
	"github.com/ericfitz/agentmesh/internal/store/schema"
)

// adminApply applies the schema as the owner (db_user is the owner's
// login). It prints its holder before the first statement, then the
// versions and the statement count. It never takes over a lease by itself.
func adminApply(ctx context.Context, cfgPath, takeOver string, env []string, stdout, stderr io.Writer) int {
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
		Owner: cfg.DBOwner, RuntimeRole: cfg.DBRuntimeRole, Holder: holder, TakeOver: takeOver, Files: files,
		Log: middleware.NewLogger(stdout, cfg.LogLevel),
	})
	if held, ok := errors.AsType[*applier.LeaseHeldError](err); ok {
		at := held.ExpiresAt.UTC().Format(time.RFC3339)
		if !held.Expired {
			return fail(stderr, cmd, fmt.Sprintf("the schema lease is held by %s until %s; another apply is running; nothing changed", held.Holder, at), nil)
		}
		return fail(stderr, cmd, fmt.Sprintf("the schema lease is held by %s and expired at %s; nothing changed. "+
			"Confirm first that the old run has stopped, then run: %s",
			held.Holder, at, takeOverCommand(cfgPath, held.Holder)), nil)
	}
	if err != nil {
		if unreachable(cfg.DBEngine, err) {
			return fail(stderr, cmd, "store unreachable", nil)
		}
		return fail(stderr, cmd, "apply", err)
	}
	_, _ = fmt.Fprintf(stdout, "applied %d -> %d, %d statements\n", res.FromVersion, res.ToVersion, res.Statements)
	return exitOK
}

// takeOverCommand is the recovery command, quoted for POSIX sh.
func takeOverCommand(cfgPath, holder string) string {
	return "agentmesh-server admin schema apply --config " + shQuote(cfgPath) + " --take-over " + shQuote(holder)
}

// shQuote single-quotes s for POSIX sh: each ' becomes four characters
// (quote, backslash, quote, quote) that close, escape and reopen the quoting.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
