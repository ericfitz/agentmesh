// Package messages stores messages: Append writes a chat message and
// AppendTasks task revisions, History and BySeqs read them. A message is
// immutable once written (message-03), so no statement of this package updates
// the messages table but Redact's.
package messages

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// The bounds of a message's fields in bytes (glossary table; the columns
// carry the same checks on Postgres).
const (
	MaxSubjectBytes     = 200
	MaxDisplayNameBytes = 200
	MaxMetadataEntries  = 32
	MaxMetaKeyBytes     = 64
	MaxMetaValueBytes   = 1024
)

// MetadataReason is the one reason of a merged metadata map over its bound.
const MetadataReason = "more than 32 entries"

// The refusals of Append. Neither carries a caller's value.
var (
	// ErrReplyTarget: the reply_to target is missing, is on another channel,
	// or is a message the sender may not read and did not send (message-30).
	// One error for all three, so the answer does not reveal which.
	ErrReplyTarget = errors.New("messages: the reply target is not usable")
	// ErrBadMessage: a field is out of its bounds, or the call is malformed
	// (message-20, glossary-01, glossary-05, message-22).
	ErrBadMessage = errors.New("messages: the message is not valid")
	// ErrChannelGone: the channel is hidden, does not exist, or is not a chat
	// or inbox channel. Append locks the channel row before it takes the
	// counter, so a channel hidden meanwhile is refused here and nothing is
	// written.
	ErrChannelGone = errors.New("messages: the channel is gone")
)

// Store reads and writes messages.
type Store struct {
	db       *store.DB
	channels *channels.Store
}

// NewStore returns the message store over db.
func NewStore(db *store.DB) *Store { return &Store{db: db, channels: channels.NewStore(db)} }

// NewMessage is one chat message to append.
type NewMessage struct {
	ChannelID int64
	Sender    access.IdentityView
	Session   *access.SessionView // nil: no session and no display name (delivery-08)
	Subject   string
	Content   string
	Metadata  map[string]string
	ReplyTo   *int64
	// SenderMayRead is message-30's read test, decided by the caller with
	// access.MayRead.
	SenderMayRead bool
}

// Appended is what Append returns.
type Appended struct {
	Seq        int64
	CreatedAt  time.Time
	ThreadRoot int64
}

func bad(why string) error { return fmt.Errorf("%w: %s", ErrBadMessage, why) }

// stored validates the fields and returns the metadata entries that are
// stored (an entry with an empty value is not, message-22) and the message's
// size_bytes.
func stored(m NewMessage) (meta map[string]string, size int, err error) {
	if m.ChannelID <= 0 {
		return nil, 0, bad("no channel")
	}
	if err := CheckSender(m.Sender, m.Session); err != nil {
		return nil, 0, err
	}
	if err := store.CheckText(m.Content); err != nil {
		switch {
		case errors.Is(err, store.ErrTextEmpty):
			return nil, 0, bad("content is empty")
		case errors.Is(err, store.ErrTextTooLong):
			return nil, 0, bad("content is over 65536 bytes")
		}
		return nil, 0, bad("content is not valid UTF-8 without NUL")
	}
	if len(m.Subject) > MaxSubjectBytes || !name.ValidLine(m.Subject) {
		return nil, 0, bad("subject")
	}
	meta, size, err = storedMap(m.Metadata, "metadata")
	if err != nil {
		return nil, 0, err
	}
	return meta, len(m.Content) + len(m.Subject) + size, nil
}

// CheckSender refuses a sender that may not write, and a session that is not
// the sender's or has a bad display name.
func CheckSender(sender access.IdentityView, session *access.SessionView) error {
	if sender.ID() <= 0 || (sender.Kind() != access.Agent && sender.Kind() != access.Human) {
		return bad("no sender")
	}
	if sender.Retired() {
		return ports.ErrRetired
	}
	if session != nil {
		if session.ID() <= 0 || session.IdentityID() != sender.ID() {
			return bad("session does not belong to the sender")
		}
		if d := session.DisplayName(); len(d) > MaxDisplayNameBytes || !name.ValidLine(d) {
			return bad("display name")
		}
	}
	return nil
}

