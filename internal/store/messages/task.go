package messages

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// RevisionKey names one stored revision of a task or memory.
type RevisionKey struct{ ID, Revision int64 }

// TaskRef is one reference of a revision (task-21), as it is stored.
type TaskRef struct {
	Type   string // blocked_by, relates_to, duplicates or supersedes
	Target int64
}

// MaxTaskReferences bounds the references of one revision (task-21).
const MaxTaskReferences = 32

// TaskRevision is one revision of a task or comment, with what its message
// records about the write.
type TaskRevision struct {
	TaskID, ChannelID, Revision int64
	Comment                     bool   // from the head row
	Subject, Description        string // Description "" when none
	Status, Rank                string // "" on a comment
	OwnerID, ParentID           *int64
	Priority                    *int
	LeasedUntil                 *time.Time
	ReclaimedFrom               *int64
	ReclaimedAt                 *time.Time
	Deferred                    bool       // deferred indefinitely (task-50)
	DeferredUntil               *time.Time // deferred until this time (task-50)
	Metadata, Context           map[string]string
	References                  []TaskRef // in stored order; nil when none
	Seq, UpdatedBy              int64     // the message's seq and sender
	UpdatedAt                   time.Time // the message's created_at
	SessionID                   *int64
	DisplayName                 string
}

// The map_kind values of task_revision_maps and memory_revision_maps.
const (
	metadataKind = "metadata"
	contextKind  = "context"
)

// mapBytes is the stored size of a metadata or context map. An entry with an
// empty value is not stored and does not count.
func mapBytes(m map[string]string) (n int64) {
	for k, v := range m {
		if v != "" {
			n += int64(len(k) + len(v))
		}
	}
	return n
}

// TaskSizes returns the revision's size_bytes (subject, description, metadata)
// and its message's size_bytes (that plus the context). An entry with an empty
// value is not stored and does not count.
func TaskSizes(r TaskRevision) (revision, message int64) {
	revision = int64(len(r.Subject)+len(r.Description)) + mapBytes(r.Metadata)
	return revision, revision + mapBytes(r.Context)
}

// StoredTaskRevision validates rev's caller text and references and returns it
// as it is stored: a metadata or context entry with an empty value is not, and
// a map or reference list left empty is nil. A bad field is ErrBadMessage.
func StoredTaskRevision(rev TaskRevision) (TaskRevision, error) {
	if rev.Subject == "" || len(rev.Subject) > MaxSubjectBytes || !name.ValidLine(rev.Subject) {
		return TaskRevision{}, bad("subject")
	}
	if rev.Description != "" && store.CheckText(rev.Description) != nil {
		return TaskRevision{}, bad("description is not at most 65536 bytes of UTF-8 without NUL")
	}
	var err error
	if rev.Metadata, _, err = storedMap(rev.Metadata, metadataKind); err != nil {
		return TaskRevision{}, err
	}
	if rev.Context, _, err = storedMap(rev.Context, contextKind); err != nil {
		return TaskRevision{}, err
	}
	if len(rev.References) > MaxTaskReferences {
		return TaskRevision{}, bad("more than 32 references")
	}
	for _, r := range rev.References {
		switch r.Type {
		case "blocked_by", "relates_to", "duplicates", "supersedes":
		default:
			return TaskRevision{}, bad("reference type")
		}
		if r.Target < 1 {
			return TaskRevision{}, bad("reference target")
		}
	}
	if len(rev.References) == 0 {
		rev.References = nil
	}
	return rev, nil
}

