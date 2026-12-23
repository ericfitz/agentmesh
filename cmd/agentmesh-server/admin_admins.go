package main

import (
	"context"
	"database/sql"
	"errors"
	"io"

	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

func runAdminAdmins(ctx context.Context, args, env []string, _, stderr io.Writer) int {
	if len(args) < 3 {
		return usageError(stderr, "missing admin verb for group: admins (want add, remove)")
	}
	verb := args[2]
	if verb != "add" && verb != "remove" {
		return usageError(stderr, "unknown admin verb: "+nameOr(verb, 3)+" (want add, remove)")
	}
	vals, msg := parseFlagSet("admin admins "+verb, args, 3, flagSpec{
		required: []string{"name"},
	})
	if msg != "" {
		return usageError(stderr, msg)
	}
	return adminAdminsSet(ctx, vals["config"], vals["name"], verb == "add", env, stderr)
}

// adminAdminsSet adds or removes an identity reference on the administrator
// list (identity-60, identity-40, identity-41, identity-42, identity-43,
// log-05). Removal passes host=true (exempt from the last-admin guard); an
// unknown identity name exits 1 with not_found.
//
// Global lock order: lock_rows("admins") -> ViewByName (on tx) -> AddAdmin /
// RemoveAdmin (admins re-lock no-op + idrow lock).
func adminAdminsSet(ctx context.Context, cfgPath, idName string, add bool, env []string, stderr io.Writer) int {
	cmd, op := "admin admins remove", "remove_admin"
	if add {
		cmd, op = "admin admins add", "add_admin"
	}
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

	var targetName string
	err := db.InTx(txCtx, func(tx *sql.Tx) error {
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
		var serr error
		if add {
			serr = ids.AddAdmin(txCtx, tx, v.ID())
		} else {
			serr = ids.RemoveAdmin(txCtx, tx, v.ID(), true)
		}
		if serr != nil {
			return serr
		}
		targetName = v.Name()
		return nil
	})
	if err != nil {
		return failHostProblem(txCtx, stderr, cmd, op, idName, db, err, 0)
	}

	hostAudit(ctx, stderr, op, targetName, "ok")
	return exitOK
}