// MergeMetadata is cur with patch applied key by key: nil or "" removes the
// key. It is nil when nothing is left, and cur is not changed. A caller that
// removes the whole map passes a nil cur.
func MergeMetadata(cur map[string]string, patch map[string]*string) map[string]string {
	out := maps.Clone(cur)
	for k, v := range patch {
		switch {
		case v == nil || *v == "":
			delete(out, k)
		case out == nil:
			out = map[string]string{k: *v}
		default:
			out[k] = *v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// storedMap checks a metadata or context map and returns the entries that are
// stored (an entry with an empty value is not, message-22) and their bytes.
func storedMap(m map[string]string, what string) (kept map[string]string, size int, err error) {
	for k, v := range m {
		// A key is checked even when its value is empty: map keys are not
		// normalized (api-04), so the schema's key rules apply to every key.
		if k == "" || len(k) > MaxMetaKeyBytes || !name.ValidLine(k) {
			return nil, 0, bad(what + " key")
		}
		if v == "" {
			continue // never stored (glossary-06, message-22)
		}
		if len(v) > MaxMetaValueBytes || !name.ValidLine(v) {
			return nil, 0, bad(what + " value")
		}
		if kept == nil {
			kept = make(map[string]string, len(m))
		}
		kept[k] = v
		size += len(k) + len(v)
	}
	if len(kept) > MaxMetadataEntries {
		return nil, 0, bad("more than 32 " + what + " entries")
	}
	return kept, size, nil
}

// replyRoot checks message-30 and returns the target's thread_root. Any
// unusable target is ErrReplyTarget.
func (s *Store) replyRoot(ctx context.Context, tx *sql.Tx, m NewMessage) (int64, error) {
	if *m.ReplyTo <= 0 {
		return 0, ErrReplyTarget
	}
	var channelID, senderID, root int64
	err := tx.QueryRowContext(ctx,
		"SELECT channel_id, sender_id, thread_root FROM messages WHERE seq = "+s.db.Dialect().Placeholder(1), *m.ReplyTo).
		Scan(&channelID, &senderID, &root)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrReplyTarget
	}
	if err != nil {
		return 0, s.db.Describe("messages: reply target", err)
	}
	if channelID != m.ChannelID || (!m.SenderMayRead && senderID != m.Sender.ID()) {
		return 0, ErrReplyTarget
	}
	return root, nil
}

// Append writes one chat message. The caller holds the sender's identity row
// lock. Append then locks the channel's live row (channels.LockLive; a hidden
// or missing channel is ErrChannelGone) before the counter: on Postgres the
// insert's foreign-key check takes a key-share lock on the channel row, which
// would otherwise wait behind a hide or rename while the counter is held.
// Append takes the commit-order counter last (counters.NextSeq): the counter
// row stays locked until tx ends, so the only statements after it are the
// message insert and, in one statement, its metadata (the foreign key needs
// the message first).
func (s *Store) Append(ctx context.Context, tx *sql.Tx, m NewMessage) (Appended, error) {
	meta, size, err := stored(m)
	if err != nil {
		return Appended{}, err
	}
	ch, err := s.channels.LockLive(ctx, tx, m.ChannelID)
	if err != nil {
		if errors.Is(err, ports.ErrNotFound) {
			return Appended{}, ErrChannelGone
		}
		return Appended{}, err // already described
	}
	if k := ch.View.Kind(); k != access.ChannelChat && k != access.ChannelInbox {
		return Appended{}, ErrChannelGone
	}
	var root int64
	if m.ReplyTo != nil {
		if root, err = s.replyRoot(ctx, tx, m); err != nil {
			return Appended{}, err
		}
	}
	d := s.db.Dialect()
	search, err := s.InsertWords(ctx, tx, m.Subject, m.Content)
	if err != nil {
		return Appended{}, err
	}
	hook.Reach(ctx, "messages.append.before_counter")
	seq, createdAt, err := counters.NextSeq(ctx, tx, d, 1, store.LockWait)
	if err != nil {
		return Appended{}, err // already described
	}
	if m.ReplyTo == nil {
		root = seq
	}
	var session sql.NullInt64
	var display, subject sql.NullString
	if m.Session != nil {
		session = sql.NullInt64{Int64: m.Session.ID(), Valid: true}
		display = sql.NullString{String: m.Session.DisplayName(), Valid: m.Session.DisplayName() != ""}
	}
	subject = sql.NullString{String: m.Subject, Valid: m.Subject != ""}
	var reply sql.NullInt64
	if m.ReplyTo != nil {
		reply = sql.NullInt64{Int64: *m.ReplyTo, Valid: true}
	}
	p := d.Placeholder
	//nolint:gosec // only dialect placeholders are interpolated
	stmt := "INSERT INTO messages (seq, channel_id, sender_id, sender_kind, session_id, display_name, created_at, msg_type, subject, content, reply_to, thread_root, redacted, size_bytes, search_id)" +
		" VALUES (" + p(1) + ", " + p(2) + ", " + p(3) + ", " + p(4) + ", " + p(5) + ", " + p(6) + ", " + d.TimeParam(p(7)) + ", 'chat', " + p(8) + ", " + p(9) + ", " + p(10) + ", " + p(11) + ", " + p(12) + ", " + p(13) + ", " + p(14) + ")"
	if _, err := tx.ExecContext(ctx, stmt, seq, m.ChannelID, m.Sender.ID(), string(m.Sender.Kind()), session, display,
		createdAt.UTC().Truncate(time.Millisecond), subject, d.Text(m.Content), reply, root, d.Bool(false), size, search); err != nil {
		return Appended{}, s.db.Describe("messages: insert", err)
	}
	if len(meta) > 0 {
		if err := s.insertMetadata(ctx, tx, seq, meta); err != nil {
			return Appended{}, err
		}
	}
	return Appended{Seq: seq, CreatedAt: createdAt.UTC(), ThreadRoot: root}, nil
}

// AppendEvent writes one acl_change or notice message (message-12, message-13),
// a thread of its own. detail is its typed member, as the JSON the API returns.
// The caller holds the sender's and the channel's row locks; as in Append, the
// counter is taken last.
func (s *Store) AppendEvent(ctx context.Context, tx *sql.Tx, sender access.IdentityView, session *access.SessionView, channelID int64, msgType, detail string) (Appended, error) {
	if err := CheckSender(sender, session); err != nil {
		return Appended{}, err
	}
	d := s.db.Dialect()
	var sid sql.NullInt64
	var display sql.NullString
	if session != nil {
		sid = sql.NullInt64{Int64: session.ID(), Valid: true}
		display = sql.NullString{String: session.DisplayName(), Valid: session.DisplayName() != ""}
	}
	seq, at, err := counters.NextSeq(ctx, tx, d, 1, store.LockWait)
	if err != nil {
		return Appended{}, err // already described
	}
	if err := s.insertRows(ctx, tx, "messages: insert "+msgType,
		"messages (seq, channel_id, sender_id, sender_kind, session_id, display_name, created_at, msg_type, thread_root, redacted, size_bytes, detail)",
		[][]any{{seq, channelID, sender.ID(), string(sender.Kind()), sid, display, timeArg(ms(at)), msgType, seq, d.Bool(false), len(detail), d.Text(detail)}}); err != nil {
		return Appended{}, err
	}
	return Appended{Seq: seq, CreatedAt: at.UTC(), ThreadRoot: seq}, nil
}

// insertMetadata writes every entry in one statement, so the counter row is
// held for one round trip, not one per entry.
func (s *Store) insertMetadata(ctx context.Context, tx *sql.Tx, seq int64, meta map[string]string) error {
	rows := make([][]any, 0, len(meta))
	for k, v := range meta {
		rows = append(rows, []any{seq, k, v})
	}
	return s.insertRows(ctx, tx, "messages: metadata", "message_metadata (seq, meta_key, meta_value)", rows)
}

// timeArg is a time that insertRows binds through the dialect's TimeParam.
type timeArg time.Time

// insertRows inserts rows (at least one, all of one width) into the table and
// columns into names, in one statement. into is constant text.
func (s *Store) insertRows(ctx context.Context, tx *sql.Tx, op, into string, rows [][]any) error {
	d := s.db.Dialect()
	oracle := d.Engine() == dialect.Oracle
	var b strings.Builder
	var args []any
	if oracle {
		b.WriteString("INSERT ALL")
	} else {
		b.WriteString("INSERT INTO " + into + " VALUES ")
	}
	for i, row := range rows {
		switch {
		case oracle:
			b.WriteString(" INTO " + into + " VALUES ")
		case i > 0:
			b.WriteString(", ")
		}
		for j, v := range row {
			t, isTime := v.(timeArg)
			if isTime {
				v = time.Time(t)
			}
			args = append(args, v)
			if j == 0 {
				b.WriteString("(")
			} else {
				b.WriteString(", ")
			}
			if isTime {
				b.WriteString(d.TimeParam(d.Placeholder(len(args))))
			} else {
				b.WriteString(d.Placeholder(len(args)))
			}
		}
		b.WriteString(")")
	}
	if oracle {
		b.WriteString(" SELECT 1 FROM dual")
	}
	if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
		return s.db.Describe(op, err)
	}
	return nil
}
