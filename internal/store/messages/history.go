package messages

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/store"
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
	// MaxScan is the per-page scan budget for filtered history reads
	// (message-50, ADR 0005 Decision 58).
	MaxScan = 1000
	// MaxPageBytes is the content byte bound for history pages and receive
	// batches (1 MiB of stored size_bytes; message-50, delivery-22).
	MaxPageBytes = 1 << 20
	// MaxMessageSizeBytes is the maximum stored size_bytes of one valid chat
	// message (64 KiB content + 200 B subject + 32 metadata entries).
	MaxMessageSizeBytes = store.MaxTextBytes + MaxSubjectBytes + MaxMetadataEntries*(MaxMetaKeyBytes+MaxMetaValueBytes)
)

// EffectiveSizeBytes fails closed when a stored size_bytes value is outside the
// valid range: non-positive values count as MaxMessageSizeBytes (never 0), and
// values above MaxPageBytes clamp to MaxPageBytes so addition cannot overflow.
func EffectiveSizeBytes(sizeBytes int) int {
	if sizeBytes <= 0 {
		return MaxMessageSizeBytes
	}
	if sizeBytes > MaxPageBytes {
		return MaxPageBytes
	}
	return sizeBytes
}

// PageFits reports whether adding a message of itemSize bytes fits within
// MaxPageBytes alongside count already-selected messages consuming used bytes.
// The first matching message (count == 0) is always included (message-50,
// delivery-22); this is bounded because every valid message is: a chat message
// by MaxMessageSizeBytes (~98 KiB), a task or memory message by its field
// bounds (~132 KiB: description or content, subject, tags, metadata and context),
// an acl_change by the two ACLs it holds (~150 KiB, access-25).
func PageFits(used, itemSize, count int) bool {
	if count == 0 {
		return true
	}
	return EffectiveSizeBytes(itemSize) <= MaxPageBytes-used
}

// Sized is a revision a page may hold, with its message's size_bytes.
type Sized struct {
	Key  RevisionKey
	Size int64
}

// Cut takes a page from the front of rest: at most limit revisions and
// MaxPageBytes, the first whatever its size (task-65, memory-07). more reports
// that some are left.
func Cut(rest []Sized, limit int) (keys []RevisionKey, more bool) {
	used := 0
	for _, r := range rest {
		if len(keys) == limit || !PageFits(used, int(r.Size), len(keys)) {
			return keys, true
		}
		used += EffectiveSizeBytes(int(r.Size))
		keys = append(keys, r.Key)
	}
	return keys, false
}

