package messages

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

// TaskKey names one stored revision.
type TaskKey struct{ TaskID, Revision int64 }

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
	Metadata, Context           map[string]string
	Seq, UpdatedBy              int64     // the message's seq and sender
	UpdatedAt                   time.Time // the message's created_at
	SessionID                   *int64
	DisplayName                 string
}

// The map_kind values of task_revision_maps.
const (
	metadataKind = "metadata"
	contextKind  = "context"
)

// TaskSizes returns the revision's size_bytes (subject, description, metadata)
// and its message's size_bytes (that plus the context). An entry with an empty
// value is not stored and does not count.
func TaskSizes(r TaskRevision) (revision, message int64) {
	mapSize := func(m map[string]string) (n int64) {
		for k, v := range m {
			if v != "" {
				n += int64(len(k) + len(v))
			}
		}
		return n
	}
	revision = int64(len(r.Subject)+len(r.Description)) + mapSize(r.Metadata)
	return revision, revision + mapSize(r.Context)
}

// StoredTaskRevision validates rev's caller text and returns it with only the
// metadata and context entries that are stored: an entry with an empty value is
// not, and a map left empty is nil. A bad field is ErrBadMessage.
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
	return rev, nil
}

// WriteTaskRevision inserts the task_revisions row and its task_revision_maps
// rows. It validates every field (StoredTaskRevision) and returns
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
	}
	//nolint:gosec // only dialect text and placeholders are interpolated
	stmt := "INSERT INTO task_revisions (task_id, revision, subject, description, size_bytes, status, owner_id, priority, rank_key, parent_id, leased_until, reclaimed_from, reclaimed_at)" +
		" VALUES (" + strings.Join(values, ", ") + ")"
	if _, err := tx.ExecContext(ctx, stmt, q.Args...); err != nil {
		return s.db.Describe("messages: task revision", err)
	}

	var rows [][]any
	for kind, m := range map[string]map[string]string{metadataKind: rev.Metadata, contextKind: rev.Context} {
		for k, v := range m {
			rows = append(rows, []any{rev.TaskID, rev.Revision, kind, k, v})
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return s.insertRows(ctx, tx, "messages: task maps", "task_revision_maps (task_id, revision, map_kind, map_key, map_value)", rows)
}

// AppendTask takes one seq and inserts the revision's message row. The caller
// holds the list's channel row lock. It returns rev with Seq, UpdatedBy,
// UpdatedAt, SessionID and DisplayName set. As in Append, the counter row
// stays locked until tx ends, and no statement follows the insert.
func (s *Store) AppendTask(ctx context.Context, tx *sql.Tx, sender access.IdentityView, session *access.SessionView, rev TaskRevision) (TaskRevision, error) {
	if err := checkSender(sender, session); err != nil {
		return TaskRevision{}, err
	}
	d := s.db.Dialect()
	hook.Reach(ctx, "messages.append_task.before_counter")
	seq, createdAt, err := counters.NextSeq(ctx, tx, d, 1, store.LockWait)
	if err != nil {
		return TaskRevision{}, err // already described
	}
	rev.Seq, rev.UpdatedBy, rev.UpdatedAt = seq, sender.ID(), createdAt.UTC()
	rev.SessionID, rev.DisplayName = nil, ""
	var sessionID sql.NullInt64
	if session != nil {
		id := session.ID()
		rev.SessionID, rev.DisplayName = &id, session.DisplayName()
		sessionID = sql.NullInt64{Int64: id, Valid: true}
	}
	_, size := TaskSizes(rev)
	p := d.Placeholder
	//nolint:gosec // only dialect placeholders are interpolated
	stmt := "INSERT INTO messages (seq, channel_id, sender_id, sender_kind, session_id, display_name, created_at, msg_type, thread_root, redacted, size_bytes, task_id, task_revision)" +
		" VALUES (" + p(1) + ", " + p(2) + ", " + p(3) + ", " + p(4) + ", " + p(5) + ", " + p(6) + ", " + d.TimeParam(p(7)) + ", 'task', " + p(8) + ", " + p(9) + ", " + p(10) + ", " + p(11) + ", " + p(12) + ")"
	if _, err := tx.ExecContext(ctx, stmt, seq, rev.ChannelID, sender.ID(), string(sender.Kind()), sessionID,
		sql.NullString{String: rev.DisplayName, Valid: rev.DisplayName != ""}, ms(createdAt),
		seq, d.Bool(false), size, rev.TaskID, rev.Revision); err != nil {
		return TaskRevision{}, s.db.Describe("messages: insert task", err)
	}
	return rev, nil
}

// TaskRevisions returns the stored revisions named by keys. A key with no
// revision row or no head row is missing from the result. Revision rows never
// change, so a caller that holds a head's revision number reads a consistent
// task.
func (s *Store) TaskRevisions(ctx context.Context, q dialect.Queryer, keys []TaskKey) (map[TaskKey]TaskRevision, error) {
	out := make(map[TaskKey]TaskRevision, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	// in binds the row-value list of the keys; each statement has its own.
	in := func(b *query) string {
		var list []string
		for _, k := range padded(keys) {
			list = append(list, "("+b.Bind(k.TaskID)+", "+b.Bind(k.Revision)+")")
		}
		return " IN (" + strings.Join(list, ", ") + ")"
	}

	b := &query{dialect.Binder{D: s.db.Dialect()}}
	rows, err := q.QueryContext(ctx, "SELECT r.task_id, h.channel_id, r.revision, CASE WHEN h.is_comment = "+b.Bind(b.D.Bool(true))+" THEN 1 ELSE 0 END,"+
		" r.subject, r.description, r.status, r.rank_key, r.owner_id, r.parent_id, r.priority, r.leased_until, r.reclaimed_from, r.reclaimed_at,"+
		" m.seq, m.sender_id, m.created_at, m.session_id, m.display_name"+
		" FROM task_revisions r JOIN tasks h ON h.id = r.task_id JOIN messages m ON m.task_id = r.task_id AND m.task_revision = r.revision"+
		" WHERE (r.task_id, r.revision)"+in(b), b.Args...) //nolint:gosec // only dialect placeholders are interpolated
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
		var comment int64
		var description, status, rank, display sql.NullString
		var owner, parent, priority, reclaimedFrom, session sql.NullInt64
		var leased, reclaimedAt sql.NullTime
		if err := rows.Scan(&r.TaskID, &r.ChannelID, &r.Revision, &comment, &r.Subject, &description, &status, &rank,
			&owner, &parent, &priority, &leased, &reclaimedFrom, &reclaimedAt,
			&r.Seq, &r.UpdatedBy, &r.UpdatedAt, &session, &display); err != nil {
			return nil, s.db.Describe("messages: task revision scan", err)
		}
		r.Comment = comment == 1
		r.Description, r.Status, r.Rank, r.DisplayName = description.String, status.String, rank.String, display.String
		r.OwnerID, r.ParentID, r.ReclaimedFrom, r.SessionID = optional(owner), optional(parent), optional(reclaimedFrom), optional(session)
		if priority.Valid {
			v := int(priority.Int64)
			r.Priority = &v
		}
		r.LeasedUntil, r.ReclaimedAt = optionalTime(leased), optionalTime(reclaimedAt)
		r.UpdatedAt = r.UpdatedAt.UTC()
		out[TaskKey{r.TaskID, r.Revision}] = r
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("messages: task revisions", err)
	}
	if err := rows.Close(); err != nil {
		return nil, s.db.Describe("messages: task revisions", err)
	}

	b = &query{dialect.Binder{D: s.db.Dialect()}}
	maps, err := q.QueryContext(ctx, "SELECT task_id, revision, map_kind, map_key, map_value FROM task_revision_maps WHERE (task_id, revision)"+in(b), b.Args...) //nolint:gosec // only dialect placeholders are interpolated
	if err != nil {
		return nil, s.db.Describe("messages: task maps", err)
	}
	defer func() { _ = maps.Close() }()
	for maps.Next() {
		var key TaskKey
		var kind, k, v string
		if err := maps.Scan(&key.TaskID, &key.Revision, &kind, &k, &v); err != nil {
			return nil, s.db.Describe("messages: task map scan", err)
		}
		r, ok := out[key]
		if !ok {
			continue
		}
		m := &r.Metadata
		if kind == contextKind {
			m = &r.Context
		}
		if *m == nil {
			*m = map[string]string{}
		}
		(*m)[k] = v
		out[key] = r
	}
	if err := maps.Err(); err != nil {
		return nil, s.db.Describe("messages: task maps", err)
	}
	return out, nil
}
