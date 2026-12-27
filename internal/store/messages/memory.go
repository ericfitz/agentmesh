package messages

import (
	"context"
	"database/sql"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// The bounds of a revision's tags (message-21).
const (
	maxTags     = 10
	maxTagBytes = 32
)

// tagPattern is a tag as given (glossary "Tag"). It is matched before
// lowercasing, which would turn some non-ASCII letters into ASCII ones.
var tagPattern = regexp.MustCompile(`^[A-Za-z0-9-]+(:[A-Za-z0-9-]+)?$`)

// MemoryRevision is one revision of a memory, with what its messages record
// about the writes.
type MemoryRevision struct {
	MemoryID, ChannelID, Revision int64
	Subject, Content              string   // Subject "" when none
	Tags                          []string // lowercase, ascending, unique; nil when none
	Metadata, Context             map[string]string
	CreatedBy                     int64     // revision 1's sender
	CreatedAt                     time.Time // revision 1's time
	Seq, UpdatedBy                int64     // this revision's seq and sender
	UpdatedAt                     time.Time
	SessionID                     *int64
	DisplayName                   string
}

// MemorySizes returns the revision's size_bytes (subject, content, tags,
// metadata) and its message's size_bytes (that plus the context). Tags count as
// StoredMemoryRevision returns them; an entry with an empty value is not stored
// and does not count.
func MemorySizes(r MemoryRevision) (revision, message int64) {
	revision = int64(len(r.Subject)+len(r.Content)) + mapBytes(r.Metadata)
	for _, t := range r.Tags {
		revision += int64(len(t))
	}
	return revision, revision + mapBytes(r.Context)
}

// StoredMemoryRevision validates r's caller text and tags and returns it as it
// is stored: tags lowercase, ascending and unique; a metadata or context entry
// with an empty value is not stored; a list or map left empty is nil. A bad
// field is ErrBadMessage.
func StoredMemoryRevision(r MemoryRevision) (MemoryRevision, error) {
	if len(r.Subject) > MaxSubjectBytes || !name.ValidLine(r.Subject) {
		return MemoryRevision{}, bad("subject")
	}
	if store.CheckText(r.Content) != nil {
		return MemoryRevision{}, bad("content is not 1 to 65536 bytes of UTF-8 without NUL")
	}
	var tags []string
	for _, t := range r.Tags {
		if len(t) > maxTagBytes || !tagPattern.MatchString(t) {
			return MemoryRevision{}, bad("tag")
		}
		tags = append(tags, strings.ToLower(t))
	}
	slices.Sort(tags)
	r.Tags = slices.Compact(tags)
	if len(r.Tags) > maxTags {
		return MemoryRevision{}, bad("more than 10 tags")
	}
	var err error
	if r.Metadata, _, err = storedMap(r.Metadata, metadataKind); err != nil {
		return MemoryRevision{}, err
	}
	if r.Context, _, err = storedMap(r.Context, contextKind); err != nil {
		return MemoryRevision{}, err
	}
	return r, nil
}

// WriteMemoryRevision inserts the memory_revisions row and its
// memory_revision_maps and memory_revision_tags rows. It validates every field
// (StoredMemoryRevision) and returns ErrBadMessage for a bad one, before any
// statement.
func (s *Store) WriteMemoryRevision(ctx context.Context, tx *sql.Tx, r MemoryRevision) error {
	r, err := StoredMemoryRevision(r)
	if err != nil {
		return err
	}
	d := s.db.Dialect()
	p := d.Placeholder
	size, _ := MemorySizes(r)
	//nolint:gosec // only dialect placeholders are interpolated
	stmt := "INSERT INTO memory_revisions (memory_id, revision, subject, content, size_bytes)" +
		" VALUES (" + p(1) + ", " + p(2) + ", " + p(3) + ", " + p(4) + ", " + p(5) + ")"
	if _, err := tx.ExecContext(ctx, stmt, r.MemoryID, r.Revision,
		sql.NullString{String: r.Subject, Valid: r.Subject != ""}, d.Text(r.Content), size); err != nil {
		return s.db.Describe("messages: memory revision", err)
	}
	if err := s.insertMaps(ctx, tx, "messages: memory maps", "memory_revision_maps (memory_id, revision, map_kind, map_key, map_value)",
		RevisionKey{r.MemoryID, r.Revision}, r.Metadata, r.Context); err != nil {
		return err
	}
	var rows [][]any
	for _, t := range r.Tags {
		rows = append(rows, []any{r.MemoryID, r.Revision, t})
	}
	if len(rows) == 0 {
		return nil
	}
	return s.insertRows(ctx, tx, "messages: memory tags", "memory_revision_tags (memory_id, revision, tag)", rows)
}

// AppendMemory inserts the revision's message. The caller holds the channel's
// row lock. It returns r as stored, with Seq, UpdatedBy, UpdatedAt, SessionID
// and DisplayName set, and for revision 1 CreatedBy and CreatedAt. As in
// AppendTasks, no statement follows the insert.
func (s *Store) AppendMemory(ctx context.Context, tx *sql.Tx, sender access.IdentityView, session *access.SessionView, r MemoryRevision) (MemoryRevision, error) {
	r, err := StoredMemoryRevision(r)
	if err != nil {
		return MemoryRevision{}, err
	}
	_, size := MemorySizes(r)
	w, err := s.appendRevisions(ctx, tx, "memory", sender, session,
		[]revisionMessage{{r.ChannelID, size, RevisionKey{r.MemoryID, r.Revision}}})
	if err != nil {
		return MemoryRevision{}, err
	}
	r.Seq, r.UpdatedBy, r.UpdatedAt = w.first, sender.ID(), w.at
	r.SessionID, r.DisplayName = w.sessionID, w.displayName
	if r.Revision == 1 {
		r.CreatedBy, r.CreatedAt = r.UpdatedBy, r.UpdatedAt
	}
	return r, nil
}

// AppendMemoryDeletion inserts the final message of a deleted memory, which has
// no revision row: key is the memory and the revision number after its last
// (memory-05). The caller holds channel's row lock.
func (s *Store) AppendMemoryDeletion(ctx context.Context, tx *sql.Tx, sender access.IdentityView, session *access.SessionView, channel int64, key RevisionKey) error {
	_, err := s.appendRevisions(ctx, tx, "memory", sender, session, []revisionMessage{{channel, 1, key}})
	return err
}

// MemoryRevisions returns the stored revisions named by keys. A key with no
// revision row or no head row is missing from the result. Revision rows never
// change.
func (s *Store) MemoryRevisions(ctx context.Context, q dialect.Queryer, keys []RevisionKey) (map[RevisionKey]MemoryRevision, error) {
	out := make(map[RevisionKey]MemoryRevision, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	// The revision rows are read last: one deleted meanwhile is then absent,
	// never returned without its tags, metadata or context.
	metadata, contexts, err := s.revisionMaps(ctx, q, "memory", keys)
	if err != nil {
		return nil, err
	}
	b := &query{dialect.Binder{D: s.db.Dialect()}}
	tags, err := q.QueryContext(ctx, "SELECT memory_id, revision, tag FROM memory_revision_tags WHERE (memory_id, revision)"+inKeys(b, keys), b.Args...) //nolint:gosec // only dialect placeholders are interpolated
	if err != nil {
		return nil, s.db.Describe("messages: memory tags", err)
	}
	defer func() { _ = tags.Close() }()
	tagged := map[RevisionKey][]string{}
	for tags.Next() {
		var key RevisionKey
		var tag string
		if err := tags.Scan(&key.ID, &key.Revision, &tag); err != nil {
			return nil, s.db.Describe("messages: memory tag scan", err)
		}
		tagged[key] = append(tagged[key], tag)
	}
	if err := tags.Err(); err != nil {
		return nil, s.db.Describe("messages: memory tags", err)
	}
	if err := tags.Close(); err != nil {
		return nil, s.db.Describe("messages: memory tags", err)
	}

	b = &query{dialect.Binder{D: s.db.Dialect()}}
	// c is revision 1's message: who created the memory, and when.
	rows, err := q.QueryContext(ctx, "SELECT r.memory_id, h.channel_id, r.revision, r.subject, r.content,"+
		" m.seq, m.sender_id, m.created_at, m.session_id, m.display_name, c.sender_id, c.created_at"+
		" FROM memory_revisions r JOIN memories h ON h.id = r.memory_id"+
		" JOIN messages m ON m.memory_id = r.memory_id AND m.memory_revision = r.revision"+
		" JOIN messages c ON c.memory_id = r.memory_id AND c.memory_revision = 1"+
		" WHERE (r.memory_id, r.revision)"+inKeys(b, keys), b.Args...) //nolint:gosec // only dialect placeholders are interpolated
	if err != nil {
		return nil, s.db.Describe("messages: memory revisions", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var r MemoryRevision
		var subject, display sql.NullString
		var session sql.NullInt64
		if err := rows.Scan(&r.MemoryID, &r.ChannelID, &r.Revision, &subject, &r.Content,
			&r.Seq, &r.UpdatedBy, &r.UpdatedAt, &session, &display, &r.CreatedBy, &r.CreatedAt); err != nil {
			return nil, s.db.Describe("messages: memory revision scan", err)
		}
		r.Subject, r.DisplayName = subject.String, display.String
		if session.Valid {
			r.SessionID = &session.Int64
		}
		r.UpdatedAt, r.CreatedAt = r.UpdatedAt.UTC(), r.CreatedAt.UTC()
		out[RevisionKey{r.MemoryID, r.Revision}] = r
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("messages: memory revisions", err)
	}
	if err := rows.Close(); err != nil {
		return nil, s.db.Describe("messages: memory revisions", err)
	}

	for key, r := range out {
		slices.Sort(tagged[key]) // byte order, whatever the database's collation
		r.Tags, r.Metadata, r.Context = tagged[key], metadata[key], contexts[key]
		out[key] = r
	}
	return out, nil
}
