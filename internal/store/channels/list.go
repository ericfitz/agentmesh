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
	args := &dialect.Binder{D: d}
	bind := args.Bind
	stmt := "SELECT v.* FROM " + liveSelect(args)
	stmt += ", CASE WHEN EXISTS (SELECT 1 FROM subscriptions s WHERE s.channel_id=c.id AND s.identity_id=" + bind(p.IdentityID()) +
		") THEN 1 ELSE 0 END AS subscribed" + liveFrom + " v WHERE 1=1"
	stmt += " AND " + Condition(args, p, f.Settings, false)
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
	return stmt, args.Args
}

func liveSelect(b *dialect.Binder) string {
	return "(SELECT " + channelColumns(b.Bind(b.D.Bool(true)))
}

const liveFrom = channelFrom + " WHERE c.live_name IS NOT NULL)"

// LiveView is the inline view of live channels, to be named v.
func LiveView(b *dialect.Binder) string { return liveSelect(b) + liveFrom }

// Condition selects from v the channels p sees (access-13) or, with read,
// those on which p itself holds read: the SQL form of access.MayRead, without
// an administrator's shortcut (access-11). p must be a principal that
// access.Decide accepts.
func Condition(b *dialect.Binder, p access.Principal, s access.Settings, read bool) string {
	stmt := ""
	if scope, scoped := p.ScopeID(); scoped {
		stmt = "v.scope_id = " + b.Bind(scope) + " AND "
	}
	// access-13: an administrator sees every ordinary channel. A live
	// inbox follows its owner, never a stored ACL (channel-07, access-30).
	chat := "v.kind IN ('chat','tasks','memory')"
	if read || !p.Admin() {
		groups := "g.group_name = 'everyone'"
		switch {
		case p.Admin() && p.Kind() == access.Human:
			groups = "g.group_name IN ('everyone','humans','admins')"
		case p.Admin():
			groups = "g.group_name IN ('everyone','admins')"
		case p.Kind() == access.Human:
			groups = "g.group_name IN ('everyone','humans')"
		}
		mine := ""
		if read {
			// The read bit (access.Read is 1).
			groups += " AND MOD(g.permissions, 2) >= 1"
			mine = " AND MOD(a.permissions, 2) >= 1"
		}
		chat += " AND (EXISTS (SELECT 1 FROM acl_groups g WHERE g.channel_id=v.id AND " + groups + ")" +
			" OR EXISTS (SELECT 1 FROM acl_identities a WHERE a.channel_id=v.id" + mine + " AND a.identity_id=" + b.Bind(p.IdentityID()) + "))"
	}
	visible := "(" + chat + ")"
	if s.Inboxes() {
		// A scoped caller has already passed the channel scope gate. Since
		// inbox and owner scopes agree this also implies owner visibility.
		inbox := "v.kind='inbox' AND v.owner_retired IS NULL AND v.owner_kind IN ('agent','human')" +
			" AND ((v.scope_id IS NULL AND v.owner_scope IS NULL) OR " +
			"(v.scope_id=v.owner_scope AND v.owner_kind='agent' AND v.owner_admin=0))"
		if read {
			// channel-07: only the owner reads an inbox.
			inbox += " AND v.inbox_owner = " + b.Bind(p.IdentityID())
		}
		visible += " OR (" + inbox + ")"
	}
	return stmt + "(" + visible + ")"
}
