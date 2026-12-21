package delivery

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// Number binds in textual order, including repeated values for go-ora.
type receiveQuery struct {
	d    dialect.Dialect
	args []any
}

func (q *receiveQuery) bind(v any) string {
	q.args = append(q.args, v)
	return q.d.Placeholder(len(q.args))
}

// Use the same statement widths for IN lists and CASE expressions.
func bindWidth(size int) int {
	// shortcut: the inbox is the only extra stream at the subscription
	// ceiling. When adding the tag feed, extend this width and
	// add TestSubscriptionCap_TagFeedNotCounted.
	if size == 101 {
		return size
	}
	return decimalWidth(size)
}

func decimalWidth(size int) int {
	n := 1
	for n < size {
		n *= 10
	}
	return n
}

// ids builds a nonempty IN list in one of five sizes. Repeating the last
// value avoids a different statement for every filter or page length.
func (q *receiveQuery) ids(ids []int64) string {
	return q.paddedIDs(ids, bindWidth(len(ids)))
}

func (q *receiveQuery) paddedIDs(ids []int64, width int) string {
	fields := make([]string, width)
	for i := range fields {
		fields[i] = q.bind(ids[min(i, len(ids)-1)])
	}
	return "(" + strings.Join(fields, ",") + ")"
}

// With an existing batch, read its original channel selection even if the
// filter or subscription changed. Otherwise skip idle channels in SQL and
// constrain every subsequent read to the same committed high-water mark.
func (s *Store) readable(ctx context.Context, tx dialect.Queryer, p ReceiveParams, high int64, pending bool) ([]*deliveryStream, error) {
	if !pending && p.Filter != nil && len(p.Filter) == 0 {
		return nil, nil
	}
	q := receiveQuery{d: s.db.Dialect()}
	// Every ordinary grant that can apply to this principal fits in four
	// columns. The decision, including scope, inbox visibility and read,
	// belongs to access.MayRead. Neither join multiplies subscriptions.
	source := "r.subscription_id,sub.channel_id,r.seq,COALESCE(r.gap_from_seq,0),r.seq"
	from := "cursors r JOIN subscriptions sub ON sub.id=r.subscription_id JOIN channels ch ON ch.id=sub.channel_id"
	if pending {
		source = "r.subscription_id,r.channel_id,r.end_seq,COALESCE(r.gap_from_seq,0),COALESCE(r.gap_to_seq,0)"
		from = "batch_channels r JOIN channels ch ON ch.id=r.channel_id"
	}
	//nolint:gosec // Fixed projections and joins. Every input is a bind.
	stmt := "SELECT " + source + q.permissionColumns() + " FROM " + from + permissionJoins(q.bind(p.Caller.IdentityID())) +
		" WHERE r.session_id=" + q.bind(p.SessionID) + " AND ch.live_name IS NOT NULL"
	if !pending {
		stmt += " AND sub.identity_id=" + q.bind(p.Caller.IdentityID()) +
			" AND EXISTS (SELECT 1 FROM messages m WHERE m.channel_id=ch.id AND m.seq>r.seq AND m.seq<=" + q.bind(high) + ")"
		if len(p.Filter) != 0 {
			stmt += " AND ch.id IN " + q.ids(p.Filter)
		}
	}
	rows, err := tx.QueryContext(ctx, stmt, q.args...)
	if err != nil {
		return nil, s.db.Describe("delivery: select receiving channels", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*deliveryStream
	for rows.Next() {
		var stream deliveryStream
		var permission channelPermission
		if err := permission.scan(rows, &stream.subscription, &stream.channel, &stream.end, &stream.from, &stream.to); err != nil {
			return nil, s.db.Describe("delivery: scan receiving channel", err)
		}
		if permission.readable(p.Caller, stream.channel, p.Settings) {
			out = append(out, &stream)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("delivery: read receiving channels", err)
	}
	return out, nil
}

// Filtering, receive and watch use the same channel owner and four
// possible grants. Keep visibility, scope and admin policy in access.
func (q *receiveQuery) permissionColumns() string {
	return ",ch.live_name,ch.kind,ch.scope_id,o.id,o.name,o.kind," +
		"CASE WHEN o.admin=" + q.bind(q.d.Bool(true)) + " THEN 1 ELSE 0 END,o.scope_id,o.retired_at," +
		"COALESCE(ai.permissions,0),COALESCE(ge.permissions,0),COALESCE(ga.permissions,0),COALESCE(gh.permissions,0)"
}

// The identity expression is a placeholder or a fixed column reference.
func permissionJoins(identity string) string {
	return " LEFT JOIN identities o ON o.id=ch.owner_id" +
		" LEFT JOIN acl_identities ai ON ai.channel_id=ch.id AND ai.identity_id=" + identity +
		" LEFT JOIN acl_groups ge ON ge.channel_id=ch.id AND ge.group_name='everyone'" +
		" LEFT JOIN acl_groups ga ON ga.channel_id=ch.id AND ga.group_name='admins'" +
		" LEFT JOIN acl_groups gh ON gh.channel_id=ch.id AND gh.group_name='humans'"
}

type channelPermission struct {
	name, kind                     string
	scope, owner, ownerScope       sql.NullInt64
	ownerName, ownerKind           sql.NullString
	admin                          int
	retired                        sql.NullTime
	mine, everyone, admins, humans access.Permissions
}

func (c *channelPermission) scan(rows *sql.Rows, prefix ...any) error {
	return rows.Scan(append(prefix, &c.name, &c.kind, &c.scope, &c.owner, &c.ownerName, &c.ownerKind, &c.admin, &c.ownerScope, &c.retired, &c.mine, &c.everyone, &c.admins, &c.humans)...)
}

func (c *channelPermission) inputs(p access.Principal, channelID int64) (access.ChannelView, []access.Entry) {
	var o *access.IdentityView
	if c.owner.Valid {
		v := access.NewIdentityView(c.owner.Int64, c.ownerName.String, access.Kind(c.ownerKind.String), c.admin == 1, nullableID(c.ownerScope), c.retired.Valid)
		o = &v
	}
	channel := access.NewChannelView(channelID, c.name, access.ChannelKind(c.kind), nullableID(c.scope), o, false)
	acl := []access.Entry{access.NewEntry(p.IdentityID(), "", c.mine), access.NewEntry(0, "everyone", c.everyone), access.NewEntry(0, "admins", c.admins), access.NewEntry(0, "humans", c.humans)}
	return channel, acl
}
func (c *channelPermission) readable(p access.Principal, channelID int64, settings access.Settings) bool {
	channel, acl := c.inputs(p, channelID)
	if channel.Kind() == access.ChannelMemory && p.Kind() != access.Human {
		return false
	}
	return access.MayRead(p, channel, acl, settings)
}

func nullableID(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

// Order by the full key of msg_channel_seq_ix. In a lateral query Oracle
// treats channel equality as a join, so ordering by seq alone can sort
// the entire channel. Postgres needs both tuple bounds to avoid walking
// the global sequence index past unrelated channels.
func (q *receiveQuery) page(after string, high int64, count int) string {
	const fields = "SELECT m.seq,m.channel_id,m.size_bytes,m.session_id FROM messages m WHERE "
	end := q.bind(high)
	ordered := " ORDER BY m.channel_id,m.seq" + q.d.Limit(q.bind(count))
	if q.d.Engine() == dialect.Postgres {
		return fields + "(m.channel_id,m.seq)>(sub.channel_id," + after +
			") AND (m.channel_id,m.seq)<=(sub.channel_id," + end + ")" + ordered
	}
	return fields + "m.channel_id=sub.channel_id AND m.seq>" + after + " AND m.seq<=" + end + ordered
}

// A round fits in one statement at the subscription cap plus the inbox.
// Split only for older identities above Oracle's IN-list limit.
func (s *Store) readPages(ctx context.Context, tx dialect.Queryer, p ReceiveParams, high int64, streams []*deliveryStream) error {
	for group := range slices.Chunk(streams, 1000) {
		if err := s.readGroup(ctx, tx, p, high, group); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) readGroup(ctx context.Context, tx dialect.Queryer, p ReceiveParams, high int64, streams []*deliveryStream) error {
	type buffer struct {
		stream *deliveryStream
		start  int
	}
	byChannel := make(map[int64]buffer, len(streams))
	q := receiveQuery{d: s.db.Dialect()}
	ids := make([]int64, bindWidth(len(streams)))
	var floors strings.Builder
	floors.WriteString("CASE sub.channel_id")
	for i := range ids {
		v := streams[min(i, len(streams)-1)]
		ids[i] = v.channel
		byChannel[v.channel] = buffer{v, len(v.page)}
		// Seek past the fetched tail, even if that channel still has
		// unread rows. Only the merge can move the batch end.
		after := v.end
		if len(v.page) != 0 {
			after = v.page[len(v.page)-1].seq
		}
		floors.WriteString(" WHEN " + q.bind(v.channel) + " THEN " + q.bind(after))
	}
	floors.WriteString(" ELSE c.seq END")
	//nolint:gosec // Fixed SQL and numbered placeholders. All inputs are bound.
	stmt := "SELECT page.seq,page.channel_id,page.size_bytes,page.session_id FROM cursors c" +
		" JOIN subscriptions sub ON sub.id=c.subscription_id CROSS JOIN LATERAL (" +
		q.page(floors.String(), high, p.Count) +
		") page WHERE c.session_id=" + q.bind(p.SessionID) + " AND sub.channel_id IN " + q.ids(ids) +
		" ORDER BY page.channel_id,page.seq"
	rows, err := tx.QueryContext(ctx, stmt, q.args...)
	if err != nil {
		return s.db.Describe("delivery: select message page", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var item candidate
		var channel int64
		var sender sql.NullInt64
		if err := rows.Scan(&item.seq, &channel, &item.size, &sender); err != nil {
			return s.db.Describe("delivery: scan message page", err)
		}
		item.own = sender.Valid && sender.Int64 == p.SessionID
		v := byChannel[channel].stream
		v.page = append(v.page, item)
	}
	if err := rows.Err(); err != nil {
		return s.db.Describe("delivery: read message page", err)
	}
	for _, b := range byChannel {
		b.stream.full = len(b.stream.page)-b.start == p.Count
	}
	return nil
}
