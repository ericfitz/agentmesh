package tasks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// An abandoned task, a pending one whose owner is retired and one whose
// deferral has passed are due (task-15, task-16, task-51). Every request brings its list up to date before it reads or writes
// it (Current); a reclaim is a revision by the server identity (task-64) and is
// charged to nobody.

// ErrUnfinished is Current's answer when every sweep it may make took a full
// batch, so a list may still have due tasks.
var ErrUnfinished = errors.New("tasks: list not up to date")

// retired is the SQL condition that the owner of the task of alias t is retired.
func retired(t string) string {
	return "EXISTS (SELECT 1 FROM identities i WHERE i.id = " + t + ".owner_id AND i.retired_at IS NOT NULL)"
}

// due is the SQL condition that the task of alias t is due, by the database
// clock. It binds its arguments in text order, so its text goes where q is.
func (s *Store) due(q *dialect.Binder, t string) string {
	d := q.D
	cut := func() string { return d.NowPlusMillis(q.Bind(-s.grace.Milliseconds())) }
	abandoned := t + ".leased_until IS NULL" +
		" AND EXISTS (SELECT 1 FROM identities i WHERE i.id = " + t + ".owner_id AND i.kind = 'agent')" +
		" AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.identity_id = " + t + ".owner_id AND s.lease_expires_at > " + cut()
	abandoned += " AND (s.closed_at IS NULL OR s.closed_at > " + cut() + "))"
	abandoned += " AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.task_id = " + t + ".id AND m.sender_id = " + t + ".owner_id AND m.created_at > " + cut() + ")"
	return "((" + t + ".status = 'in_progress' AND (" + retired(t) + " OR " + t + ".leased_until <= " + d.Now() + " OR (" + abandoned + ")))" +
		" OR (" + t + ".status = 'pending' AND " + retired(t) + ")" +
		" OR " + t + ".deferred_until <= " + d.Now() + ")"
}

// Current brings the lists up to date: one probe of all of them, then, for
// each list with a due task, sweeps until one takes less than a batch. When a
// list is still due after s.sweeps batches it returns ErrUnfinished, having
// swept the others. A list that is gone is up to date. With no list it does
// nothing.
func (s *Store) Current(ctx context.Context, lists ...int64) error {
	due, err := s.dueLists(ctx, lists)
	if err != nil {
		return err
	}
	var unfinished error
	for _, list := range due {
		switch err := s.sweepList(ctx, list); {
		case errors.Is(err, ErrUnfinished):
			unfinished = err
		case err != nil:
			return err
		}
	}
	return unfinished
}

// Pass is maintenance's Current: every list with a due task, each given what
// Current gives one list. It goes on after a list that is left unfinished
// (ErrUnfinished) or whose sweep fails, and returns the probe's error or the
// lists' errors joined, each wrapped with its list id. Their text is logged:
// every error in them was described by the store or is this package's own.
func (s *Store) Pass(ctx context.Context) error {
	due, err := s.allDueLists(ctx)
	if err != nil {
		return err
	}
	var failed []error
	for _, list := range due {
		if err := s.sweepList(ctx, list); err != nil {
			failed = append(failed, fmt.Errorf("list %d: %w", list, err))
		}
	}
	return errors.Join(failed...)
}

// sweepList sweeps the list until a sweep takes less than a batch, at most
// s.sweeps times; a list that may still be due is ErrUnfinished.
func (s *Store) sweepList(ctx context.Context, list int64) error {
	taken := s.batch
	for i := 0; i < s.sweeps && taken >= s.batch; i++ {
		var err error
		if taken, err = s.Sweep(ctx, list); err != nil {
			return err
		}
	}
	if taken >= s.batch {
		return ErrUnfinished
	}
	return nil
}

// probe is the statement that selects the live lists with a due task, narrowed
// by term, which is an IN condition on t.channel_id followed by AND, or "".
// The term's values are bound before the call.
func (s *Store) probe(q *dialect.Binder, term string) string {
	return "SELECT DISTINCT t.channel_id FROM tasks t JOIN channels c ON c.id = t.channel_id AND c.live_name IS NOT NULL" +
		" WHERE " + term + s.due(q, "t")
}

