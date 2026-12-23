package delivery

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// CheckFilter applies access-15 to every named channel in one read. Scope
// failures, missing channels and invisible unsubscribed channels all yield
// the same not-found response. This only authorizes naming a channel.
// Hand-out and acknowledgement independently check current read access.
func (s *Store) CheckFilter(ctx context.Context, tx dialect.Queryer, p access.Principal, ids []int64, settings access.Settings) error {
	if len(ids) == 0 {
		return nil
	}
	if len(ids) > 100 {
		return errors.New("delivery: too many filter channels")
	}
	q := receiveQuery{dialect.Binder{D: s.db.Dialect()}}
	//nolint:gosec // Fixed joins and dialect placeholders only.
	stmt := "SELECT ch.id,sub.id" + q.permissionColumns() +
		" FROM channels ch LEFT JOIN subscriptions sub ON sub.channel_id=ch.id AND sub.identity_id=" + q.Bind(p.IdentityID()) +
		permissionJoins(q.Bind(p.IdentityID())) +
		" WHERE ch.live_name IS NOT NULL AND ch.id IN " + q.ids(ids)
	rows, err := tx.QueryContext(ctx, stmt, q.Args...)
	if err != nil {
		return s.db.Describe("delivery: load filter channels", err)
	}
	defer func() { _ = rows.Close() }()
	seen := 0
	for rows.Next() {
		var id int64
		var subscription sql.NullInt64
		var permission channelPermission
		if err := permission.scan(rows, &id, &subscription); err != nil {
			return s.db.Describe("delivery: scan filter channel", err)
		}
		ch, acl := permission.inputs(p, id)
		if !access.FilterChannel(p, ch, acl, subscription.Valid, settings).Allowed() {
			return ports.ErrNotFound
		}
		seen++
	}
	if err := rows.Err(); err != nil {
		return s.db.Describe("delivery: read filter channels", err)
	}
	// The request schema requires distinct IDs. Each join has at most one
	// match, and repeating an IN-list value to pad the query adds no rows.
	if seen != len(ids) {
		return ports.ErrNotFound
	}
	return nil
}
