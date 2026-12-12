package storetest

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// The run-name queries: every amtest_ name the admin can see, with its kind
// ('u' a user or login role, 'r' a role, 's' a Postgres schema). `_` is
// escaped in every LIKE; on Oracle the pattern is upper case, as the names
// are stored. Oracle names are read as stored and lowercased in Go only when
// their bytes match the upper-case ASCII run-name grammar exactly
// (foldOracleName); anything else is never ours. On Oracle the account
// lists the roles it holds (USER_ROLE_PRIVS: the roles it created); a role of
// another account, or one it no longer holds, is not visible to it. ADMIN
// lists DBA_ROLES. These are the one source of the leftover check
// (otherRunNames) and of ListRunNames.
const (
	pgRunRolesQuery   = `SELECT rolname, CASE WHEN rolcanlogin THEN 'u' ELSE 'r' END FROM pg_roles WHERE rolname LIKE 'amtest\_%'`
	pgRunSchemasQuery = `SELECT nspname, 's' FROM pg_namespace WHERE nspname LIKE 'amtest\_%'`
	oraRunUsersQuery  = `SELECT username, 'u' FROM all_users WHERE username LIKE 'AMTEST\_%' ESCAPE '\'`
	oraRunRolesQuery  = `SELECT granted_role, 'r' FROM user_role_privs WHERE granted_role LIKE 'AMTEST\_%' ESCAPE '\'`
	oraDBARolesQuery  = `SELECT role, 'r' FROM dba_roles WHERE role LIKE 'AMTEST\_%' ESCAPE '\'`

	pgLeftoverQuery  = pgRunRolesQuery + ` UNION ALL ` + pgRunSchemasQuery
	oraLeftoverQuery = oraRunUsersQuery + ` UNION ALL ` + oraRunRolesQuery
)

// runNameRow is one row of a run-name query.
type runNameRow struct{ name, kind string }

// readRunNames runs q on the checked pinned session. Caller holds p.mu.
func readRunNames(ctx context.Context, p *pinned, q string) ([]runNameRow, error) {
	var out []runNameRow
	err := p.query(ctx, q, func(rows *sql.Rows) error {
		// Called once per row, already positioned.
		var r runNameRow
		if err := rows.Scan(&r.name, &r.kind); err != nil {
			return err
		}
		out = append(out, r)
		return nil
	})
	return out, err
}

// listRunNames splits the rows of q into users and roles, keeping only the
// names ParseRunName accepts. upper (Oracle) keeps only names stored all in
// upper case, lowercased. Caller holds p.mu.
func listRunNames(ctx context.Context, p *pinned, q string, upper bool) (users, roles []string, err error) {
	rows, err := readRunNames(ctx, p, q)
	if err != nil {
		if errors.Is(err, ErrNotChecked) {
			return nil, nil, err
		}
		return nil, nil, DescribeError("storetest: list run names", err)
	}
	for _, r := range rows {
		if upper {
			folded, ok := foldOracleName(r.name)
			if !ok {
				continue
			}
			r.name = folded
		}
		if _, _, _, ok := ParseRunName(r.name); !ok {
			continue
		}
		switch r.kind {
		case "u":
			users = append(users, r.name)
		case "r":
			roles = append(roles, r.name)
		}
	}
	return users, roles, nil
}

// otherRunNames lists, on the checked pinned session, every amtest_ name
// that is not of the run runID.
func otherRunNames(ctx context.Context, p *pinned, e dialect.Engine, runID string) ([]string, error) {
	q := pgLeftoverQuery
	if e == dialect.Oracle {
		q = oraLeftoverQuery
	}
	own := NamePrefix + runID + "_"
	p.mu.Lock()
	defer p.mu.Unlock()
	rows, err := readRunNames(ctx, p, q)
	var others []string
	for _, r := range rows {
		if e == dialect.Oracle {
			// Only the exact grammar is folded; any other name is reported
			// as stored.
			if folded, ok := foldOracleName(r.name); ok {
				r.name = folded
			}
		}
		if !strings.HasPrefix(r.name, own) {
			others = append(others, r.name)
		}
	}
	return others, err
}