// dueLists is the probe of the lists named: those that have a due task,
// ascending. No list, no statement.
func (s *Store) dueLists(ctx context.Context, lists []int64) (due []int64, err error) {
	err = s.grouped(ctx, s.db.SQL(), "tasks: probe", lists, func(b *dialect.Binder, group []int64) string {
		term := "t.channel_id IN " + in(b, group) + " AND "
		return s.probe(b, term)
	}, func(rows *sql.Rows) error {
		var list int64
		err := rows.Scan(&list)
		due = append(due, list)
		return err
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(due)
	return slices.Compact(due), nil
}

// allDueLists is the probe of every list, for Pass alone.
func (s *Store) allDueLists(ctx context.Context) ([]int64, error) {
	q := &dialect.Binder{D: s.db.Dialect()}
	stmt := s.probe(q, "")
	rows, err := s.db.SQL().QueryContext(ctx, stmt, q.Args...)
	if err != nil {
		return nil, s.db.Describe("tasks: probe", err)
	}
	defer func() { _ = rows.Close() }()
	var due []int64
	for rows.Next() {
		var list int64
		if err := rows.Scan(&list); err != nil {
			return nil, s.db.Describe("tasks: probe scan", err)
		}
		due = append(due, list)
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("tasks: probe", err)
	}
	slices.Sort(due)
	return due, nil
}

// Sweep reclaims at most one batch of the list's due tasks in one transaction
// and returns how many it took. A list that is gone is skipped (0, nil).
func (s *Store) Sweep(ctx context.Context, list int64) (taken int, err error) {
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		taken = 0
		if _, err := s.channels.LockLive(ctx, tx, list); errors.Is(err, ports.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		hook.Reach(ctx, "tasks.sweep.locked")
		var err error
		taken, err = s.reclaim(ctx, tx, list)
		return err
	})
	if err != nil {
		return 0, err
	}
	return taken, nil
}

// reclaim is Sweep under the list's lock: a fixed number of statements
// whatever the number of due tasks. The first writes the new revision rows;
// the next three find their tasks as those with a revision one past the head.
func (s *Store) reclaim(ctx context.Context, tx *sql.Tx, list int64) (int, error) {
	d := s.db.Dialect()
	exec := func(op, stmt string, args []any) (int, error) {
		res, err := tx.ExecContext(ctx, stmt, args...)
		if err != nil {
			return 0, s.db.Describe(op, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, s.db.Describe(op, err)
		}
		return int(n), nil
	}
	// next is true of the task of alias t that has a revision past its head.
	next := func(t string) string {
		return "EXISTS (SELECT 1 FROM task_revisions n WHERE n.task_id = " + t + ".id AND n.revision = " + t + ".revision + 1)"
	}

	q := &dialect.Binder{D: d}
	stmt := "INSERT INTO task_revisions (task_id, revision, subject, description, size_bytes, status, owner_id, priority, rank_key, parent_id, leased_until, reclaimed_from, reclaimed_at, deferred, deferred_until)" +
		" SELECT t.id, t.revision + 1, r.subject, r.description, r.size_bytes, 'pending'," +
		// The owner of a task that was not in progress stays unless it is retired.
		" CASE WHEN t.status <> 'in_progress' AND NOT " + retired("t") + " THEN t.owner_id END," +
		" r.priority, r.rank_key, r.parent_id, NULL," +
		" CASE WHEN t.status = 'in_progress' THEN t.owner_id END, CASE WHEN t.status = 'in_progress' THEN " + d.Now() + " END," +
		// Carried only while it is ahead: the exact complement of the due arm.
		" t.deferred, CASE WHEN t.deferred_until > " + d.Now() + " THEN t.deferred_until END" +
		" FROM tasks t JOIN task_revisions r ON r.task_id = t.id AND r.revision = t.revision" +
		" WHERE t.id IN (SELECT h.id FROM tasks h WHERE h.channel_id = " + q.Bind(list)
	stmt += " AND " + s.due(q, "h")
	stmt += " ORDER BY h.id" + d.Limit(q.Bind(s.batch)) + ")"
	if _, err := exec("tasks: reclaim revisions", stmt, q.Args); err != nil {
		return 0, err
	}

	q = &dialect.Binder{D: d}
	stmt = "INSERT INTO task_revision_maps (task_id, revision, map_kind, map_key, map_value)" +
		" SELECT v.task_id, v.revision + 1, v.map_kind, v.map_key, v.map_value" +
		" FROM tasks t JOIN task_revision_maps v ON v.task_id = t.id AND v.revision = t.revision" +
		" WHERE v.map_kind = 'metadata' AND t.channel_id = " + q.Bind(list) + " AND " + next("t")
	if _, err := exec("tasks: reclaim metadata", stmt, q.Args); err != nil {
		return 0, err
	}

	q = &dialect.Binder{D: d}
	stmt = "INSERT INTO task_revision_refs (task_id, revision, ordinal, ref_type, target_id)" +
		" SELECT f.task_id, f.revision + 1, f.ordinal, f.ref_type, f.target_id" +
		" FROM tasks t JOIN task_revision_refs f ON f.task_id = t.id AND f.revision = t.revision" +
		" WHERE t.channel_id = " + q.Bind(list) + " AND " + next("t")
	if _, err := exec("tasks: reclaim references", stmt, q.Args); err != nil {
		return 0, err
	}

	q = &dialect.Binder{D: d}
	// The head takes what the new revision says, so the rules are stated once.
	stmt = "UPDATE tasks SET (status, owner_id, leased_until, deferred, deferred_until) =" +
		" (SELECT n.status, n.owner_id, n.leased_until, n.deferred, n.deferred_until FROM task_revisions n" +
		" WHERE n.task_id = tasks.id AND n.revision = tasks.revision + 1), revision = revision + 1" +
		" WHERE channel_id = " + q.Bind(list) + " AND " + next("tasks")
	n, err := exec("tasks: reclaim heads", stmt, q.Args)
	if err != nil || n == 0 {
		return 0, err
	}

	// The new revisions are the current ones with no message.
	_, _, err = s.appendHeads(ctx, tx, n, func(*dialect.Binder) string {
		return "i.id, 'server', NULL, NULL, r.size_bytes, t.id, t.revision"
	}, func(q *dialect.Binder) string {
		return "JOIN task_revisions r ON r.task_id = t.id AND r.revision = t.revision CROSS JOIN identities i" +
			" WHERE i.name = 'server' AND t.channel_id = " + q.Bind(list) +
			" AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.task_id = t.id AND m.task_revision = t.revision)"
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}