// WriteTaskRevision inserts the task_revisions row and its task_revision_maps
// and task_revision_refs rows. It validates every field (StoredTaskRevision) and returns
// ErrBadMessage for a bad one, before any statement.
func (s *Store) WriteTaskRevision(ctx context.Context, tx *sql.Tx, rev TaskRevision) error {
	rev, err := StoredTaskRevision(rev)
	if err != nil {
		return err
	}

	d := s.db.Dialect()
	q := &query{dialect.Binder{D: d}}
	null := func(v *int64) any {
		if v == nil {
			return sql.NullInt64{}
		}
		return *v
	}
	text := func(v string) any { return sql.NullString{String: v, Valid: v != ""} }
	// A literal NULL: an absent time is not passed through TimeParam.
	bindTime := func(t *time.Time) string {
		if t == nil {
			return "NULL"
		}
		return d.TimeParam(q.Bind(ms(*t)))
	}
	var description any = sql.NullString{}
	if rev.Description != "" {
		description = d.Text(rev.Description)
	}
	var priority sql.NullInt64
	if rev.Priority != nil {
		priority = sql.NullInt64{Int64: int64(*rev.Priority), Valid: true}
	}
	size, _ := TaskSizes(rev)
	// The arguments are bound in text order (see query).
	values := []string{
		q.Bind(rev.TaskID), q.Bind(rev.Revision), q.Bind(rev.Subject), q.Bind(description), q.Bind(size),
		q.Bind(text(rev.Status)), q.Bind(null(rev.OwnerID)), q.Bind(priority), q.Bind(text(rev.Rank)), q.Bind(null(rev.ParentID)),
		bindTime(rev.LeasedUntil), q.Bind(null(rev.ReclaimedFrom)), bindTime(rev.ReclaimedAt),
		q.Bind(d.Bool(rev.Deferred)), bindTime(rev.DeferredUntil),
	}
	//nolint:gosec // only dialect text and placeholders are interpolated
	stmt := "INSERT INTO task_revisions (task_id, revision, subject, description, size_bytes, status, owner_id, priority, rank_key, parent_id, leased_until, reclaimed_from, reclaimed_at, deferred, deferred_until)" +
		" VALUES (" + strings.Join(values, ", ") + ")"
	if _, err := tx.ExecContext(ctx, stmt, q.Args...); err != nil {
		return s.db.Describe("messages: task revision", err)
	}

	if err := s.insertMaps(ctx, tx, "messages: task maps", "task_revision_maps (task_id, revision, map_kind, map_key, map_value)",
		RevisionKey{rev.TaskID, rev.Revision}, rev.Metadata, rev.Context); err != nil {
		return err
	}
	var rows [][]any
	for i, r := range rev.References {
		rows = append(rows, []any{rev.TaskID, rev.Revision, i + 1, r.Type, r.Target})
	}
	if len(rows) == 0 {
		return nil
	}
	return s.insertRows(ctx, tx, "messages: task references", "task_revision_refs (task_id, revision, ordinal, ref_type, target_id)", rows)
}

