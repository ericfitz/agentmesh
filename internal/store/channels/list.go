package channels

import (
	"context"
	"errors"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// ListFilter selects a page. Caller and filters always come from the request.
type ListFilter struct {
	Caller     access.Principal
	Settings   access.Settings
	Kind       *access.ChannelKind
	ScopeID    *int64
	Subscribed *bool
	After      *cursor.Position
	Limit      int
}

// Listed includes the caller's subscription, independent of the grants.
type Listed struct {
	View       access.ChannelView
	Subscribed bool
}

// List applies all visibility and request filters before the page bound.
func (s *Store) List(ctx context.Context, q dialect.Queryer, f ListFilter) (items []Listed, more bool, err error) {
	dec, err := access.Decide(&f.Caller, "list_channels", access.ServerFacts("list_channels"))
	if err != nil {
		return nil, false, err
	}
	if !dec.Allowed() {
		return nil, false, access.ErrBadPrincipal
	}
	if f.Limit < 1 || f.Limit > 200 {
		return nil, false, errors.New("channels: invalid page size")
	}
	if f.After != nil && f.After.Name == "" {
		return nil, false, cursor.ErrInvalid
	}
	stmt, args := listQuery(s.db.Dialect(), f)
	rows, err := q.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, false, s.db.Describe("channels: list", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var sub int
		ch, err := scanChannel(rows, &sub)
		if err != nil {
			return nil, false, s.db.Describe("channels: scan list", err)
		}
		if len(items) == f.Limit {
			more = true
			continue
		}
		items = append(items, Listed{View: ch.View, Subscribed: sub == 1})
	}
	if err := rows.Err(); err != nil {
		return nil, false, s.db.Describe("channels: read list", err)
	}
	return items, more, nil
}

// The inline view gives the subscription flag a name and leaves one
// unambiguous (live_name,id) key for Dialect.KeysetAfter. Bind in textual
// order: go-ora takes a separate argument per occurrence.
func listQuery(d dialect.Dialect, f ListFilter) (string, []any) {
	p := f.Caller
	args := []any{d.Bool(true)}
	bind := func(v any) string { args = append(args, v); return d.Placeholder(len(args)) }
	stmt := "SELECT v.* FROM (SELECT " + channelColumns(d) +
		", CASE WHEN EXISTS (SELECT 1 FROM subscriptions s WHERE s.channel_id=c.id AND s.identity_id=" + bind(p.IdentityID()) +
		") THEN 1 ELSE 0 END AS subscribed" + channelFrom + " WHERE c.live_name IS NOT NULL) v WHERE 1=1"
	scope, scoped := p.ScopeID()
	if scoped {
		stmt += " AND v.scope_id = " + bind(scope)
	}
	// access-13: an administrator sees every ordinary channel. A live
	// inbox follows its owner, never a stored ACL (channel-07, access-30).
	chat := "v.kind IN ('chat','tasks','memory')"
	if !p.Admin() {
		groups := "g.group_name = 'everyone'"
		if p.Kind() == access.Human {
			groups = "g.group_name IN ('everyone','humans')"
		}
		chat += " AND (EXISTS (SELECT 1 FROM acl_groups g WHERE g.channel_id=v.id AND " + groups + ")" +
			" OR EXISTS (SELECT 1 FROM acl_identities a WHERE a.channel_id=v.id AND a.identity_id=" + bind(p.IdentityID()) + "))"
	}
	visible := "(" + chat + ")"
	if f.Settings.Inboxes() {
		// A scoped caller has already passed the channel scope gate. Since
		// inbox and owner scopes agree this also implies owner visibility.
		visible += " OR (v.kind='inbox' AND v.owner_retired IS NULL AND v.owner_kind IN ('agent','human')" +
			" AND ((v.scope_id IS NULL AND v.owner_scope IS NULL) OR " +
			"(v.scope_id=v.owner_scope AND v.owner_kind='agent' AND v.owner_admin=0)))"
	}
	stmt += " AND (" + visible + ")"
	if f.Kind != nil {
		stmt += " AND v.kind = " + bind(string(*f.Kind))
	}
	if f.ScopeID != nil {
		stmt += " AND v.scope_id = " + bind(*f.ScopeID)
	}
	if f.Subscribed != nil {
		if *f.Subscribed {
			stmt += " AND v.subscribed = 1"
		} else {
			stmt += " AND v.subscribed = 0"
		}
	}
	if a := f.After; a != nil {
		stmt += " AND " + d.KeysetAfter("live_name", "id", bind(a.Name), bind(a.Name), bind(a.ID))
	}
	stmt += " ORDER BY live_name, id" + d.Limit(bind(f.Limit+1))
	return stmt, args
}
