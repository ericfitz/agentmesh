package identities

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

const maxIdentityListLimit = 200

// ListFilter selects a page of identities for List.
type ListFilter struct {
	Caller         access.Principal
	Inboxes        bool
	Kind           *access.Kind
	IncludeRetired bool
	After          *cursor.Position
	Limit          int // 1 to 200
}

// Listed is one entry returned by List or Describe.
type Listed struct {
	View      access.IdentityView
	Live      bool
	InboxID   int64 // 0 when absent or inboxes disabled
	RetiredAt *time.Time
}

func validCaller(p access.Principal) bool {
	if p.IdentityID() <= 0 {
		return false
	}
	if p.Kind() != access.Agent && p.Kind() != access.Human {
		return false
	}
	if sc, scoped := p.ScopeID(); scoped {
		if sc <= 0 || p.Admin() || p.Kind() != access.Agent {
			return false
		}
	}
	return true
}

// inboxSelectExpr returns the live identity's inbox channel id when inboxes are
// enabled. Per identity-53, access-22, and channel-07, "the identity is live
// and the caller may see it" refers to the identity (access-30): a scoped agent
// may send to the inbox of any identity it may see even when that inbox is
// outside its scope, so list_identities surfaces the inbox id for every visible
// unretired identity.
func inboxSelectExpr(inboxes bool) string {
	if !inboxes {
		return "0"
	}
	return "CASE WHEN retired_at IS NULL THEN COALESCE((SELECT c.id FROM channels c WHERE c.owner_id = identities.id AND c.kind = 'inbox' AND c.deleted_at IS NULL), 0) ELSE 0 END"
}

func scanListed(scan func(dest ...any) error) (Listed, error) {
	var (
		id        int64
		name      string
		kindStr   string
		adminFlag int
		scopeID   sql.NullInt64
		retiredAt sql.NullTime
		liveFlag  int
		inboxID   int64
	)
	if err := scan(&id, &name, &kindStr, &adminFlag, &scopeID, &retiredAt, &liveFlag, &inboxID); err != nil {
		return Listed{}, err
	}
	var kind access.Kind
	switch access.Kind(kindStr) {
	case access.Agent, access.Human:
		kind = access.Kind(kindStr)
	default:
		return Listed{}, errors.New("identities: unknown identity kind")
	}
	var scPtr *int64
	if scopeID.Valid {
		sc := scopeID.Int64
		scPtr = &sc
	}
	var retPtr *time.Time
	if retiredAt.Valid {
		rt := retiredAt.Time.UTC()
		retPtr = &rt
	}
	return Listed{
		View:      access.NewIdentityView(id, name, kind, adminFlag == 1, scPtr, retiredAt.Valid),
		Live:      liveFlag == 1,
		InboxID:   inboxID,
		RetiredAt: retPtr,
	}, nil
}

