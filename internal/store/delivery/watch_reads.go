package delivery

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// A nil after uses each channel's cursor. The optional per-session
// overrides never turn into one query per watch. No literal depends on a
// request value, and repeats of the last pair keep the statement padded.
func (q *receiveQuery) watchFloor(ws []WatchQuery) string {
	var floor strings.Builder
	floor.WriteString("CASE se.id")
	for i := range watchWidth(len(ws)) {
		w := ws[min(i, len(ws)-1)]
		// Zero never matches a session. Keep exactly three statement widths,
		// including when some or all watches use their cursors.
		var id, after int64
		if w.After != nil {
			id, after = w.SessionID, *w.After
		}
		floor.WriteString(" WHEN " + q.Bind(id) + " THEN " + q.Bind(after))
	}
	if q.D.Engine() == dialect.Postgres {
		floor.WriteString(" ELSE CAST(NULL AS BIGINT) END")
	} else {
		floor.WriteString(" ELSE NULL END")
	}
	return floor.String()
}

// Evaluate all selected sessions and channels in one snapshot. Compute
// pending bounds once per channel before the ordered probe. Only messages
// inside those bounds need an exact membership test. A caller may set
// after below its cursor, so older, non-pending rows must stay visible.
func (q *receiveQuery) watchStatement(ws []WatchQuery, ids, changed []int64, detect bool) string {
	// Apply a session's optional after once, before joining all of its
	// cursors. Otherwise a merged CTE may evaluate a 1,000-arm CASE
	// for every subscription of every watcher.
	selectSessions := "(SELECT /*+ MATERIALIZE */ "
	if q.D.Engine() == dialect.Postgres {
		selectSessions = "MATERIALIZED (SELECT "
	}
	//nolint:gosec // SQL contains only fixed fragments and dialect placeholders.
	stmt := "WITH watching_sessions AS " + selectSessions + "se.id,se.identity_id," + q.watchFloor(ws) + " AS after_seq" +
		" FROM sessions se WHERE se.id IN " + q.watchIDs(ids) + " AND se.closed_at IS NULL AND se.lease_expires_at>" + q.D.NowPlusMillis(q.Bind(-store.SessionGrace.Milliseconds())) + ")," +
		" watching AS (SELECT r.session_id,sub.channel_id,COALESCE(se.after_seq,r.seq) AS floor_seq" +
		" FROM watching_sessions se JOIN cursors r ON r.session_id=se.id" +
		" JOIN subscriptions sub ON sub.id=r.subscription_id AND sub.identity_id=se.identity_id"
	// Event detection alone can narrow this read. Pad channels independently
	// to avoid a thousand extra binds for a single changed channel.
	if detect && len(changed) > 0 {
		stmt += " WHERE sub.channel_id IN " + q.watchIDs(changed)
	}
	stmt += "), pending AS (SELECT bi.session_id,bi.channel_id,MIN(bi.seq) AS first_seq,MAX(bi.seq) AS last_seq" +
		" FROM batch_items bi JOIN watching w ON w.session_id=bi.session_id AND w.channel_id=bi.channel_id AND bi.seq>w.floor_seq" +
		" GROUP BY bi.session_id,bi.channel_id)," +
		" waiting AS (SELECT b.session_id,b.channel_id,a.highest,a.amount FROM watching b" +
		" LEFT JOIN pending p ON p.session_id=b.session_id AND p.channel_id=b.channel_id" +
		" CROSS JOIN LATERAL (SELECT MAX(chosen.seq) AS highest,COUNT(*) AS amount FROM (" + q.watchCount(detect) + ") chosen) a WHERE a.amount>0)"
	return stmt + " SELECT se.id,i.id,i.name,i.kind,CASE WHEN i.admin=" + q.Bind(q.D.Bool(true)) + " THEN 1 ELSE 0 END," +
		"i.scope_id,ch.id,waiting.highest,waiting.amount" + q.permissionColumns() +
		" FROM waiting JOIN sessions se ON se.id=waiting.session_id JOIN identities i ON i.id=se.identity_id AND i.retired_at IS NULL" +
		" JOIN channels ch ON ch.id=waiting.channel_id AND ch.live_name IS NOT NULL" +
		permissionJoins("i.id") + " ORDER BY se.id,ch.id"
}

