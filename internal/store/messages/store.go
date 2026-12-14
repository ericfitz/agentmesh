// Package messages stores chat messages: Append writes one, History and
// BySeqs read them. A message is immutable once written (message-03), so no
// statement of this package updates the messages table.
package messages

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ericfitz/agentmesh/internal/access"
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

// The refusals of Append. Neither carries a caller's value.
var (
	// ErrReplyTarget: the reply_to target is missing, is on another channel,
	// or is a message the sender may not read and did not send (message-30).
	// One error for all three, so the answer does not reveal which.
	ErrReplyTarget = errors.New("messages: the reply target is not usable")
	// ErrBadMessage: a field is out of its bounds, or the call is malformed
	// (message-20, glossary-01, glossary-05, message-22).
	ErrBadMessage = errors.New("messages: the message is not valid")
	// ErrChannelGone: the channel is hidden or does not exist. Append locks
	// the channel row before it takes the counter, so a channel hidden
	// meanwhile is refused here and nothing is written.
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

// text reports whether s is valid UTF-8 without a NUL (glossary-01).
func text(s string) bool { return utf8.ValidString(s) && strings.IndexByte(s, 0) < 0 }

// line reports whether s is a line (glossary-02): text without C0 and C1
// controls, the line and paragraph separators, and the bidi embeddings,
// overrides, isolates and marks. The empty string is a line.
func line(s string) bool {
	if !text(s) {
		return false
	}
	for _, r := range s {
		switch {
		case r < 0x20, r >= 0x7f && r <= 0x9f,
			r == 0x2028, r == 0x2029,
			r >= 0x202a && r <= 0x202e,
			r >= 0x2066 && r <= 0x2069,
			r == 0x200e, r == 0x200f, r == 0x061c:
			return false
		}
	}
	return true
}

// stored validates the fields and returns the metadata entries that are
// stored (an entry with an empty value is not, message-22) and the message's
// size_bytes.
func stored(m NewMessage) (meta map[string]string, size int, err error) {
	if m.ChannelID <= 0 {
		return nil, 0, bad("no channel")
	}
	if m.Sender.ID() <= 0 || (m.Sender.Kind() != access.Agent && m.Sender.Kind() != access.Human) {
		return nil, 0, bad("no sender")
	}
	if m.Sender.Retired() {
		return nil, 0, ports.ErrRetired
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
	if len(m.Subject) > MaxSubjectBytes || !line(m.Subject) {
		return nil, 0, bad("subject")
	}
	if m.Session != nil {
		if m.Session.ID() <= 0 || m.Session.IdentityID() != m.Sender.ID() {
			return nil, 0, bad("session does not belong to the sender")
		}
		if d := m.Session.DisplayName(); len(d) > MaxDisplayNameBytes || !line(d) {
			return nil, 0, bad("display name")
		}
	}
	size = len(m.Content) + len(m.Subject)
	for k, v := range m.Metadata {
		// A key is checked even when its value is empty: map keys are not
		// normalized (api-04), so the schema's key rules apply to every key.
		if k == "" || len(k) > MaxMetaKeyBytes || !line(k) {
			return nil, 0, bad("metadata key")
		}
		if v == "" {
			continue // never stored (glossary-06, message-22)
		}
		if len(v) > MaxMetaValueBytes || !line(v) {
			return nil, 0, bad("metadata value")
		}
		if meta == nil {
			meta = make(map[string]string, len(m.Metadata))
		}
		meta[k] = v
		size += len(k) + len(v)
	}
	if len(meta) > MaxMetadataEntries {
		return nil, 0, bad("more than 32 metadata entries")
	}
	return meta, size, nil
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
	if _, err := s.channels.LockLive(ctx, tx, m.ChannelID); err != nil {
		if errors.Is(err, ports.ErrNotFound) {
			return Appended{}, ErrChannelGone
		}
		return Appended{}, err // already described
	}
	var root int64
	if m.ReplyTo != nil {
		if root, err = s.replyRoot(ctx, tx, m); err != nil {
			return Appended{}, err
		}
	}
	d := s.db.Dialect()
	hook.Reach(ctx, "messages.append.before_counter")
	seq, createdAt, err := counters.NextSeq(ctx, tx, d, store.LockWait)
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
	stmt := "INSERT INTO messages (seq, channel_id, sender_id, sender_kind, session_id, display_name, created_at, msg_type, subject, content, reply_to, thread_root, redacted, size_bytes)" +
		" VALUES (" + p(1) + ", " + p(2) + ", " + p(3) + ", " + p(4) + ", " + p(5) + ", " + p(6) + ", " + d.TimeParam(p(7)) + ", 'chat', " + p(8) + ", " + p(9) + ", " + p(10) + ", " + p(11) + ", " + p(12) + ", " + p(13) + ")"
	if _, err := tx.ExecContext(ctx, stmt, seq, m.ChannelID, m.Sender.ID(), string(m.Sender.Kind()), session, display,
		createdAt.UTC().Truncate(time.Millisecond), subject, d.Text(m.Content), reply, root, d.Bool(false), size); err != nil {
		return Appended{}, s.db.Describe("messages: insert", err)
	}
	if len(meta) > 0 {
		if err := s.insertMetadata(ctx, tx, seq, meta); err != nil {
			return Appended{}, err
		}
	}
	return Appended{Seq: seq, CreatedAt: createdAt.UTC(), ThreadRoot: root}, nil
}

// insertMetadata writes every entry in one statement, so the counter row is
// held for one round trip, not one per entry.
func (s *Store) insertMetadata(ctx context.Context, tx *sql.Tx, seq int64, meta map[string]string) error {
	d := s.db.Dialect()
	var b strings.Builder
	args := make([]any, 0, 3*len(meta))
	oracle := d.Engine() == dialect.Oracle
	if oracle {
		b.WriteString("INSERT ALL")
	} else {
		b.WriteString("INSERT INTO message_metadata (seq, meta_key, meta_value) VALUES ")
	}
	first := true
	for k, v := range meta {
		base := len(args)
		args = append(args, seq, k, v)
		row := "(" + d.Placeholder(base+1) + ", " + d.Placeholder(base+2) + ", " + d.Placeholder(base+3) + ")"
		switch {
		case oracle:
			b.WriteString(" INTO message_metadata (seq, meta_key, meta_value) VALUES " + row)
		case first:
			b.WriteString(row)
		default:
			b.WriteString(", " + row)
		}
		first = false
	}
	if oracle {
		b.WriteString(" SELECT 1 FROM dual")
	}
	if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
		return s.db.Describe("messages: metadata", err)
	}
	return nil
}
