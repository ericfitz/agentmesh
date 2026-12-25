package tasks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// The four writes are one path: lock the list, read it, decide in rules.go,
// then write. The caller holds the writer's identity row lock. Every refusal
// comes before the first row is written.

// Actor is who writes a revision. Charge is called once, before the first row
// is written, with the stored bytes of the revision about to be written.
type Actor struct {
	Sender  access.IdentityView
	Session *access.SessionView
	Context map[string]string
	Charge  func(stored int64) error
}

// Create adds a task or comment to the list.
func (s *Store) Create(ctx context.Context, tx *sql.Tx, list int64, a Actor, n NewTask) (Item, error) {
	nodes, err := s.lock(ctx, tx, list)
	if err != nil {
		return Item{}, err
	}
	next, err := newTask(NewTree(nodes), n)
	if err != nil {
		return Item{}, err
	}
	next.ChannelID = list
	return s.write(ctx, tx, a, nodes, next, 0)
}

// Update changes a task or comment. When p changes nothing it writes nothing
// and returns the current Item.
func (s *Store) Update(ctx context.Context, tx *sql.Tx, list, task int64, a Actor, p Patch) (Item, error) {
	return s.change(ctx, tx, list, task, a, func(t *Tree, cur messages.TaskRevision, now time.Time) (messages.TaskRevision, bool, error) {
		return update(t, cur, p, now)
	})
}

// Claim makes the writer the owner of a pending task (task-12).
func (s *Store) Claim(ctx context.Context, tx *sql.Tx, list, task int64, a Actor, leasedUntil *time.Time) (Item, error) {
	return s.change(ctx, tx, list, task, a, func(_ *Tree, cur messages.TaskRevision, now time.Time) (messages.TaskRevision, bool, error) {
		next, err := claim(cur, a.Sender.ID(), leasedUntil, now)
		return next, true, err
	})
}

// Release returns an in_progress task to pending (task-13).
func (s *Store) Release(ctx context.Context, tx *sql.Tx, list, task int64, a Actor) (Item, error) {
	return s.change(ctx, tx, list, task, a, func(_ *Tree, cur messages.TaskRevision, _ time.Time) (messages.TaskRevision, bool, error) {
		next, err := release(cur)
		return next, true, err
	})
}

// change writes the revision that decide makes of a task's current one.
func (s *Store) change(ctx context.Context, tx *sql.Tx, list, task int64, a Actor,
	decide func(*Tree, messages.TaskRevision, time.Time) (messages.TaskRevision, bool, error),
) (Item, error) {
	nodes, err := s.lock(ctx, tx, list)
	if err != nil {
		return Item{}, err
	}
	cur, comments, now, err := s.load(ctx, tx, list, task)
	if err != nil {
		return Item{}, err
	}
	tree := NewTree(nodes)
	next, changed, err := decide(tree, cur, now)
	if err != nil {
		return Item{}, err
	}
	if !changed {
		return derive(tree, cur, comments), nil
	}
	next.Revision++
	return s.write(ctx, tx, a, nodes, next, comments)
}

// lock locks the list, which must be a live channel of kind tasks, and reads
// its skeleton.
func (s *Store) lock(ctx context.Context, tx *sql.Tx, list int64) ([]Node, error) {
	ch, err := s.channels.LockLive(ctx, tx, list)
	if err != nil {
		return nil, err
	}
	if ch.View.Kind() != access.ChannelTasks {
		return nil, ports.ErrNotFound
	}
	hook.Reach(ctx, "tasks.write.locked")
	return s.skeleton(ctx, tx, list)
}

// load reads the current revision of a task of the list, its number of
// comments and the database clock, on this transaction. A task of another list
// is as unknown as one that does not exist.
func (s *Store) load(ctx context.Context, tx *sql.Tx, list, task int64) (cur messages.TaskRevision, comments int, now time.Time, err error) {
	d := s.db.Dialect()
	p := d.Placeholder
	var revision int64
	//nolint:gosec // dialect text only; values are bound
	err = tx.QueryRowContext(ctx, "SELECT revision, "+d.Now()+" FROM tasks WHERE id = "+p(1)+" AND channel_id = "+p(2), task, list).Scan(&revision, &now)
	if errors.Is(err, sql.ErrNoRows) {
		return cur, 0, now, ports.ErrNotFound
	}
	if err != nil {
		return cur, 0, now, s.db.Describe("tasks: head", err)
	}
	key := messages.TaskKey{TaskID: task, Revision: revision}
	revisions, err := s.messages.TaskRevisions(ctx, tx, []messages.TaskKey{key})
	if err != nil {
		return cur, 0, now, err
	}
	cur, ok := revisions[key]
	if !ok {
		return cur, 0, now, fmt.Errorf("tasks: task %d has no revision %d", task, revision)
	}
	//nolint:gosec // dialect text only; values are bound
	err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE parent_id = "+p(1)+" AND channel_id = "+p(2)+" AND is_comment = "+p(3),
		task, list, d.Bool(true)).Scan(&comments)
	if err != nil {
		return cur, 0, now, s.db.Describe("tasks: comment count", err)
	}
	return cur, comments, now.UTC(), nil
}