// Sizes runs a statement that selects a revision's id, number and size_bytes.
func (s *Store) Sizes(ctx context.Context, q dialect.Queryer, stmt string, args ...any) ([]Sized, error) {
	rows, err := q.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, s.db.Describe("messages: page sizes", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Sized
	for rows.Next() {
		var r Sized
		if err := rows.Scan(&r.Key.ID, &r.Key.Revision, &r.Size); err != nil {
			return nil, s.db.Describe("messages: page sizes scan", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("messages: page sizes", err)
	}
	return out, nil
}

// RevisionSizes is Sizes for a history page of the task or memory id, as kind
// says: at most limit+1 revisions below `before` (0: from the newest), newest
// first. A before that is no revision of id is cursor.ErrInvalid.
func (s *Store) RevisionSizes(ctx context.Context, q dialect.Queryer, kind string, id, before int64, limit int) ([]Sized, error) {
	d := s.db.Dialect()
	p := d.Placeholder
	below := before
	if before == 0 {
		below = math.MaxInt64
	} else {
		var n int
		err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages WHERE "+kind+"_id = "+p(1)+" AND "+kind+"_revision = "+p(2), id, before).Scan(&n) //nolint:gosec // only constant text and dialect placeholders are interpolated
		if err != nil {
			return nil, s.db.Describe("messages: "+kind+" history cursor", err)
		}
		if n == 0 {
			return nil, cursor.ErrInvalid
		}
	}
	return s.Sizes(ctx, q, "SELECT "+kind+"_id, "+kind+"_revision, size_bytes FROM messages"+ //nolint:gosec // only constant text and dialect placeholders are interpolated
		" WHERE "+kind+"_id = "+p(1)+" AND "+kind+"_revision < "+p(2)+" ORDER BY "+kind+"_revision DESC"+d.Limit(p(3)), id, below, limit+1)
}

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
	Detail                   string          // set when Type is "acl_change" or "notice": see AppendEvent
	Task                     *TaskRevision   // set when Type is "task" and the revision is stored
	Memory                   *MemoryRevision // set when Type is "memory" and the revision is stored
	Deleted                  *RevisionKey    // set instead of Task or Memory on the final message of a deleted one (task-24, memory-05)
	revision                 RevisionKey     // the row's task or memory id and revision
}

// HistoryQuery selects a page of a channel's messages (message-50).
type HistoryQuery struct {
	ChannelID     int64
	Before, After *int64 // not both
	Limit         int    // 1 to 200
	ThreadRoot    *int64
	SenderID      *int64
	Since, Until  *time.Time // both inclusive
	// HidePruned, set for an agent, leaves the messages of pruned memories out
	// of the page and of the lowest retained seq (memory-41).
	HidePruned bool
}

// unpruned is the condition HidePruned adds. It binds one value, so it is
// built where its text goes.
func (q *query) unpruned() string {
	return " AND NOT EXISTS (SELECT 1 FROM memories p WHERE p.id = m.memory_id AND p.pruned = " + q.Bind(q.D.Bool(true)) + ")"
}

// HistoryPage is one page. Without After the items are newest first and
// HasOlder is set (with NextBefore whenever HasOlder is true); with After they
// are oldest first and HasNewer is set (with NextAfter whenever HasNewer is
// true). LowestRetained is the channel's lowest seq, absent on an empty channel
// (message-50, message-51).
type HistoryPage struct {
	Items                 []Message
	HasOlder, HasNewer    *bool
	NextBefore, NextAfter *int64
	LowestRetained        *int64
}

// query builds a statement whose placeholders are numbered in text order,
// because go-ora binds positional arguments by occurrence.
type query struct{ dialect.Binder }

func ms(t time.Time) time.Time { return t.UTC().Truncate(time.Millisecond) }

const (
	liveChannelJoin = " JOIN channels c ON c.id = m.channel_id AND c.deleted_at IS NULL"
	senderJoin      = " JOIN identities i ON i.id = m.sender_id"
)

// selectMessages projects all columns for BySeqs with the sender name from
// identities (joined by BySeqs).
func (q *query) selectMessages() string {
	return "SELECT m.seq, m.channel_id, m.sender_id, i.name, m.sender_kind, m.session_id, m.display_name, m.created_at," +
		" m.msg_type, CASE WHEN m.redacted = " + q.Bind(q.D.Bool(true)) + " THEN NULL ELSE m.subject END," +
		" CASE WHEN m.redacted = " + q.Bind(q.D.Bool(true)) + " THEN NULL ELSE m.content END," +
		" m.reply_to, m.thread_root, CASE WHEN m.redacted = " + q.Bind(q.D.Bool(true)) + " THEN 1 ELSE 0 END, m.size_bytes," +
		// At most one pair is set (msg_task_ck, msg_memory_ck).
		" COALESCE(m.task_id, m.memory_id), COALESCE(m.task_revision, m.memory_revision), m.detail" +
		" FROM messages m"
}

func scanMessage(rows *sql.Rows) (Message, error) {
	var m Message
	var session, reply, itemID, revision sql.NullInt64
	var display, subject, content, detail sql.NullString
	var kind string
	var redacted int64
	if err := rows.Scan(&m.Seq, &m.ChannelID, &m.SenderID, &m.SenderName, &kind, &session, &display, &m.CreatedAt,
		&m.Type, &subject, &content, &reply, &m.ThreadRoot, &redacted, &m.SizeBytes, &itemID, &revision, &detail); err != nil {
		return Message{}, err
	}
	m.SenderKind = access.Kind(kind)
	m.revision = RevisionKey{ID: itemID.Int64, Revision: revision.Int64}
	m.CreatedAt = m.CreatedAt.UTC()
	if session.Valid {
		m.SessionID = &session.Int64
	}
	if reply.Valid {
		m.ReplyTo = &reply.Int64
	}
	m.DisplayName = display.String
	m.Subject, m.Content, m.Detail = subject.String, content.String, detail.String
	m.Redacted = redacted == 1
	if m.Redacted { // a redacted message returns no text (message-34)
		m.Subject, m.Content = "", ""
	}
	return m, nil
}

// run executes stmt and reads its messages, without their metadata.
func (s *Store) run(ctx context.Context, qr dialect.Queryer, q *query, stmt string, keep func(channelID int64) bool) ([]Message, error) {
	rows, err := qr.QueryContext(ctx, stmt, q.Args...)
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
		if keep(m.ChannelID) {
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
	q := &query{dialect.Binder{D: s.db.Dialect()}}
	var in strings.Builder
	for i, id := range padded(ids) {
		if i > 0 {
			in.WriteString(", ")
		}
		in.WriteString(q.Bind(id))
	}
	rows, err := qr.QueryContext(ctx, "SELECT seq, meta_key, meta_value FROM message_metadata WHERE seq IN ("+in.String()+")", q.Args...) //nolint:gosec // only dialect placeholders are interpolated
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

// Phase 1 always drives msg_channel_seq_ix (channel_id, seq) or
// msg_channel_thread_seq_ix (channel_id, thread_root, seq). msg_sender_id_ix
// remains in the schema solely for foreign key msg_sender_id_fk and is never
// used for history reads (ADR 0005 Decision 58).

// historySource checks one live channel without joining identities. On Postgres
// a plain join can make even a small page sort the entire channel (#134).
func historySource(engine dialect.Engine, channel string) string {
	if engine == dialect.Postgres {
		return " WHERE EXISTS (SELECT 1 FROM channels c WHERE c.id = " + channel + " AND c.deleted_at IS NULL) AND "
	}
	return liveChannelJoin + " WHERE "
}

// historyBounds takes dialect placeholders only. The unbounded forward scan
// finds the lowest retained sequence. All page bounds are exclusive. When
// threadRoot is non-empty, both bounds and ORDER BY match
// msg_channel_thread_seq_ix; otherwise they match msg_channel_seq_ix.
func historyBounds(engine dialect.Engine, channel, threadRoot, bound string, forward bool) (where, order string) {
	// Match all leading keys of msg_channel_seq_ix (or msg_channel_thread_seq_ix):
	// ordering by seq alone can sort the whole channel on Oracle (#147), and
	// channel equality can make Postgres drop channel_id and scan msg_pk (#134).
	cols, vals := "m.channel_id", channel
	order = " ORDER BY m.channel_id DESC, m.seq DESC"
	if forward {
		order = " ORDER BY m.channel_id, m.seq"
	}
	if threadRoot != "" {
		cols, vals = "(m.channel_id, m.thread_root)", "("+channel+", "+threadRoot+")"
		order = " ORDER BY m.channel_id DESC, m.thread_root DESC, m.seq DESC"
		if forward {
			order = " ORDER BY m.channel_id, m.thread_root, m.seq"
		}
	}
	if engine == dialect.Postgres {
		lo, hi := cols+" >= "+vals, cols+" <= "+vals
		if bound != "" {
			keyCols, keyVals := "(m.channel_id, m.seq)", "("+channel+", "+bound+")"
			if threadRoot != "" {
				keyCols, keyVals = "(m.channel_id, m.thread_root, m.seq)", "("+channel+", "+threadRoot+", "+bound+")"
			}
			if forward {
				lo = keyCols + " > " + keyVals
			} else {
				hi = keyCols + " < " + keyVals
			}
		}
		return lo + " AND " + hi, order
	}
	where = "m.channel_id = " + channel
	if threadRoot != "" {
		where += " AND m.thread_root = " + threadRoot
	}
	if bound != "" {
		if forward {
			where += " AND m.seq > " + bound
		} else {
			where += " AND m.seq < " + bound
		}
	}
	return where, order
}

type scanRow struct {
	seq       int64
	senderID  int64
	createdAt time.Time
	sizeBytes int
}

// selectHistoryPage applies secondary filters, the page-size limit, and the
// 1 MiB content bound over Phase 1's ordered rows. rows[budget] (when present)
// is presence-only: it is never filtered, selected, or recorded in lastExamined.
func selectHistoryPage(rows []scanRow, h HistoryQuery, budget int) (seqs []int64, hasMore bool, nextSeq *int64, err error) {
	if len(rows) == 0 {
		return nil, false, nil, nil
	}
	moreInChannel := len(rows) > budget
	window := rows[:min(len(rows), budget)]

	var since, until time.Time
	if h.Since != nil {
		since = ms(*h.Since)
	}
	if h.Until != nil {
		until = ms(*h.Until)
	}

	var lastExamined *int64
	usedBytes := 0
	for _, r := range window {
		// Evaluate secondary filters over every row in the window; never stop
		// early on created_at because created_at is not guaranteed monotonic
		// with seq across replicas.
		if (h.SenderID != nil && r.senderID != *h.SenderID) ||
			(h.Since != nil && r.createdAt.Before(since)) ||
			(h.Until != nil && r.createdAt.After(until)) {
			seq := r.seq
			lastExamined = &seq
			continue
		}
		sz := EffectiveSizeBytes(r.sizeBytes)
		if !PageFits(usedBytes, sz, len(seqs)) || len(seqs) == h.Limit {
			if lastExamined == nil {
				return nil, false, nil, errors.New("messages: history stopped before examining any row")
			}
			return seqs, true, lastExamined, nil
		}
		seqs = append(seqs, r.seq)
		usedBytes += sz
		seq := r.seq
		lastExamined = &seq
	}
	if moreInChannel {
		if lastExamined == nil {
			return nil, false, nil, errors.New("messages: history exhausted budget with no row examined")
		}
		return seqs, true, lastExamined, nil
	}
	return seqs, false, nil, nil
}

// historyPhase1Query builds the bounded Phase 1 metadata query and scan budget.
func historyPhase1Query(d dialect.Dialect, h HistoryQuery) (stmt string, q *query, budget int) {
	q = &query{dialect.Binder{D: d}}
	channel := q.Bind(h.ChannelID)
	var threadRoot, bound string
	if h.ThreadRoot != nil {
		threadRoot = q.Bind(*h.ThreadRoot)
	}
	if h.Before != nil {
		bound = q.Bind(*h.Before)
	} else if h.After != nil {
		bound = q.Bind(*h.After)
	}
	asc := h.After != nil
	where, order := historyBounds(d.Engine(), channel, threadRoot, bound, asc)
	if h.HidePruned {
		where += q.unpruned()
	}

	filtered := h.SenderID != nil || h.Since != nil || h.Until != nil
	budget = h.Limit
	var limitClause string
	if filtered {
		budget = MaxScan
		if d.Engine() == dialect.Oracle {
			// d.Limit enforces MustPlaceholder by design; emit the constant
			// literal directly here so Oracle keeps filtered cursors separate
			// from small-limit unfiltered pages under bind peeking (Decision 58).
			limitClause = " FETCH FIRST " + strconv.Itoa(MaxScan+1) + " ROWS ONLY"
		} else {
			// Keep LIMIT parameterized on Postgres: a literal 1001 exceeds the
			// generic planner's range estimate and flips force_generic_plan to a
			// whole-channel Bitmap Heap Scan + Sort, whereas a bound LIMIT keeps
			// the ordered msg_channel_seq_ix Index Scan under both custom and
			// generic plans.
			limitClause = d.Limit(q.Bind(MaxScan + 1))
		}
	} else {
		limitClause = d.Limit(q.Bind(h.Limit + 1))
	}

	stmt = "SELECT m.seq, m.sender_id, m.created_at, m.size_bytes FROM messages m" +
		historySource(d.Engine(), channel) + where + order + limitClause //nolint:gosec // only dialect text, constant MaxScan+1, and placeholders are interpolated
	return stmt, q, budget
}

// History reads a page of the channel's messages on a live channel; a hidden
// channel has none (channel-12). Phase 1 reads bounded metadata on the channel
// or thread index (at most Limit+1 unfiltered, or literal MaxScan+1 when
// secondary filters apply), applies filters and the 1 MiB byte bound in Go,
// and Phase 2 fetches bodies and metadata only for the selected seqs via BySeqs.
func (s *Store) History(ctx context.Context, qr dialect.Queryer, h HistoryQuery) (HistoryPage, error) {
	switch {
	case h.ChannelID <= 0, h.Limit < 1, h.Limit > MaxLimit,
		h.Before != nil && h.After != nil,
		h.Before != nil && *h.Before <= 0, h.After != nil && *h.After < 0,
		!positive(h.ThreadRoot), !positive(h.SenderID):
		return HistoryPage{}, ErrBadQuery
	}
	// Read lowest before Phase 1 so lowest_retained_seq cannot appear above
	// items returned on the page when retention runs concurrently.
	low, err := s.lowest(ctx, qr, h.ChannelID, h.HidePruned)
	if err != nil {
		return HistoryPage{}, err
	}

	d := s.db.Dialect()
	asc := h.After != nil
	stmt, q, budget := historyPhase1Query(d, h)
	scanRows, err := s.scanHistory(ctx, qr, q, stmt)
	if err != nil {
		return HistoryPage{}, err
	}
	seqs, more, nextSeq, err := selectHistoryPage(scanRows, h, budget)
	if err != nil {
		return HistoryPage{}, err
	}

	var items []Message
	if len(seqs) > 0 {
		items, err = s.BySeqs(ctx, qr, seqs, func(id int64) bool { return id == h.ChannelID })
		if err != nil {
			return HistoryPage{}, err
		}
		if !asc {
			slices.Reverse(items)
		}
		if len(items) > 0 {
			minSeq := items[0].Seq
			if !asc {
				minSeq = items[len(items)-1].Seq
			}
			if low == nil || minSeq < *low {
				v := minSeq
				low = &v
			}
		}
	}

	page := HistoryPage{Items: items, LowestRetained: low}
	if asc {
		page.HasNewer = &more
		page.NextAfter = nextSeq
	} else {
		page.HasOlder = &more
		page.NextBefore = nextSeq
	}
	return page, nil
}

func (s *Store) scanHistory(ctx context.Context, qr dialect.Queryer, q *query, stmt string) ([]scanRow, error) {
	rows, err := qr.QueryContext(ctx, stmt, q.Args...)
	if err != nil {
		return nil, s.db.Describe("messages: history scan", err)
	}
	defer func() { _ = rows.Close() }()
	var out []scanRow
	for rows.Next() {
		var r scanRow
		if err := rows.Scan(&r.seq, &r.senderID, &r.createdAt, &r.sizeBytes); err != nil {
			return nil, s.db.Describe("messages: history scan row", err)
		}
		r.createdAt = r.createdAt.UTC()
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("messages: history scan", err)
	}
	if err := rows.Close(); err != nil {
		return nil, s.db.Describe("messages: history scan", err)
	}
	return out, nil
}

// lowest is the channel's lowest retained seq, nil on an empty channel.
func (s *Store) lowest(ctx context.Context, qr dialect.Queryer, channelID int64, hidePruned bool) (*int64, error) {
	d := s.db.Dialect()
	q := &query{dialect.Binder{D: d}}
	channel := q.Bind(channelID)
	where, order := historyBounds(d.Engine(), channel, "", "", true)
	if hidePruned {
		where += q.unpruned()
	}
	var low int64
	err := qr.QueryRowContext(ctx,
		"SELECT m.seq FROM messages m"+historySource(d.Engine(), channel)+where+
			order+d.Limit(q.Bind(1)), q.Args...).Scan(&low) //nolint:gosec // only dialect text and placeholders are interpolated
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil //nolint:nilnil // nil means an empty channel
	}
	if err != nil {
		return nil, s.db.Describe("messages: lowest retained", err)
	}
	return &low, nil
}

// addRevisions fills Task of the messages of type task and Memory of those of
// type memory, or Deleted when there is no revision row: a delete's final
// message has none, and a read that races a delete may find none for an earlier
// message (task-24, memory-05, channel-14).
func (s *Store) addRevisions(ctx context.Context, qr dialect.Queryer, items []Message) error {
	var taskKeys, memoryKeys []RevisionKey
	for _, m := range items {
		switch m.Type {
		case "task":
			taskKeys = append(taskKeys, m.revision)
		case "memory":
			memoryKeys = append(memoryKeys, m.revision)
		}
	}
	tasks, err := s.TaskRevisions(ctx, qr, taskKeys)
	if err != nil {
		return err
	}
	memories, err := s.MemoryRevisions(ctx, qr, memoryKeys)
	if err != nil {
		return err
	}
	for i := range items {
		m := &items[i]
		key := m.revision // a copy: History reorders items
		switch m.Type {
		case "task":
			if r, ok := tasks[key]; ok {
				m.Task = &r
			} else {
				m.Deleted = &key
			}
		case "memory":
			if r, ok := memories[key]; ok {
				m.Memory = &r
			} else {
				m.Deleted = &key
			}
		}
	}
	return nil
}

// padded returns ids repeated at the end up to the next bucket size (8, 16,
// 32 and so on), so an IN list takes few distinct shapes and Oracle parses
// few distinct statements. A repeated value in an IN list matches a row once.
func padded[T any](ids []T) []T {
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
	q := &query{dialect.Binder{D: s.db.Dialect()}}
	stmt := q.selectMessages() + liveChannelJoin + senderJoin + " WHERE m.seq IN ("
	for i, seq := range padded(uniq) {
		if i > 0 {
			stmt += ", "
		}
		stmt += q.Bind(seq)
	}
	stmt += ") ORDER BY m.seq ASC"
	items, err := s.run(ctx, qr, q, stmt, keep) //nolint:gosec // only dialect placeholders are interpolated
	if err != nil {
		return nil, err
	}
	if err := s.addMetadata(ctx, qr, items); err != nil {
		return nil, err
	}
	if err := s.addRevisions(ctx, qr, items); err != nil {
		return nil, err
	}
	return items, nil
}
