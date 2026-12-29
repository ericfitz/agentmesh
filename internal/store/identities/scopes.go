package identities

import (
	"context"
	"database/sql"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// ListScopes returns up to limit (1 to 200) scopes with an id above afterID,
// ordered by id (access-33, api-40).
func (s *Store) ListScopes(ctx context.Context, q dialect.Queryer, afterID int64, limit int) (items []Scope, more bool, err error) {
	if limit < 1 || limit > maxIdentityListLimit || afterID < 0 {
		return nil, false, ErrBadInput
	}
	d := s.db.Dialect()
	rows, err := q.QueryContext(ctx, "SELECT id, "+scopeColumns+" FROM scopes WHERE id > "+d.Placeholder(1)+" ORDER BY id"+d.Limit(d.Placeholder(2)), afterID, limit+1) //nolint:gosec // dialect text and placeholders only
	if err != nil {
		return nil, false, s.db.Describe("identities: list scopes", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		sc, err := scanScope(func(dest ...any) error { return rows.Scan(append([]any{&id}, dest...)...) })
		if err != nil {
			return nil, false, s.db.Describe("identities: scan scope", err)
		}
		if len(items) == limit {
			return items, true, nil
		}
		sc.ID = id
		items = append(items, sc)
	}
	if err := rows.Err(); err != nil {
		return nil, false, s.db.Describe("identities: list scopes", err)
	}
	return items, false, nil
}

// MarkScope moves a scope to state, done or retired, and stamps the time
// (access-34). The caller holds LockScope, has checked the state under it, and
// before retired has retired the scope's agents and hidden its channels.
func (s *Store) MarkScope(ctx context.Context, tx *sql.Tx, id int64, state string) error {
	if state != "done" && state != "retired" {
		return ErrBadInput
	}
	d := s.db.Dialect()
	if _, err := tx.ExecContext(ctx, "UPDATE scopes SET state = "+d.Placeholder(1)+", "+state+"_at = "+d.Now()+" WHERE id = "+d.Placeholder(2), state, id); err != nil { //nolint:gosec // state is one of two constants; dialect text and placeholders
		return s.db.Describe("identities: mark scope", err)
	}
	return nil
}

// ScopeAgents returns the ids of the scope's live identities, ascending. For a
// scope read as done the list is complete: Create checks the state under the
// scope's row lock.
func (s *Store) ScopeAgents(ctx context.Context, q dialect.Queryer, scopeID int64) (ids []int64, err error) {
	rows, err := q.QueryContext(ctx, "SELECT id FROM identities WHERE scope_id = "+s.db.Dialect().Placeholder(1)+" AND retired_at IS NULL ORDER BY id", scopeID) //nolint:gosec // dialect placeholder only
	if err != nil {
		return nil, s.db.Describe("identities: scope agents", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, s.db.Describe("identities: scan scope agent", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("identities: scope agents", err)
	}
	return ids, nil
}