// Detection stops at the first eligible row. For the closing summary take
// at most MaxWakeCount per channel, newest first, so the highest seq stays
// exact even when the count saturates. Own messages never consume a slot.
// A long run of own messages can still be scanned (ADR 0005 Decision 51).
func (q *receiveQuery) watchCount(detect bool) string {
	// Keep two distinct SQL texts. Oracle must not pick the plan for
	// both reads by peeking at whichever limit is bound first. Only these
	// two code constants can reach FETCH FIRST.
	limit := MaxWakeCount
	if detect {
		limit = 1
	}
	bounds := "m.channel_id=b.channel_id AND m.seq>b.floor_seq"
	// The channel is a join key in a lateral. Include it in the order so
	// Oracle can stop the descending index walk without sorting the range.
	const order = " ORDER BY m.channel_id DESC,m.seq DESC"
	// The Oracle probe visits the channel index in descending order.
	// Reading the sender through the rowid keeps that walk index-only.
	// With a direct session_id filter Oracle sorted the whole range
	// before stopping. A NULL session id belongs to no live session.
	other := "COALESCE((SELECT owner_row.session_id FROM messages owner_row WHERE owner_row.ROWID=m.ROWID),0)<>b.session_id"
	if q.D.Engine() == dialect.Postgres {
		bounds = "(m.channel_id,m.seq)>(b.channel_id,b.floor_seq) AND m.channel_id<=b.channel_id"
		// All session IDs are positive. COALESCE retains sessionless messages.
		// In a 90k own-message fixture IS NULL OR <> estimated one qualifying
		// row, sorting a bitmap scan before LIMIT (875 ms for 100 watches).
		// COALESCE kept the ordered scan on msg_channel_seq_ix.
		other = "COALESCE(m.session_id,0)<>b.session_id"
	}
	return "SELECT m.seq FROM messages m WHERE " + bounds + " AND " + other +
		" AND (p.first_seq IS NULL OR m.seq<p.first_seq OR m.seq>p.last_seq OR NOT EXISTS" +
		" (SELECT 1 FROM batch_items bi WHERE bi.session_id=b.session_id AND bi.seq=m.seq))" +
		order + " FETCH FIRST " + strconv.Itoa(limit) + " ROWS ONLY"
}

// Deliverable computes the closing summary from one snapshot, including
// the current principal and ACL. A nil queryer uses the store pool. The
// receive page limit does not bound a watch's view of the channel.
func (s *Store) Deliverable(ctx context.Context, tx dialect.Queryer, ws []WatchQuery) (map[int64]Wake, error) {
	return s.watchSummary(ctx, tx, ws, nil, false)
}

// HasDeliverable returns the sessions with at least one eligible message.
// Nil probes all channels (initial lookup or overflow). An empty list
// means that a successful event read found no changed channels.
func (s *Store) HasDeliverable(ctx context.Context, tx dialect.Queryer, ws []WatchQuery, changed []int64) (map[int64]bool, error) {
	if changed != nil && len(changed) == 0 {
		return map[int64]bool{}, nil
	}
	answers, err := s.watchSummary(ctx, tx, ws, changed, true)
	if err != nil {
		return nil, err
	}
	hits := make(map[int64]bool, len(answers))
	for id := range answers {
		hits[id] = true
	}
	return hits, nil
}

