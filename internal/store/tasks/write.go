package tasks

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// The four writes are one path: lock the lists, read, decide in rules.go, then
// write. The caller holds the writer's identity row lock. Every refusal comes
// before the first row is written, except the one cycle finds under the counter
// counters.TaskGraph: the caller rolls its transaction back on any error.

// Actor is who writes. Charge is called once, before the first row is written,
// with the stored bytes of every revision about to be written.
type Actor struct {
	Sender   access.IdentityView
	Session  *access.SessionView
	Context  map[string]string
	Charge   func(stored int64) error
	Readable map[int64]bool // the lists the writer may read, for Show; a list with no entry is not readable
	Walked   Walked         // the walk made before the locks, when the request made one
}

// Create adds a task or comment to the list.
func (s *Store) Create(ctx context.Context, tx *sql.Tx, list int64, a Actor, n NewTask) (Item, error) {
	nodes, err := s.lock(ctx, tx, list, n.Blocks)
	if err != nil {
		return Item{}, err
	}
	next, err := newTask(NewTree(nodes), n)
	if err != nil {
		return Item{}, err
	}
	var now time.Time
	if n.Deferral.Until != nil {
		if now, err = s.db.NowOn(ctx, tx); err != nil {
			return Item{}, err
		}
	}
	if next.Deferred, next.DeferredUntil, err = deferral(n.Deferral, now); err != nil {
		return Item{}, err
	}
	next.ChannelID = list
	return s.write(ctx, tx, a, nodes, messages.TaskRevision{}, next, 0, n.Blocks)
}

// Update changes a task or comment. When p changes nothing of it, it returns
// the current revision, and writes at most the revisions of p.Blocks.
func (s *Store) Update(ctx context.Context, tx *sql.Tx, list, task int64, a Actor, p Patch) (Item, error) {
	return s.change(ctx, tx, list, task, a, p.Blocks, func(t *Tree, cur messages.TaskRevision, now time.Time) (messages.TaskRevision, bool, error) {
		// One removed since the caller's check is as unknown as any other.
		for _, r := range p.Held {
			if !slices.Contains(cur.References, r) {
				return cur, false, ports.ErrNotFound
			}
		}
		return update(t, cur, p, now)
	})
}

// Claim makes the writer the owner of a pending task (task-12).
func (s *Store) Claim(ctx context.Context, tx *sql.Tx, list, task int64, a Actor, leasedUntil *time.Time) (Item, error) {
	return s.change(ctx, tx, list, task, a, nil, func(t *Tree, cur messages.TaskRevision, now time.Time) (messages.TaskRevision, bool, error) {
		n, _ := t.Node(cur.TaskID)
		next, err := claim(cur, n.Blocked, a.Sender.ID(), leasedUntil, now)
		return next, true, err
	})
}

// Release returns an in_progress task to pending (task-13).
func (s *Store) Release(ctx context.Context, tx *sql.Tx, list, task int64, a Actor) (Item, error) {
	return s.change(ctx, tx, list, task, a, nil, func(_ *Tree, cur messages.TaskRevision, _ time.Time) (messages.TaskRevision, bool, error) {
		next, err := release(cur)
		return next, true, err
	})
}

// Defer defers a pending task (task-50).
func (s *Store) Defer(ctx context.Context, tx *sql.Tx, list, task int64, a Actor, d Deferral) (Item, error) {
	return s.change(ctx, tx, list, task, a, nil, func(_ *Tree, cur messages.TaskRevision, now time.Time) (messages.TaskRevision, bool, error) {
		return deferTask(cur, d, now)
	})
}

// Undefer clears both forms of a task's deferral (task-51).
func (s *Store) Undefer(ctx context.Context, tx *sql.Tx, list, task int64, a Actor) (Item, error) {
	return s.change(ctx, tx, list, task, a, nil, func(_ *Tree, cur messages.TaskRevision, _ time.Time) (messages.TaskRevision, bool, error) {
		next, changed := undefer(cur)
		return next, changed, nil
	})
}

// change writes the revision that decide makes of a task's current one.
func (s *Store) change(ctx context.Context, tx *sql.Tx, list, task int64, a Actor, blocks []Link,
	decide func(*Tree, messages.TaskRevision, time.Time) (messages.TaskRevision, bool, error),
) (Item, error) {
	nodes, err := s.lock(ctx, tx, list, blocks)
	if err != nil {
		return Item{}, err
	}
	cur, comments, now, err := s.load(ctx, tx, list, task)
	if err != nil {
		return Item{}, err
	}
	next, changed, err := decide(NewTree(nodes), cur, now)
	if err != nil {
		return Item{}, err
	}
	if changed {
		next.Revision++
	} else {
		next = cur
	}
	return s.write(ctx, tx, a, nodes, cur, next, comments, blocks)
}