// write charges and stores one revision: the head (inserted when next has no
// task id), the revision and its message, which comes last (commit_order).
func (s *Store) write(ctx context.Context, tx *sql.Tx, a Actor, nodes []Node, next messages.TaskRevision, comments int) (Item, error) {
	next.Context = a.Context
	next, err := messages.StoredTaskRevision(next)
	if err != nil {
		return Item{}, err
	}
	_, size := messages.TaskSizes(next)
	if err := a.Charge(size); err != nil {
		return Item{}, err
	}
	if err := s.writeHead(ctx, tx, &next); err != nil {
		return Item{}, err
	}
	if err := s.messages.WriteTaskRevision(ctx, tx, next); err != nil {
		return Item{}, err
	}
	next, err = s.messages.AppendTask(ctx, tx, a.Sender, a.Session, next)
	if err != nil {
		return Item{}, err
	}
	if !next.Comment {
		node := Node{ID: next.TaskID, Parent: id(next.ParentID), Rank: next.Rank, Status: next.Status, Owner: id(next.OwnerID), Revision: next.Revision, Size: size}
		nodes = append(slices.DeleteFunc(nodes, func(n Node) bool { return n.ID == node.ID }), node)
	}
	return derive(NewTree(nodes), next, comments), nil
}

// writeHead inserts the task's head row and sets next.TaskID, or moves the
// head to next.
func (s *Store) writeHead(ctx context.Context, tx *sql.Tx, next *messages.TaskRevision) error {
	d := s.db.Dialect()
	var args []any
	bind := func(v any) string {
		args = append(args, v)
		return d.Placeholder(len(args))
	}
	text := func(v string) string { return bind(sql.NullString{String: v, Valid: v != ""}) }
	number := func(v *int64) string { return bind(sql.NullInt64{Int64: id(v), Valid: v != nil}) }
	var priority *int64
	if next.Priority != nil {
		v := int64(*next.Priority)
		priority = &v
	}
	// The values are bound in the order of the text.
	columns := func() (values [7]string) {
		values[0] = bind(next.Revision)
		values[1] = number(next.ParentID)
		values[2] = text(next.Rank)
		values[3] = text(next.Status)
		values[4] = number(next.OwnerID)
		values[5] = number(priority)
		values[6] = "NULL" // an absent time is not passed through TimeParam
		if next.LeasedUntil != nil {
			values[6] = d.TimeParam(bind(*next.LeasedUntil))
		}
		return values
	}
	if next.TaskID == 0 {
		list, comment := bind(next.ChannelID), bind(d.Bool(next.Comment))
		v := columns()
		//nolint:gosec // only dialect text and placeholders are interpolated
		stmt := "INSERT INTO tasks (channel_id, is_comment, revision, parent_id, rank_key, status, owner_id, priority, leased_until) VALUES (" +
			list + ", " + comment + ", " + v[0] + ", " + v[1] + ", " + v[2] + ", " + v[3] + ", " + v[4] + ", " + v[5] + ", " + v[6] + ")"
		var err error
		next.TaskID, err = d.InsertReturningID(ctx, tx, stmt, args...)
		return err
	}
	v := columns()
	//nolint:gosec // only dialect text and placeholders are interpolated
	stmt := "UPDATE tasks SET revision = " + v[0] + ", parent_id = " + v[1] + ", rank_key = " + v[2] + ", status = " + v[3] +
		", owner_id = " + v[4] + ", priority = " + v[5] + ", leased_until = " + v[6] + " WHERE id = " + bind(next.TaskID)
	if _, err := tx.ExecContext(ctx, stmt, args...); err != nil {
		return s.db.Describe("tasks: head update", err)
	}
	return nil
}
