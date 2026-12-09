package storetest

import (
	"context"
	"database/sql"
	"strings"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// Leftover queries: every amtest_ name the test admin can see. On Postgres,
// roles and schemas. On Oracle, users and the roles the account holds
// (USER_ROLE_PRIVS: the roles it created); a role of another account, or
// one the account no longer holds, is not visible here. The database-wide
// role check is adbsetup's DBA_ROLES scan, as ADMIN.
const (
	pgLeftoverQuery  = `SELECT rolname FROM pg_roles WHERE rolname LIKE 'amtest\_%' UNION ALL SELECT nspname FROM pg_namespace WHERE nspname LIKE 'amtest\_%'`
	oraLeftoverQuery = `SELECT LOWER(username) FROM all_users WHERE username LIKE 'AMTEST\_%' ESCAPE '\' UNION ALL SELECT LOWER(granted_role) FROM user_role_privs WHERE granted_role LIKE 'AMTEST\_%' ESCAPE '\'`
)

// otherRunNames lists, on the checked pinned session, every amtest_ name
// that is not of the run runID.
func otherRunNames(ctx context.Context, p *pinned, e dialect.Engine, runID string) ([]string, error) {
	q := pgLeftoverQuery
	if e == dialect.Oracle {
		q = oraLeftoverQuery
	}
	own := NamePrefix + runID + "_"
	var others []string
	p.mu.Lock()
	defer p.mu.Unlock()
	err := p.query(ctx, q, func(rows *sql.Rows) error {
		// Called once per row, already positioned.
		var n string
		if err := rows.Scan(&n); err != nil {
			return err
		}
		if !strings.HasPrefix(n, own) {
			others = append(others, n)
		}
		return nil
	})
	return others, err
}
