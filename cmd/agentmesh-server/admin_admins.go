package main

import (
	"context"
	"database/sql"
	"io"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/identities"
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
// Lock order after hostIdentityCommand's: AddAdmin / RemoveAdmin (admins
// re-lock no-op + idrow lock).
func adminAdminsSet(ctx context.Context, cfgPath, idName string, add bool, env []string, stderr io.Writer) int {
	cmd, op := "admin admins remove", "remove_admin"
	if add {
		cmd, op = "admin admins add", "add_admin"
	}
	return hostIdentityCommand(ctx, cfgPath, idName, cmd, op, env, stderr,
		func(ctx context.Context, tx *sql.Tx, _ *store.DB, ids *identities.Store, id int64) (int64, error) {
			if add {
				return 0, ids.AddAdmin(ctx, tx, id)
			}
			return 0, ids.RemoveAdmin(ctx, tx, id, true)
		})
}