func (s *Store) watchSummary(ctx context.Context, tx dialect.Queryer, ws []WatchQuery, changed []int64, detect bool) (map[int64]Wake, error) {
	if len(ws) > MaxWatchGroup || len(changed) > MaxWatchGroup {
		return nil, errors.New("delivery: watch group too large")
	}
	result := make(map[int64]Wake)
	if len(ws) == 0 {
		return result, nil
	}
	byID := make(map[int64]WatchQuery, len(ws))
	ids := make([]int64, len(ws))
	for i, w := range ws {
		if w.SessionID <= 0 || w.IdentityID <= 0 || len(w.Filter) > 100 || w.After != nil && *w.After < 0 {
			return nil, errors.New("delivery: invalid watch")
		}
		if _, ok := byID[w.SessionID]; ok {
			return nil, errors.New("delivery: duplicate watch session")
		}
		byID[w.SessionID] = w
		ids[i] = w.SessionID
	}
	q := receiveQuery{dialect.Binder{D: s.db.Dialect()}}
	stmt := q.watchStatement(ws, ids, changed, detect)
	if tx == nil {
		tx = s.db.SQL()
	}
	rows, err := tx.QueryContext(ctx, stmt, q.Args...)
	if err != nil {
		return nil, s.db.Describe("delivery: select watch candidates", err)
	}
	defer func() { _ = rows.Close() }()
	settings := access.NewSettings(s.opts.Inboxes, false)
	for rows.Next() {
		var session, who, channel, high int64
		var name, kind string
		var admin, n int
		var scope sql.NullInt64
		var permission channelPermission
		if err := permission.scan(rows, &session, &who, &name, &kind, &admin, &scope, &channel, &high, &n); err != nil {
			return nil, s.db.Describe("delivery: scan watch candidate", err)
		}
		w := byID[session]
		if w.IdentityID != who || w.Filter != nil && !slices.Contains(w.Filter, channel) {
			continue
		}
		caller := access.NewPrincipal(who, name, access.Kind(kind), admin == 1, nullableID(scope), time.Time{})
		if !permission.readable(caller, channel, settings) {
			continue
		}
		answer := result[session]
		answer.Highest = max(answer.Highest, high)
		answer.Count = min(MaxWakeCount, answer.Count+n)
		answer.Capped = answer.Count == MaxWakeCount
		answer.Channels = append(answer.Channels, channel)
		result[session] = answer
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("delivery: read watch candidates", err)
	}
	return result, nil
}

// ChangedChannels fetches at most one bounded page from the global seq
// index. A nil list signals overflow and includes all holds in the exact
// read. An empty, non-nil list means the interval carried no messages.
func (s *Store) ChangedChannels(ctx context.Context, after, through int64) ([]int64, error) {
	ids := []int64{}
	if through <= after {
		return ids, nil
	}
	d := s.db.Dialect()
	p := d.Placeholder
	//nolint:gosec // Fixed SQL and dialect placeholders only.
	stmt := "SELECT channel_id FROM messages WHERE seq>" + p(1) + " AND seq<=" + p(2) + " ORDER BY seq" + d.Limit(p(3))
	rows, err := s.db.SQL().QueryContext(ctx, stmt, after, through, MaxWatchGroup+1)
	if err != nil {
		return nil, s.db.Describe("delivery: watch commit interval", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, s.db.Describe("delivery: scan watch channel", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("delivery: read watch interval", err)
	}
	if len(ids) > MaxWatchGroup {
		return nil, nil
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

// SubscribedIdentities narrows one group to the identities with a
// subscription on a changed channel. Deliverable checks actual access.
func (s *Store) SubscribedIdentities(ctx context.Context, ids, channels []int64) (map[int64]bool, error) {
	if len(ids) > MaxWatchGroup || len(channels) > MaxWatchGroup {
		return nil, errors.New("delivery: watch group too large")
	}
	found := map[int64]bool{}
	if len(ids) == 0 || len(channels) == 0 {
		return found, nil
	}
	q := receiveQuery{dialect.Binder{D: s.db.Dialect()}}
	// Both lists share the same width, so there are three statement texts.
	width := watchWidth(max(len(ids), len(channels)))
	//nolint:gosec // Fixed SQL and dialect placeholders only.
	stmt := "SELECT DISTINCT identity_id FROM subscriptions WHERE identity_id IN " + q.paddedIDs(ids, width) + " AND channel_id IN " + q.paddedIDs(channels, width)
	rows, err := s.db.SQL().QueryContext(ctx, stmt, q.Args...)
	if err != nil {
		return nil, s.db.Describe("delivery: watch subscriptions", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, s.db.Describe("delivery: scan watch subscription", err)
		}
		found[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("delivery: read watch subscriptions", err)
	}
	return found, nil
}