// lock locks the request's list and the list of every blocks entry, each once,
// in ascending id, each a live channel of kind tasks, and reads the skeleton of
// the request's list.
func (s *Store) lock(ctx context.Context, tx *sql.Tx, list int64, blocks []Link) ([]Node, error) {
	lists := []int64{list}
	for _, l := range blocks {
		lists = append(lists, l.List)
	}
	slices.Sort(lists)
	for _, id := range slices.Compact(lists) {
		ch, err := s.channels.LockLive(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		if ch.View.Kind() != access.ChannelTasks {
			return nil, ports.ErrNotFound
		}
	}
	hook.Reach(ctx, "tasks.write.locked")
	return s.skeleton(ctx, tx, list)
}

// targets is the next revision of every blocks target that gets one, without
// the new reference, which needs the task's id.
func (s *Store) targets(ctx context.Context, tx *sql.Tx, task int64, blocks []Link) ([]messages.TaskRevision, error) {
	keys := make([]messages.RevisionKey, len(blocks))
	for i, l := range blocks {
		revision, _, err := s.head(ctx, tx, l.List, l.Task)
		if err != nil {
			return nil, err
		}
		keys[i] = messages.RevisionKey{ID: l.Task, Revision: revision}
	}
	current, err := s.revisions(ctx, tx, keys)
	if err != nil {
		return nil, err
	}
	var out []messages.TaskRevision
	for _, r := range current {
		ok, err := gains(r, task)
		if err != nil {
			return nil, err
		}
		if ok {
			r.Revision++
			out = append(out, r)
		}
	}
	return out, nil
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
	revisions, err := s.revisions(ctx, tx, []messages.RevisionKey{{ID: task, Revision: revision}})
	if err != nil {
		return cur, 0, now, err
	}
	//nolint:gosec // dialect text only; values are bound
	err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE parent_id = "+p(1)+" AND channel_id = "+p(2)+" AND is_comment = "+p(3),
		task, list, d.Bool(true)).Scan(&comments)
	if err != nil {
		return cur, 0, now, s.db.Describe("tasks: comment count", err)
	}
	return revisions[0], comments, now.UTC(), nil
}

// write stores next, the request's task, when its revision is not cur's, and
// the revision of every blocks target that gains a reference. It charges them
// all first, and takes its counters last: that of the list's scope
// (counters.TaskGraph) when an edge is new, then commit_order with the
// messages. cur is zero on create.
func (s *Store) write(ctx context.Context, tx *sql.Tx, a Actor, nodes []Node, cur, next messages.TaskRevision,
	comments int, blocks []Link,
) (Item, error) {
	task := cur.TaskID // 0 until a new task has its head
	// Before the targets are read: this one would be a second revision of the task.
	if err := selfBlock(task, blocks); err != nil {
		return Item{}, err
	}
	targets, err := s.targets(ctx, tx, task, blocks)
	if err != nil {
		return Item{}, err
	}
	newEdge := len(targets) > 0 || addsBlocker(cur.References, next.References)
	own := next.Revision != cur.Revision
	revs := targets
	if own {
		revs = append([]messages.TaskRevision{next}, targets...)
	}
	var total int64 // of all the messages
	for i := range revs {
		revs[i].Context = a.Context
		if revs[i], err = messages.StoredTaskRevision(revs[i]); err != nil {
			return Item{}, err
		}
		_, n := messages.TaskSizes(revs[i])
		total += n
	}
	if len(revs) > 0 {
		if err := a.Charge(total); err != nil {
			return Item{}, err
		}
	}
	for i := range revs {
		r := &revs[i]
		if !own || i > 0 {
			r.References = append(slices.Clip(r.References), messages.TaskRef{Type: "blocked_by", Target: task})
		}
		if err := s.writeHead(ctx, tx, r); err != nil {
			return Item{}, err
		}
		if own && i == 0 {
			task = r.TaskID
		}
		if err := s.messages.WriteTaskRevision(ctx, tx, *r); err != nil {
			return Item{}, err
		}
	}

	// An edit of the text writes the words again; a new task's were written
	// with its head, and a blocks target keeps its own.
	if own && cur.TaskID != 0 && (revs[0].Subject != cur.Subject || revs[0].Description != cur.Description) {
		if err := s.reword(ctx, tx, revs[0]); err != nil {
			return Item{}, err
		}
	}

	// Every read comes before the first counter.
	shown := cur
	if own {
		shown = revs[0]
		if !shown.Comment {
			blocked, err := s.blocked(ctx, tx, task)
			if err != nil {
				return Item{}, err
			}
			node := Node{ID: task, Parent: id(shown.ParentID), Rank: shown.Rank, Status: shown.Status, Owner: id(shown.OwnerID), Blocked: blocked, Deferred: isDeferred(shown)}
			nodes = append(slices.DeleteFunc(nodes, func(n Node) bool { return n.ID == node.ID }), node)
		}
	}
	items := []Item{derive(NewTree(nodes), shown, comments)}
	if err := s.Show(ctx, tx, items, a.Readable); err != nil {
		return Item{}, err
	}
	if len(revs) == 0 {
		return items[0], nil
	}

	// shortcut: lists outside every scope share one counter; give such teams
	// scopes, or count per connected group of lists, when their dependency
	// writes queue.
	if newEdge {
		scope, err := s.scope(ctx, tx, next.ChannelID) // before the counter
		if err != nil {
			return Item{}, err
		}
		value, err := counters.Bump(ctx, tx, s.db.Dialect(), counters.TaskGraph(scope), store.LockWait)
		if err != nil {
			return Item{}, err
		}
		// An edge committed since the walk may close a cycle with this
		// request's: walk again, while no other edge can be added.
		if value != a.Walked.next {
			if err := s.cycle(ctx, tx, scope, task, blockers(next.References), blocks); err != nil {
				return Item{}, err
			}
		}
	}
	appended, err := s.messages.AppendTasks(ctx, tx, a.Sender, a.Session, revs)
	if err != nil {
		return Item{}, err
	}
	if own {
		items[0].TaskRevision = appended[0]
	}
	return items[0], nil
}

