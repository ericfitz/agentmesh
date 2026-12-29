package tasks

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/messages"
)

// doomed is the condition that the head of alias h is what a delete of task
// removes: the task or one of its comments, of the list. A subtask is neither,
// so if one were ever missed, task_parent_id_fk fails the delete of the task's
// head and nothing is removed. It binds its arguments in text order, so its
// text goes where q is.
func doomed(q *dialect.Binder, h string, list, task int64) string {
	return h + ".channel_id = " + q.Bind(list) + " AND (" + h + ".id = " + q.Bind(task) +
		" OR (" + h + ".parent_id = " + q.Bind(task) + " AND " + h + ".is_comment = " + q.Bind(q.D.Bool(true)) + "))"
}

// appendHeads writes one message of type task for each of the n task heads
// that rest selects, in task id order: NextSeq(n) once, then one
// INSERT ... SELECT that numbers the rows from the range with ROW_NUMBER, and
// an error unless it writes n rows. cols is the SQL of sender_id, sender_kind,
// session_id, display_name, size_bytes, task_id and task_revision; rest is
// what follows "FROM tasks t". Both bind through q, in text order.
func (s *Store) appendHeads(ctx context.Context, tx *sql.Tx, n int, cols, rest func(q *dialect.Binder) string) (first int64, at time.Time, err error) {
	d := s.db.Dialect()
	first, at, err = counters.NextSeq(ctx, tx, d, n, store.LockWait)
	if err != nil {
		return 0, at, err // already described
	}
	q := &dialect.Binder{D: d}
	seq := func() string { return q.Bind(first-1) + " + ROW_NUMBER() OVER (ORDER BY t.id)" }
	// The values are bound in the order of the text.
	stmt := "INSERT INTO messages (seq, channel_id, sender_id, sender_kind, session_id, display_name, size_bytes, task_id, task_revision, created_at, msg_type, thread_root, redacted)" + //nolint:gosec // dialect text only; values are bound
		" SELECT " + seq() + ", t.channel_id, " + cols(q)
	stmt += ", " + d.TimeParam(q.Bind(at)) + ", 'task', " + seq() + ", " + q.Bind(d.Bool(false))
	stmt += " FROM tasks t " + rest(q)
	wrote, err := s.exec(ctx, tx, "tasks: messages of the heads", stmt, q.Args)
	if err != nil {
		return 0, at, err
	}
	if wrote != n {
		return 0, at, fmt.Errorf("tasks: %d task heads and %d messages", n, wrote)
	}
	return first, at, nil
}

// Delete removes a task or comment of the list with its comments, and every
// revision, metadata, context and reference row and message of each, and
// writes one final message for each (task-24). The Item holds only the named
// task's id, the revision of its final message, that message's seq and time.
// A reference to a removed task stays where it is (task-23).
func (s *Store) Delete(ctx context.Context, tx *sql.Tx, list, task int64, a Actor) (Item, error) {
	nodes, err := s.lock(ctx, tx, list, nil)
	if err != nil {
		return Item{}, err
	}
	revision, _, err := s.head(ctx, tx, list, task)
	if err != nil {
		return Item{}, err
	}
	if len(NewTree(nodes).Children(task)) > 0 {
		return Item{}, conflict("has_subtasks")
	}

	d := s.db.Dialect()
	q := &dialect.Binder{D: d}
	var n int
	//nolint:gosec // only dialect placeholders are interpolated
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks h WHERE "+doomed(q, "h", list, task), q.Args...).Scan(&n); err != nil {
		return Item{}, s.db.Describe("tasks: delete count", err)
	}
	// Each final message stores 1 byte. Every refusal comes before a row goes.
	session := a.Session
	if err := messages.CheckSender(a.Sender, session); err != nil {
		return Item{}, err
	}
	if err := a.Charge(int64(n)); err != nil {
		return Item{}, err
	}

	// The search rows go while the heads still name them: the heads' foreign
	// key to them is checked at the commit.
	q = &dialect.Binder{D: d}
	if _, err := s.exec(ctx, tx, "tasks: delete",
		"DELETE FROM search_items WHERE id IN (SELECT h.search_id FROM tasks h WHERE "+doomed(q, "h", list, task)+")", q.Args); err != nil {
		return Item{}, err
	}

	// The rows that name a doomed task go first, each statement choosing them
	// by the heads, which stay until their messages are written.
	for _, table := range []string{"task_revision_refs", "task_revision_maps", "messages", "task_revisions"} {
		q = &dialect.Binder{D: d}
		stmt := "DELETE FROM " + table + " WHERE "
		if table == "messages" {
			stmt += "channel_id = " + q.Bind(list) + " AND "
		}
		stmt += "task_id IN (SELECT h.id FROM tasks h WHERE " + doomed(q, "h", list, task) + ")"
		if _, err := s.exec(ctx, tx, "tasks: delete", stmt, q.Args); err != nil {
			return Item{}, err
		}
	}

	var sessionID sql.NullInt64
	var display sql.NullString
	if session != nil {
		sessionID = sql.NullInt64{Int64: session.ID(), Valid: true}
		display = sql.NullString{String: session.DisplayName(), Valid: session.DisplayName() != ""}
	}
	// A task's id is lower than its comments', so the first seq is its message.
	first, at, err := s.appendHeads(ctx, tx, n, func(q *dialect.Binder) string {
		return q.Bind(a.Sender.ID()) + ", " + q.Bind(string(a.Sender.Kind())) + ", " + q.Bind(sessionID) + ", " + q.Bind(display) +
			", 1, t.id, t.revision + 1"
	}, func(q *dialect.Binder) string {
		return "WHERE " + doomed(q, "t", list, task)
	})
	if err != nil {
		return Item{}, err
	}

	// The comments' heads, then the task's (task_parent_id_fk).
	for _, commentsOnly := range []bool{true, false} {
		q = &dialect.Binder{D: d}
		stmt := "DELETE FROM tasks WHERE " + doomed(q, "tasks", list, task)
		if commentsOnly {
			stmt += " AND tasks.id <> " + q.Bind(task)
		}
		if _, err := s.exec(ctx, tx, "tasks: delete", stmt, q.Args); err != nil {
			return Item{}, err
		}
	}
	return Item{TaskRevision: messages.TaskRevision{TaskID: task, Revision: revision + 1, Seq: first, UpdatedAt: at}}, nil
}
