package messages

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// ErrBadQuery is a History or BySeqs call that is malformed: Before with
// After, a limit outside 1 to 200, a non-positive id or seq, too many seqs.
// No statement runs.
var ErrBadQuery = errors.New("messages: the query is not valid")

// The bounds of a read.
const (
	MaxLimit = 200
	MaxSeqs  = 500
)

// Message is a stored message with its sender's name.
type Message struct {
	Seq, ChannelID, SenderID int64
	SenderName               string
	SenderKind               access.Kind
	SessionID                *int64
	DisplayName              string
	CreatedAt                time.Time
	Type, Subject, Content   string
	Metadata                 map[string]string
	ReplyTo                  *int64
	ThreadRoot               int64
	Redacted                 bool
	SizeBytes                int
}

// HistoryQuery selects a page of a channel's messages (message-50).
type HistoryQuery struct {
	ChannelID     int64
	Before, After *int64 // not both
	Limit         int    // 1 to 200
	ThreadRoot    *int64
	SenderID      *int64
	Since, Until  *time.Time // both inclusive
}

// HistoryPage is one page. Without After the items are newest first and
// HasOlder is set; with After they are oldest first and HasNewer is set.
// LowestRetained is the channel's lowest seq, absent on an empty channel
// (message-51).
type HistoryPage struct {
	Items              []Message
	HasOlder, HasNewer *bool
	LowestRetained     *int64
}

// query builds a statement whose placeholders are numbered in text order,
// because go-ora binds positional arguments by occurrence.
type query struct {
	d    dialect.Dialect
	args []any
}

func (q *query) arg(v any) string {
	q.args = append(q.args, v)
	return q.d.Placeholder(len(q.args))
}

func ms(t time.Time) time.Time { return t.UTC().Truncate(time.Millisecond) }

const (
	liveChannelJoin = " JOIN channels c ON c.id = m.channel_id AND c.deleted_at IS NULL"
	senderJoin      = " JOIN identities i ON i.id = m.sender_id"
)

// selectMessages projects the same columns for History and BySeqs. Both
// callers supply a live-channel check and a fixed expression for the name.
func (q *query) selectMessages(senderName string) string {
	return "SELECT m.seq, m.channel_id, m.sender_id, " + senderName + ", m.sender_kind, m.session_id, m.display_name, m.created_at," +
		" m.msg_type, CASE WHEN m.redacted = " + q.arg(q.d.Bool(true)) + " THEN NULL ELSE m.subject END," +
		" CASE WHEN m.redacted = " + q.arg(q.d.Bool(true)) + " THEN NULL ELSE m.content END," +
		" m.reply_to, m.thread_root, CASE WHEN m.redacted = " + q.arg(q.d.Bool(true)) + " THEN 1 ELSE 0 END, m.size_bytes" +
		" FROM messages m"
}

func scanMessage(rows *sql.Rows) (Message, error) {
	var m Message
	var session, reply sql.NullInt64
	var display, subject, content sql.NullString
	var kind string
	var redacted int64
	if err := rows.Scan(&m.Seq, &m.ChannelID, &m.SenderID, &m.SenderName, &kind, &session, &display, &m.CreatedAt,
		&m.Type, &subject, &content, &reply, &m.ThreadRoot, &redacted, &m.SizeBytes); err != nil {
		return Message{}, err
	}
	m.SenderKind = access.Kind(kind)
	m.CreatedAt = m.CreatedAt.UTC()
	if session.Valid {
		m.SessionID = &session.Int64
	}
	if reply.Valid {
		m.ReplyTo = &reply.Int64
	}
	m.DisplayName = display.String
	m.Subject, m.Content = subject.String, content.String
	m.Redacted = redacted == 1
	if m.Redacted { // a redacted message returns no text (message-34)
		m.Subject, m.Content = "", ""
	}
	return m, nil
}