// insertMaps inserts a revision's metadata and context rows, if it has any.
// into is constant text.
func (s *Store) insertMaps(ctx context.Context, tx *sql.Tx, op, into string, key RevisionKey, metadata, context map[string]string) error {
	var rows [][]any
	for kind, m := range map[string]map[string]string{metadataKind: metadata, contextKind: context} {
		for k, v := range m {
			rows = append(rows, []any{key.ID, key.Revision, kind, k, v})
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return s.insertRows(ctx, tx, op, into, rows)
}

// revisionMessage is the message row of one revision.
type revisionMessage struct {
	channel, size int64
	key           RevisionKey
}

// written is what appendRevisions records about the write: the message at
// index i has seq first+i.
type written struct {
	first       int64
	at          time.Time
	sessionID   *int64
	displayName string
}

// appendRevisions takes len(msgs) consecutive seqs and inserts the message
// rows of type kind ("task" or "memory") in one statement. It is the last
// statement of the caller's write: see AppendTasks.
func (s *Store) appendRevisions(ctx context.Context, tx *sql.Tx, kind string, sender access.IdentityView, session *access.SessionView, msgs []revisionMessage) (written, error) {
	if err := CheckSender(sender, session); err != nil {
		return written{}, err
	}
	d := s.db.Dialect()
	first, createdAt, err := counters.NextSeq(ctx, tx, d, len(msgs), store.LockWait)
	if err != nil {
		return written{}, err // already described
	}
	w := written{first: first, at: createdAt.UTC()}
	var sid sql.NullInt64
	if session != nil {
		id := session.ID()
		w.sessionID, w.displayName = &id, session.DisplayName()
		sid = sql.NullInt64{Int64: id, Valid: true}
	}
	rows := make([][]any, len(msgs))
	for i, m := range msgs {
		seq := first + int64(i)
		rows[i] = []any{seq, m.channel, sender.ID(), string(sender.Kind()), sid,
			sql.NullString{String: w.displayName, Valid: w.displayName != ""}, timeArg(ms(createdAt)),
			kind, seq, d.Bool(false), m.size, m.key.ID, m.key.Revision}
	}
	if err := s.insertRows(ctx, tx, "messages: insert "+kind,
		"messages (seq, channel_id, sender_id, sender_kind, session_id, display_name, created_at, msg_type, thread_root, redacted, size_bytes, "+kind+"_id, "+kind+"_revision)", rows); err != nil {
		return written{}, err
	}
	return w, nil
}

// AppendTasks takes len(revs) consecutive seqs and inserts the revisions'
// message rows in one statement, each in its own channel. The caller holds
// every channel's row lock. It returns revs, in order, with Seq, UpdatedBy,
// UpdatedAt, SessionID and DisplayName set. As in Append, the counter row stays
// locked until tx ends, and no statement follows the insert. An empty revs is
// an error and takes no seq.
func (s *Store) AppendTasks(ctx context.Context, tx *sql.Tx, sender access.IdentityView, session *access.SessionView, revs []TaskRevision) ([]TaskRevision, error) {
	msgs := make([]revisionMessage, len(revs))
	for i, r := range revs {
		_, size := TaskSizes(r)
		msgs[i] = revisionMessage{r.ChannelID, size, RevisionKey{r.TaskID, r.Revision}}
	}
	w, err := s.appendRevisions(ctx, tx, "task", sender, session, msgs)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(revs)
	for i := range out {
		rev := &out[i]
		rev.Seq, rev.UpdatedBy, rev.UpdatedAt = w.first+int64(i), sender.ID(), w.at
		rev.SessionID, rev.DisplayName = w.sessionID, w.displayName
	}
	return out, nil
}

// inKeys binds the row-value list of the keys, of which there is at least one.
// Each statement has its own.
func inKeys(b *query, keys []RevisionKey) string {
	var list []string
	for _, k := range padded(keys) {
		list = append(list, "("+b.Bind(k.ID)+", "+b.Bind(k.Revision)+")")
	}
	return " IN (" + strings.Join(list, ", ") + ")"
}

// revisionMaps reads the metadata and context of the revisions named by keys,
// of which there is at least one, from the map table of kind ("task" or
// "memory").
func (s *Store) revisionMaps(ctx context.Context, q dialect.Queryer, kind string, keys []RevisionKey) (metadata, contexts map[RevisionKey]map[string]string, err error) {
	op := "messages: " + kind + " maps"
	b := &query{dialect.Binder{D: s.db.Dialect()}}
	rows, err := q.QueryContext(ctx, "SELECT "+kind+"_id, revision, map_kind, map_key, map_value FROM "+kind+"_revision_maps WHERE ("+kind+"_id, revision)"+inKeys(b, keys), b.Args...) //nolint:gosec // only constant text and dialect placeholders are interpolated
	if err != nil {
		return nil, nil, s.db.Describe(op, err)
	}
	defer func() { _ = rows.Close() }()
	metadata, contexts = map[RevisionKey]map[string]string{}, map[RevisionKey]map[string]string{}
	for rows.Next() {
		var key RevisionKey
		var mapKind, k, v string
		if err := rows.Scan(&key.ID, &key.Revision, &mapKind, &k, &v); err != nil {
			return nil, nil, s.db.Describe(op, err)
		}
		m := metadata
		if mapKind == contextKind {
			m = contexts
		}
		if m[key] == nil {
			m[key] = map[string]string{}
		}
		m[key][k] = v
	}
	if err := rows.Err(); err != nil {
		return nil, nil, s.db.Describe(op, err)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, s.db.Describe(op, err)
	}
	return metadata, contexts, nil
}

// TaskRevisions returns the stored revisions named by keys. A key with no
// revision row or no head row is missing from the result. Revision rows never
// change, so a caller that holds a head's revision number reads a consistent
// task.
func (s *Store) TaskRevisions(ctx context.Context, q dialect.Queryer, keys []RevisionKey) (map[RevisionKey]TaskRevision, error) {
	out := make(map[RevisionKey]TaskRevision, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	// The revision rows are read last, as in MemoryRevisions: one deleted
	// meanwhile is then absent, never returned without its maps or references.
	metadata, contexts, err := s.revisionMaps(ctx, q, "task", keys)
	if err != nil {
		return nil, err
	}
	b := &query{dialect.Binder{D: s.db.Dialect()}}
	refs, err := q.QueryContext(ctx, "SELECT task_id, revision, ref_type, target_id FROM task_revision_refs WHERE (task_id, revision)"+inKeys(b, keys)+" ORDER BY ordinal", b.Args...) //nolint:gosec // only dialect placeholders are interpolated
	if err != nil {
		return nil, s.db.Describe("messages: task references", err)
	}
	defer func() { _ = refs.Close() }()
	references := map[RevisionKey][]TaskRef{}
	for refs.Next() {
		var key RevisionKey
		var ref TaskRef
		if err := refs.Scan(&key.ID, &key.Revision, &ref.Type, &ref.Target); err != nil {
			return nil, s.db.Describe("messages: task reference scan", err)
		}
		references[key] = append(references[key], ref)
	}
	if err := refs.Err(); err != nil {
		return nil, s.db.Describe("messages: task references", err)
	}
	if err := refs.Close(); err != nil {
		return nil, s.db.Describe("messages: task references", err)
	}

	b = &query{dialect.Binder{D: s.db.Dialect()}}
	rows, err := q.QueryContext(ctx, "SELECT r.task_id, h.channel_id, r.revision, CASE WHEN h.is_comment = "+b.Bind(b.D.Bool(true))+" THEN 1 ELSE 0 END,"+
		" r.subject, r.description, r.status, r.rank_key, r.owner_id, r.parent_id, r.priority, r.leased_until, r.reclaimed_from, r.reclaimed_at,"+
		" m.seq, m.sender_id, m.created_at, m.session_id, m.display_name,"+
		" CASE WHEN r.deferred = "+b.Bind(b.D.Bool(true))+" THEN 1 ELSE 0 END, r.deferred_until"+
		" FROM task_revisions r JOIN tasks h ON h.id = r.task_id JOIN messages m ON m.task_id = r.task_id AND m.task_revision = r.revision"+
		" WHERE (r.task_id, r.revision)"+inKeys(b, keys), b.Args...) //nolint:gosec // only dialect placeholders are interpolated
	if err != nil {
		return nil, s.db.Describe("messages: task revisions", err)
	}
	defer func() { _ = rows.Close() }()
	optional := func(v sql.NullInt64) *int64 {
		if !v.Valid {
			return nil
		}
		return &v.Int64
	}
	optionalTime := func(v sql.NullTime) *time.Time {
		if !v.Valid {
			return nil
		}
		t := v.Time.UTC()
		return &t
	}
	for rows.Next() {
		var r TaskRevision
		var comment, deferred int64
		var description, status, rank, display sql.NullString
		var owner, parent, priority, reclaimedFrom, session sql.NullInt64
		var leased, reclaimedAt, deferredUntil sql.NullTime
		if err := rows.Scan(&r.TaskID, &r.ChannelID, &r.Revision, &comment, &r.Subject, &description, &status, &rank,
			&owner, &parent, &priority, &leased, &reclaimedFrom, &reclaimedAt,
			&r.Seq, &r.UpdatedBy, &r.UpdatedAt, &session, &display, &deferred, &deferredUntil); err != nil {
			return nil, s.db.Describe("messages: task revision scan", err)
		}
		r.Comment, r.Deferred = comment == 1, deferred == 1
		r.Description, r.Status, r.Rank, r.DisplayName = description.String, status.String, rank.String, display.String
		r.OwnerID, r.ParentID, r.ReclaimedFrom, r.SessionID = optional(owner), optional(parent), optional(reclaimedFrom), optional(session)
		if priority.Valid {
			v := int(priority.Int64)
			r.Priority = &v
		}
		r.LeasedUntil, r.ReclaimedAt = optionalTime(leased), optionalTime(reclaimedAt)
		r.DeferredUntil = optionalTime(deferredUntil)
		r.UpdatedAt = r.UpdatedAt.UTC()
		out[RevisionKey{r.TaskID, r.Revision}] = r
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("messages: task revisions", err)
	}
	if err := rows.Close(); err != nil {
		return nil, s.db.Describe("messages: task revisions", err)
	}

	for key, r := range out {
		r.Metadata, r.Context, r.References = metadata[key], contexts[key], references[key]
		out[key] = r
	}
	return out, nil
}