// reword writes the words of r's search row again.
func (s *Store) reword(ctx context.Context, tx *sql.Tx, r messages.TaskRevision) error {
	var search int64
	err := tx.QueryRowContext(ctx, "SELECT search_id FROM tasks WHERE id = "+s.db.Dialect().Placeholder(1), r.TaskID).Scan(&search)
	if err != nil {
		return s.db.Describe("tasks: search row", err)
	}
	return s.messages.UpdateWords(ctx, tx, search, r.Subject, r.Description)
}

// blocked reports whether the task is blocked, as this transaction sees it.
func (s *Store) blocked(ctx context.Context, tx *sql.Tx, task int64) (bool, error) {
	b := &dialect.Binder{D: s.db.Dialect()}
	// The values are bound in the order of the text.
	stmt := "SELECT COUNT(*) FROM tasks h WHERE " + blockedSQL(b, "h")
	stmt += " AND h.id = " + b.Bind(task)
	var n int
	if err := tx.QueryRowContext(ctx, stmt, b.Args...).Scan(&n); err != nil {
		return false, s.db.Describe("tasks: blocked", err)
	}
	return n > 0, nil
}

// writeHead inserts the task's search row and head row and sets next.TaskID,
// or moves the head to next.
func (s *Store) writeHead(ctx context.Context, tx *sql.Tx, next *messages.TaskRevision) error {
	d := s.db.Dialect()
	b := dialect.Binder{D: d}
	text := func(v string) string { return b.Bind(sql.NullString{String: v, Valid: v != ""}) }
	number := func(v *int64) string { return b.Bind(sql.NullInt64{Int64: id(v), Valid: v != nil}) }
	var priority *int64
	if next.Priority != nil {
		v := int64(*next.Priority)
		priority = &v
	}
	// The values are bound in the order of the text.
	// An absent time is not passed through TimeParam.
	optionalTime := func(v *time.Time) string {
		if v == nil {
			return "NULL"
		}
		return d.TimeParam(b.Bind(*v))
	}
	v := [9]string{b.Bind(next.Revision), number(next.ParentID), text(next.Rank), text(next.Status), number(next.OwnerID), number(priority),
		optionalTime(next.LeasedUntil), b.Bind(d.Bool(next.Deferred)), optionalTime(next.DeferredUntil)}
	if next.TaskID == 0 {
		search, err := s.messages.InsertWords(ctx, tx, next.Subject, next.Description)
		if err != nil {
			return err
		}
		//nolint:gosec // only dialect text and placeholders are interpolated
		stmt := "INSERT INTO tasks (revision, parent_id, rank_key, status, owner_id, priority, leased_until, deferred, deferred_until, channel_id, is_comment, search_id) VALUES (" +
			v[0] + ", " + v[1] + ", " + v[2] + ", " + v[3] + ", " + v[4] + ", " + v[5] + ", " + v[6] + ", " + v[7] + ", " + v[8] + ", " +
			b.Bind(next.ChannelID) + ", " + b.Bind(d.Bool(next.Comment)) + ", " + b.Bind(search) + ")"
		next.TaskID, err = d.InsertReturningID(ctx, tx, stmt, b.Args...)
		return err
	}
	//nolint:gosec // only dialect text and placeholders are interpolated
	stmt := "UPDATE tasks SET revision = " + v[0] + ", parent_id = " + v[1] + ", rank_key = " + v[2] + ", status = " + v[3] +
		", owner_id = " + v[4] + ", priority = " + v[5] + ", leased_until = " + v[6] +
		", deferred = " + v[7] + ", deferred_until = " + v[8] + " WHERE id = " + b.Bind(next.TaskID)
	if _, err := tx.ExecContext(ctx, stmt, b.Args...); err != nil {
		return s.db.Describe("tasks: head update", err)
	}
	return nil
}