// run executes stmt and reads its messages, without their metadata.
func (s *Store) run(ctx context.Context, qr dialect.Queryer, q *query, stmt string, keep func(channelID int64) bool) ([]Message, error) {
	rows, err := qr.QueryContext(ctx, stmt, q.args...)
	if err != nil {
		return nil, s.db.Describe("messages: read", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, s.db.Describe("messages: scan", err)
		}
		if keep == nil || keep(m.ChannelID) {
			out = append(out, m)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("messages: read", err)
	}
	if err := rows.Close(); err != nil {
		return nil, s.db.Describe("messages: read", err)
	}
	return out, nil
}

// addMetadata fills Metadata of the messages that are not redacted, and reads
// only their rows: a redacted message's metadata never leaves the database.
func (s *Store) addMetadata(ctx context.Context, qr dialect.Queryer, items []Message) error {
	var ids []int64
	for _, m := range items {
		if !m.Redacted {
			ids = append(ids, m.Seq)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	q := &query{d: s.db.Dialect()}
	var in strings.Builder
	for i, id := range padded(ids) {
		if i > 0 {
			in.WriteString(", ")
		}
		in.WriteString(q.arg(id))
	}
	rows, err := qr.QueryContext(ctx, "SELECT seq, meta_key, meta_value FROM message_metadata WHERE seq IN ("+in.String()+")", q.args...) //nolint:gosec // only dialect placeholders are interpolated
	if err != nil {
		return s.db.Describe("messages: metadata", err)
	}
	defer func() { _ = rows.Close() }()
	bySeq := map[int64]map[string]string{}
	for rows.Next() {
		var seq int64
		var k, v string
		if err := rows.Scan(&seq, &k, &v); err != nil {
			return s.db.Describe("messages: metadata scan", err)
		}
		if bySeq[seq] == nil {
			bySeq[seq] = map[string]string{}
		}
		bySeq[seq][k] = v
	}
	if err := rows.Err(); err != nil {
		return s.db.Describe("messages: metadata", err)
	}
	for i := range items {
		if !items[i].Redacted {
			items[i].Metadata = bySeq[items[i].Seq]
		}
	}
	return nil
}

func positive(p *int64) bool { return p == nil || *p > 0 }

// Keep the original join and seq order for a fixed sender on both engines.
// On Postgres, treating that query as a channel range can read every
// channel key for a bitmap intersection with just a few sender keys.
type historyPath uint8

const (
	pgChannel historyPath = iota
	fixedSender
	oraChannel
)

func historyPathFor(engine dialect.Engine, sender *int64) historyPath {
	if sender != nil {
		return fixedSender
	}
	if engine == dialect.Oracle {
		return oraChannel
	}
	return pgChannel
}

// source checks one channel for the whole page. On Postgres a
// plain join can make even a two-row page sort the entire channel (#134).
// The correlated LIMIT keeps the single sender lookup on the inside of
// the ordered scan. The lowest-sequence read needs no sender.
func (p historyPath) source(channel string, withSender bool) string {
	if p == pgChannel {
		source := ""
		if withSender {
			source = " JOIN LATERAL (SELECT name FROM identities WHERE id = m.sender_id LIMIT 1) i ON true"
		}
		return source + " WHERE EXISTS (SELECT 1 FROM channels c WHERE c.id = " + channel + " AND c.deleted_at IS NULL) AND "
	}
	if p == fixedSender {
		return liveChannelJoin + senderJoin + " WHERE "
	}
	return liveChannelJoin + " WHERE "
}

// bounds takes dialect placeholders only. The unbounded forward
// scan finds the lowest retained sequence. All page bounds are exclusive.
func (p historyPath) bounds(channel, bound string, forward bool) (where, order string) {
	// Match both keys of msg_channel_seq_ix. Ordering by seq alone
	// can make Oracle sort the entire channel for a one-message page.
	order = " ORDER BY m.channel_id DESC, m.seq DESC"
	if forward {
		order = " ORDER BY m.channel_id, m.seq"
	}
	// With channel equality Postgres can drop channel_id from the sort
	// and scan msg_pk, filtering every other channel before the LIMIT.
	// Bound both ends to this channel and order by msg_channel_seq_ix.
	if p == pgChannel {
		lo, hi := "m.channel_id >= "+channel, "m.channel_id <= "+channel
		if bound != "" {
			key := "(" + channel + ", " + bound + ")"
			if forward {
				lo = "(m.channel_id, m.seq) > " + key
			} else {
				hi = "(m.channel_id, m.seq) < " + key
			}
		}
		return lo + " AND " + hi, order
	}

	where = "m.channel_id = " + channel
	if bound != "" {
		if forward {
			where += " AND m.seq > " + bound
		} else {
			where += " AND m.seq < " + bound
		}
	}
	if p == fixedSender {
		if forward {
			return where, " ORDER BY m.seq ASC"
		}
		return where, " ORDER BY m.seq DESC"
	}
	return where, order
}

// History reads a page of the channel's messages on a live channel; a hidden
// channel has none (channel-12). Limit+1 rows decide the has_older and
// has_newer flags.
func (s *Store) History(ctx context.Context, qr dialect.Queryer, h HistoryQuery) (HistoryPage, error) {
	switch {
	case h.ChannelID <= 0, h.Limit < 1, h.Limit > MaxLimit,
		h.Before != nil && h.After != nil,
		h.Before != nil && *h.Before <= 0, h.After != nil && *h.After < 0,
		!positive(h.ThreadRoot), !positive(h.SenderID):
		return HistoryPage{}, ErrBadQuery
	}
	d := s.db.Dialect()
	q := &query{d: d}
	path := historyPathFor(d.Engine(), h.SenderID)
	senderName := "i.name"
	if path == oraChannel {
		// The mandatory sender FK and the identities PK give one name.
		// Joining identities here can sort every remaining message
		// before the limit. Keep the lookup in the projection.
		senderName = "(SELECT i.name FROM identities i WHERE i.id=m.sender_id)"
	}
	stmt := q.selectMessages(senderName)
	channel := q.arg(h.ChannelID)
	var bound string
	if h.Before != nil {
		bound = q.arg(*h.Before)
	} else if h.After != nil {
		bound = q.arg(*h.After)
	}
	asc := h.After != nil
	where, order := path.bounds(channel, bound, asc)
	stmt += path.source(channel, true) + where
	if h.ThreadRoot != nil {
		stmt += " AND m.thread_root = " + q.arg(*h.ThreadRoot)
	}
	if h.SenderID != nil {
		stmt += " AND m.sender_id = " + q.arg(*h.SenderID)
	}
	if h.Since != nil {
		stmt += " AND m.created_at >= " + d.TimeParam(q.arg(ms(*h.Since)))
	}
	if h.Until != nil {
		stmt += " AND m.created_at <= " + d.TimeParam(q.arg(ms(*h.Until)))
	}
	stmt += order + d.Limit(q.arg(h.Limit+1)) //nolint:gosec // only dialect text and placeholders are interpolated
	items, err := s.run(ctx, qr, q, stmt, nil)
	if err != nil {
		return HistoryPage{}, err
	}
	more := len(items) > h.Limit
	if more {
		items = items[:h.Limit]
	}
	if err := s.addMetadata(ctx, qr, items); err != nil {
		return HistoryPage{}, err
	}
	page := HistoryPage{Items: items}
	if asc {
		page.HasNewer = &more
	} else {
		page.HasOlder = &more
	}
	low, err := s.lowest(ctx, qr, h.ChannelID)
	if err != nil {
		return HistoryPage{}, err
	}
	page.LowestRetained = low
	return page, nil
}

// lowest is the channel's lowest retained seq, nil on an empty channel.
func (s *Store) lowest(ctx context.Context, qr dialect.Queryer, channelID int64) (*int64, error) {
	d := s.db.Dialect()
	q := &query{d: d}
	channel := q.arg(channelID)
	path := historyPathFor(d.Engine(), nil)
	where, order := path.bounds(channel, "", true)
	var low int64
	err := qr.QueryRowContext(ctx,
		"SELECT m.seq FROM messages m"+path.source(channel, false)+where+
			order+d.Limit(q.arg(1)), q.args...).Scan(&low) //nolint:gosec // only dialect text and placeholders are interpolated
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil //nolint:nilnil // nil means an empty channel
	}
	if err != nil {
		return nil, s.db.Describe("messages: lowest retained", err)
	}
	return &low, nil
}

// padded returns ids repeated at the end up to the next bucket size (8, 16,
// 32 and so on), so an IN list takes few distinct shapes and Oracle parses
// few distinct statements. A repeated value in an IN list matches a row once.
func padded(ids []int64) []int64 {
	n := 8
	for n < len(ids) {
		n *= 2
	}
	out := slices.Clone(ids)
	for len(out) < n {
		out = append(out, ids[len(ids)-1])
	}
	return out
}

// BySeqs returns the listed messages that still exist on live channels, in
// seq order. A seq that is not a message is left out; a repeated seq is read
// once. keep is required: it is applied to each row's channel before the row
// is returned (and before its metadata is read), so a caller cannot read a
// channel it may not read. A nil keep is ErrBadQuery.
func (s *Store) BySeqs(ctx context.Context, qr dialect.Queryer, seqs []int64, keep func(channelID int64) bool) ([]Message, error) {
	if keep == nil || len(seqs) > MaxSeqs {
		return nil, ErrBadQuery
	}
	if len(seqs) == 0 {
		return nil, nil
	}
	uniq := slices.Clone(seqs)
	slices.Sort(uniq)
	uniq = slices.Compact(uniq)
	if uniq[0] <= 0 {
		return nil, ErrBadQuery
	}
	q := &query{d: s.db.Dialect()}
	stmt := q.selectMessages("i.name") + liveChannelJoin + senderJoin + " WHERE m.seq IN ("
	for i, seq := range padded(uniq) {
		if i > 0 {
			stmt += ", "
		}
		stmt += q.arg(seq)
	}
	stmt += ") ORDER BY m.seq ASC"
	items, err := s.run(ctx, qr, q, stmt, keep) //nolint:gosec // only dialect placeholders are interpolated
	if err != nil {
		return nil, err
	}
	if err := s.addMetadata(ctx, qr, items); err != nil {
		return nil, err
	}
	return items, nil
}