// List returns up to f.Limit identities ordered by name bytes then id
// (glossary-12, identity-53), never returning the reserved server identity
// (identity-08), and applying access-30 in SQL so pages are never short.
func (s *Store) List(ctx context.Context, q dialect.Queryer, f ListFilter) (items []Listed, more bool, err error) {
	if !validCaller(f.Caller) || f.Limit < 1 || f.Limit > maxIdentityListLimit {
		return nil, false, ErrBadInput
	}
	if f.Kind != nil && *f.Kind != access.Agent && *f.Kind != access.Human {
		return nil, false, ErrBadInput
	}
	if f.After != nil && (f.After.ID < 1 || f.After.Name == "") {
		return nil, false, ErrBadInput
	}

	d := s.db.Dialect()
	p := d.Placeholder
	args := []any{d.Bool(true), -store.SessionGrace.Milliseconds()}
	nextArg := func(v any) string {
		args = append(args, v)
		return p(len(args))
	}

	var b strings.Builder
	b.WriteString("SELECT id, name, kind, CASE WHEN admin = ")
	b.WriteString(p(1))
	b.WriteString(" THEN 1 ELSE 0 END, scope_id, retired_at, ")
	b.WriteString("CASE WHEN retired_at IS NULL AND EXISTS (SELECT 1 FROM sessions s WHERE s.identity_id = identities.id AND s.closed_at IS NULL AND s.lease_expires_at > ")
	b.WriteString(d.NowPlusMillis(p(2)))
	b.WriteString(") THEN 1 ELSE 0 END, ")
	b.WriteString(inboxSelectExpr(f.Inboxes))
	b.WriteString(" FROM identities WHERE kind <> 'server'")

	if !f.IncludeRetired {
		b.WriteString(" AND retired_at IS NULL")
	}
	if f.Kind != nil {
		b.WriteString(" AND kind = ")
		b.WriteString(nextArg(string(*f.Kind)))
	}
	if sc, scoped := f.Caller.ScopeID(); scoped {
		b.WriteString(" AND ((kind = 'human' AND scope_id IS NULL) OR (admin = ")
		b.WriteString(nextArg(d.Bool(true)))
		b.WriteString(" AND scope_id IS NULL) OR scope_id = ")
		b.WriteString(nextArg(sc))
		b.WriteString(")")
	}
	if f.After != nil {
		p1a := nextArg(f.After.Name)
		p1b := nextArg(f.After.Name)
		p2 := nextArg(f.After.ID)
		b.WriteString(" AND ")
		b.WriteString(d.KeysetAfter("name", "id", p1a, p1b, p2))
	}
	b.WriteString(" ORDER BY name ASC, id ASC ")
	b.WriteString(d.Limit(nextArg(f.Limit + 1)))

	rows, err := q.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, false, s.db.Describe("identities: list", err)
	}
	defer func() { _ = rows.Close() }()

	items = make([]Listed, 0, f.Limit)
	for rows.Next() {
		it, serr := scanListed(rows.Scan)
		if serr != nil {
			return nil, false, s.db.Describe("identities: scan listed identity", serr)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, false, s.db.Describe("identities: iterate listed identities", err)
	}
	if len(items) > f.Limit {
		more = true
		items = items[:f.Limit]
	}
	return items, more, nil
}

// Describe returns one non-server identity visible to caller (access-30), or
// ports.ErrNotFound when absent or not visible.
func (s *Store) Describe(ctx context.Context, q dialect.Queryer, caller access.Principal, inboxes bool, id int64) (Listed, error) {
	if !validCaller(caller) {
		return Listed{}, ErrBadInput
	}
	if id <= 0 {
		return Listed{}, ports.ErrNotFound
	}

	d := s.db.Dialect()
	p := d.Placeholder
	args := []any{d.Bool(true), -store.SessionGrace.Milliseconds(), id}
	nextArg := func(v any) string {
		args = append(args, v)
		return p(len(args))
	}

	var b strings.Builder
	b.WriteString("SELECT id, name, kind, CASE WHEN admin = ")
	b.WriteString(p(1))
	b.WriteString(" THEN 1 ELSE 0 END, scope_id, retired_at, ")
	b.WriteString("CASE WHEN retired_at IS NULL AND EXISTS (SELECT 1 FROM sessions s WHERE s.identity_id = identities.id AND s.closed_at IS NULL AND s.lease_expires_at > ")
	b.WriteString(d.NowPlusMillis(p(2)))
	b.WriteString(") THEN 1 ELSE 0 END, ")
	b.WriteString(inboxSelectExpr(inboxes))
	b.WriteString(" FROM identities WHERE id = ")
	b.WriteString(p(3))
	b.WriteString(" AND kind <> 'server'")
	if sc, scoped := caller.ScopeID(); scoped {
		b.WriteString(" AND ((kind = 'human' AND scope_id IS NULL) OR (admin = ")
		b.WriteString(nextArg(d.Bool(true)))
		b.WriteString(" AND scope_id IS NULL) OR scope_id = ")
		b.WriteString(nextArg(sc))
		b.WriteString(")")
	}

	row := q.QueryRowContext(ctx, b.String(), args...)
	it, err := scanListed(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Listed{}, ports.ErrNotFound
	}
	if err != nil {
		return Listed{}, s.db.Describe("identities: describe", err)
	}
	return it, nil
}
