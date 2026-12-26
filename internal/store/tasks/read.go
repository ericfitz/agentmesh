package tasks

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"strings"

	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Every read takes ids, revision numbers and sizes first, cuts the page, then
// reads only the page's revisions, by those numbers. A revision never changes,
// so the derived fields and the text describe the same one, whatever is written
// in between.

// Get returns the current revision of a task or comment of the list.
//
// shortcut: one task reads the whole list's skeleton and comment counts, move
// to stored derived fields and a count of this task's comments when a list
// outgrows that.
func (s *Store) Get(ctx context.Context, q dialect.Queryer, list, task int64) (Item, error) {
	nodes, err := s.skeleton(ctx, q, list)
	if err != nil {
		return Item{}, err
	}
	tree := NewTree(nodes)
	n, ok := tree.Node(task)
	revision := n.Revision
	if !ok { // a comment, or no task of this list
		var comment bool
		revision, comment, err = s.head(ctx, q, list, task)
		if err != nil {
			return Item{}, err
		}
		if !comment { // created since the skeleton was read
			return Item{}, ports.ErrNotFound
		}
	}
	counts, err := s.commentCounts(ctx, q, list)
	if err != nil {
		return Item{}, err
	}
	revisions, err := s.revisions(ctx, q, []messages.TaskKey{{TaskID: task, Revision: revision}})
	if err != nil {
		return Item{}, err
	}
	return derive(tree, revisions[0], counts[task]), nil
}

// Revision returns one stored revision for a replay: Derived is set when it is
// still the current one. ok is false when the revision or its task is gone.
func (s *Store) Revision(ctx context.Context, q dialect.Queryer, list, task, revision int64) (it Item, ok bool, err error) {
	cur, err := s.Get(ctx, q, list, task)
	if errors.Is(err, ports.ErrNotFound) {
		return Item{}, false, nil
	}
	if err != nil {
		return Item{}, false, err
	}
	if cur.Revision == revision {
		return cur, true, nil
	}
	key := messages.TaskKey{TaskID: task, Revision: revision}
	old, err := s.messages.TaskRevisions(ctx, q, []messages.TaskKey{key})
	if err != nil {
		return Item{}, false, err
	}
	r, ok := old[key]
	return Item{TaskRevision: r}, ok, nil
}

// Filter is list_tasks' filter: the ready filter (task-35), where Owner is used
// only with Ready, and Deferred, which includes hidden tasks (task-52).
type Filter struct {
	Ready    bool
	Owner    int64
	Deferred bool
}

// List returns non-comment tasks after the task `after` (0: from the start), in
// tree order, or with f.Ready only the ready ones, by priority then tree order.
// Without f.Deferred hidden tasks are left out, and leftOut counts them over the
// whole listing, whatever the cursor. next is the last item's id, 0 when the
// listing ends.
//
// shortcut: every page reads the whole list's skeleton (no text), move to a
// stored tree key when a list outgrows that.
func (s *Store) List(ctx context.Context, q dialect.Queryer, list int64, f Filter, after int64, limit int) (items []Item, next int64, leftOut int, err error) {
	nodes, err := s.skeleton(ctx, q, list)
	if err != nil {
		return nil, 0, 0, err
	}
	tree := NewTree(nodes)
	order := tree.Order()
	if f.Ready {
		order = tree.Flat()
	}
	candidate := func(id int64) bool { return !f.Ready || tree.Startable(id, f.Owner) }
	hidden := func(id int64) bool { return !f.Deferred && tree.Hidden(id) }
	for _, id := range order {
		if candidate(id) && hidden(id) {
			leftOut++
		}
	}
	if after != 0 {
		i := slices.Index(order, after)
		if i < 0 {
			return nil, 0, 0, cursor.ErrInvalid
		}
		order = order[i+1:]
	}
	// Filtered after the cursor: a task that is no longer listed keeps its position.
	order = slices.DeleteFunc(order, func(id int64) bool { return !candidate(id) || hidden(id) })
	rest := make([]sized, len(order))
	for i, id := range order {
		n, _ := tree.Node(id)
		rest[i] = sized{messages.TaskKey{TaskID: id, Revision: n.Revision}, n.Size}
	}
	counts, err := s.commentCounts(ctx, q, list)
	if err != nil {
		return nil, 0, 0, err
	}
	revisions, last, more, err := s.page(ctx, q, rest, limit)
	if err != nil {
		return nil, 0, 0, err
	}
	for _, r := range revisions {
		items = append(items, derive(tree, r, counts[r.TaskID]))
	}
	if more {
		next = cmp.Or(last.TaskID, after)
	}
	return items, next, leftOut, nil
}

// Comments returns task's comments, oldest first, after comment id `after`.
func (s *Store) Comments(ctx context.Context, q dialect.Queryer, list, task, after int64, limit int) (items []Item, next int64, err error) {
	_, comment, err := s.head(ctx, q, list, task)
	if err != nil {
		return nil, 0, err
	}
	if comment {
		return nil, 0, ports.ErrNotFound
	}
	if after != 0 {
		_, _, err := s.head(ctx, q, list, after)
		if errors.Is(err, ports.ErrNotFound) {
			return nil, 0, cursor.ErrInvalid
		}
		if err != nil {
			return nil, 0, err
		}
	}
	d := s.db.Dialect()
	p := d.Placeholder
	rest, err := s.sizes(ctx, q, "SELECT h.id, h.revision, m.size_bytes FROM tasks h"+ //nolint:gosec // dialect text only; values are bound
		" JOIN messages m ON m.task_id = h.id AND m.task_revision = h.revision"+
		" WHERE h.parent_id = "+p(1)+" AND h.channel_id = "+p(2)+" AND h.is_comment = "+p(3)+" AND h.id > "+p(4)+
		" ORDER BY h.id"+d.Limit(p(5)), task, list, d.Bool(true), after, limit+1)
	if err != nil {
		return nil, 0, err
	}
	revisions, last, more, err := s.page(ctx, q, rest, limit)
	if err != nil {
		return nil, 0, err
	}
	for _, r := range revisions {
		items = append(items, derive(nil, r, 0)) // a comment needs no tree
	}
	if more {
		next = cmp.Or(last.TaskID, after)
	}
	return items, next, nil
}

// History returns task's revisions below `before` (0: from the newest), newest first.
func (s *Store) History(ctx context.Context, q dialect.Queryer, list, task, before int64, limit int) (items []Item, next int64, err error) {
	if _, _, err := s.head(ctx, q, list, task); err != nil {
		return nil, 0, err
	}
	d := s.db.Dialect()
	p := d.Placeholder
	below := before
	if before == 0 {
		below = math.MaxInt64
	} else {
		var n int
		err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages WHERE task_id = "+p(1)+" AND task_revision = "+p(2), task, before).Scan(&n) //nolint:gosec // dialect text only; values are bound
		if err != nil {
			return nil, 0, s.db.Describe("tasks: history cursor", err)
		}
		if n == 0 {
			return nil, 0, cursor.ErrInvalid
		}
	}
	rest, err := s.sizes(ctx, q, "SELECT task_id, task_revision, size_bytes FROM messages"+ //nolint:gosec // dialect text only; values are bound
		" WHERE task_id = "+p(1)+" AND task_revision < "+p(2)+" ORDER BY task_revision DESC"+d.Limit(p(3)), task, below, limit+1)
	if err != nil {
		return nil, 0, err
	}
	revisions, last, more, err := s.page(ctx, q, rest, limit)
	if err != nil {
		return nil, 0, err
	}
	for _, r := range revisions {
		items = append(items, Item{TaskRevision: r})
	}
	if more {
		next = cmp.Or(last.Revision, before)
	}
	return items, next, nil
}

// sized is a revision a page may hold, with its message's size_bytes.
type sized struct {
	key  messages.TaskKey
	size int64
}

// cut takes the page from the front of rest: at most limit revisions and
// messages.MaxPageBytes, the first whatever its size (task-65). more reports
// that some are left.
func cut(rest []sized, limit int) (keys []messages.TaskKey, more bool) {
	used := 0
	for _, r := range rest {
		if len(keys) == limit || !messages.PageFits(used, int(r.size), len(keys)) {
			return keys, true
		}
		used += messages.EffectiveSizeBytes(int(r.size))
		keys = append(keys, r.key)
	}
	return keys, false
}

// page reads the revisions of the page that cut takes from rest. A revision
// deleted since its key was read is left out; last is the key of the last one
// found, zero when none was.
func (s *Store) page(ctx context.Context, q dialect.Queryer, rest []sized, limit int) (revisions []messages.TaskRevision, last messages.TaskKey, more bool, err error) {
	keys, more := cut(rest, limit)
	hook.Reach(ctx, "tasks.read.revisions")
	found, err := s.messages.TaskRevisions(ctx, q, keys)
	if err != nil {
		return nil, last, false, err
	}
	for _, k := range keys {
		if r, ok := found[k]; ok {
			revisions, last = append(revisions, r), k
		}
	}
	return revisions, last, more, nil
}

// sizes runs a statement that selects task id, revision and size_bytes.
func (s *Store) sizes(ctx context.Context, q dialect.Queryer, stmt string, args ...any) ([]sized, error) {
	rows, err := q.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, s.db.Describe("tasks: page sizes", err)
	}
	defer func() { _ = rows.Close() }()
	var out []sized
	for rows.Next() {
		var r sized
		if err := rows.Scan(&r.key.TaskID, &r.key.Revision, &r.size); err != nil {
			return nil, s.db.Describe("tasks: page sizes scan", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("tasks: page sizes", err)
	}
	return out, nil
}

// revisions reads the revisions named by keys, in their order. Each is one the
// caller just saw, so a missing one was deleted since: ports.ErrNotFound.
func (s *Store) revisions(ctx context.Context, q dialect.Queryer, keys []messages.TaskKey) ([]messages.TaskRevision, error) {
	hook.Reach(ctx, "tasks.read.revisions")
	found, err := s.messages.TaskRevisions(ctx, q, keys)
	if err != nil {
		return nil, err
	}
	out := make([]messages.TaskRevision, len(keys))
	for i, k := range keys {
		r, ok := found[k]
		if !ok {
			return nil, ports.ErrNotFound
		}
		out[i] = r
	}
	return out, nil
}

// head reads the head of a task or comment of the list. A task of another list
// is as unknown as one that does not exist.
func (s *Store) head(ctx context.Context, q dialect.Queryer, list, task int64) (revision int64, comment bool, err error) {
	p := s.db.Dialect().Placeholder
	var isComment int
	//nolint:gosec // dialect text only; values are bound
	err = q.QueryRowContext(ctx, "SELECT revision, CASE WHEN is_comment = "+p(1)+" THEN 1 ELSE 0 END FROM tasks WHERE id = "+p(2)+" AND channel_id = "+p(3),
		s.db.Dialect().Bool(true), task, list).Scan(&revision, &isComment)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, ports.ErrNotFound
	}
	if err != nil {
		return 0, false, s.db.Describe("tasks: head", err)
	}
	return revision, isComment == 1, nil
}

// commentCounts is the number of comments on each task of the list that has any.
func (s *Store) commentCounts(ctx context.Context, q dialect.Queryer, list int64) (map[int64]int, error) {
	d := s.db.Dialect()
	p := d.Placeholder
	rows, err := q.QueryContext(ctx, "SELECT parent_id, COUNT(*) FROM tasks WHERE channel_id = "+p(1)+" AND is_comment = "+p(2)+" GROUP BY parent_id", list, d.Bool(true)) //nolint:gosec // dialect text only; values are bound
	if err != nil {
		return nil, s.db.Describe("tasks: comment counts", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]int{}
	for rows.Next() {
		var task int64
		var n int
		if err := rows.Scan(&task, &n); err != nil {
			return nil, s.db.Describe("tasks: comment counts scan", err)
		}
		out[task] = n
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("tasks: comment counts", err)
	}
	return out, nil
}

// Lists returns two sets of lists, each ascending and once each. shown: the
// lists of the tasks named by targets and of the targets that the current
// revisions of tasks reference; a reader is shown their status. naming: the
// lists of the tasks whose current revision names one of tasks as
// blocked_by; a reader is shown only their ids. A list may be in both. A
// task that is not a task of list is ignored, and an id with no row adds
// nothing: an unknown id and a task of another list run the same statements.
func (s *Store) Lists(ctx context.Context, q dialect.Queryer, list int64, tasks, targets []int64) (shown, naming []int64, err error) {
	// lists adds to out the lists that one statement per group selects.
	lists := func(out *[]int64, ids []int64, stmt func(b *dialect.Binder, group []int64) string) error {
		return s.grouped(ctx, q, "tasks: lists", ids, stmt, func(rows *sql.Rows) error {
			var id int64
			err := rows.Scan(&id)
			*out = append(*out, id)
			return err
		})
	}
	err = lists(&shown, targets, func(b *dialect.Binder, group []int64) string {
		return "SELECT DISTINCT channel_id FROM tasks WHERE id IN " + in(b, group)
	})
	if err != nil {
		return nil, nil, err
	}
	err = lists(&shown, tasks, func(b *dialect.Binder, group []int64) string {
		stmt := "SELECT DISTINCT t.channel_id FROM tasks h" +
			" JOIN task_revision_refs f ON f.task_id = h.id AND f.revision = h.revision JOIN tasks t ON t.id = f.target_id"
		stmt += " WHERE h.channel_id = " + b.Bind(list)
		return stmt + " AND h.id IN " + in(b, group)
	})
	if err != nil {
		return nil, nil, err
	}
	err = lists(&naming, tasks, func(b *dialect.Binder, group []int64) string {
		stmt := "SELECT DISTINCT n.channel_id FROM tasks h" +
			" JOIN task_revision_refs f ON f.target_id = h.id AND f.ref_type = 'blocked_by'" +
			" JOIN tasks n ON n.id = f.task_id AND n.revision = f.revision"
		stmt += " WHERE h.channel_id = " + b.Bind(list)
		return stmt + " AND h.id IN " + in(b, group)
	})
	if err != nil {
		return nil, nil, err
	}
	slices.Sort(shown)
	slices.Sort(naming)
	return slices.Compact(shown), slices.Compact(naming), nil
}

// Show fills Refs of every item, and OpenBlockers and Blocks of the Derived
// ones, for a reader who may read the lists that readable maps to true. A
// list with no entry in readable is not readable. Of a target in a list that
// is not readable it reads the id and the list, nothing else.
func (s *Store) Show(ctx context.Context, q dialect.Queryer, items []Item, readable map[int64]bool) error {
	var targets, derived []int64
	for _, it := range items {
		for _, r := range it.References {
			targets = append(targets, r.Target)
		}
		if it.Derived {
			derived = append(derived, it.TaskID)
		}
	}
	slices.Sort(targets)
	targets = slices.Compact(targets)

	lists := map[int64]int64{} // a target that has a row, to its list
	err := s.grouped(ctx, q, "tasks: target lists", targets, func(b *dialect.Binder, group []int64) string {
		return "SELECT id, channel_id FROM tasks WHERE id IN " + in(b, group)
	}, func(rows *sql.Rows) error {
		var id, list int64
		err := rows.Scan(&id, &list)
		lists[id] = list
		return err
	})
	if err != nil {
		return err
	}

	// Only the targets in readable lists are read further.
	open := slices.DeleteFunc(slices.Clone(targets), func(id int64) bool { return !readable[lists[id]] })
	type text struct{ subject, status string }
	texts := map[int64]text{}
	err = s.grouped(ctx, q, "tasks: targets", open, func(b *dialect.Binder, group []int64) string {
		return "SELECT h.id, h.status, r.subject FROM tasks h JOIN task_revisions r ON r.task_id = h.id AND r.revision = h.revision" +
			" WHERE h.id IN " + in(b, group)
	}, func(rows *sql.Rows) error {
		var id int64
		var status sql.NullString // NULL on a comment
		var subject string
		err := rows.Scan(&id, &status, &subject)
		texts[id] = text{subject, status.String}
		return err
	})
	if err != nil {
		return err
	}

	blocks := map[int64][]Link{} // a task to the readable tasks that name it
	err = s.grouped(ctx, q, "tasks: blocks", derived, func(b *dialect.Binder, group []int64) string {
		return "SELECT f.target_id, n.id, n.channel_id FROM task_revision_refs f" +
			" JOIN tasks n ON n.id = f.task_id AND n.revision = f.revision" +
			" WHERE f.ref_type = 'blocked_by' AND f.target_id IN " + in(b, group)
	}, func(rows *sql.Rows) error {
		var target int64
		var l Link
		err := rows.Scan(&target, &l.Task, &l.List)
		if readable[l.List] {
			blocks[target] = append(blocks[target], l)
		}
		return err
	})
	if err != nil {
		return err
	}

	for i := range items {
		it := &items[i]
		it.Refs, it.OpenBlockers, it.Blocks = nil, nil, nil
		for _, r := range it.References {
			ref := Ref{Type: r.Type, Task: r.Target}
			list, found := lists[r.Target]
			t, shown := texts[r.Target]
			switch {
			case !found:
				ref.Missing = true
			case shown:
				ref.List, ref.Subject, ref.Status = list, t.subject, t.status
				// A comment has no status and never blocks (task-41).
				if it.Derived && r.Type == "blocked_by" && t.status != "" && t.status != "completed" && t.status != "rejected" {
					it.OpenBlockers = append(it.OpenBlockers, Link{r.Target, list})
				}
			}
			it.Refs = append(it.Refs, ref)
		}
		if it.Derived {
			links := blocks[it.TaskID]
			slices.SortFunc(links, func(a, b Link) int { return cmp.Compare(a.Task, b.Task) })
			// shortcut: blocks is cut at the 10000 entries of its schema, page
			// it if a task can be named by more.
			it.Blocks = links[:min(len(links), maxBlocks)]
		}
	}
	return nil
}

// maxBlocks is the maxItems of Task.blocks in the OpenAPI document.
const maxBlocks = 10000

// grouped runs one statement per group of ids, built by stmt, and calls scan
// for each of its rows.
func (s *Store) grouped(ctx context.Context, q dialect.Queryer, op string, ids []int64,
	stmt func(b *dialect.Binder, group []int64) string, scan func(*sql.Rows) error,
) error {
	for _, group := range groups(ids) {
		if err := s.query(ctx, q, op, func(b *dialect.Binder) string { return stmt(b, group) }, scan); err != nil {
			return err
		}
	}
	return nil
}

// query runs the statement that stmt builds and calls scan for each of its rows.
func (s *Store) query(ctx context.Context, q dialect.Queryer, op string,
	stmt func(b *dialect.Binder) string, scan func(*sql.Rows) error,
) error {
	b := &dialect.Binder{D: s.db.Dialect()}
	text := stmt(b)
	rows, err := q.QueryContext(ctx, text, b.Args...)
	if err != nil {
		return s.db.Describe(op, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return s.db.Describe(op, err)
		}
	}
	if err := rows.Err(); err != nil {
		return s.db.Describe(op, err)
	}
	return nil
}

// in binds ids, at most idGroup of them, as the list of an IN condition.
func in(b *dialect.Binder, ids []int64) string {
	ph := make([]string, len(ids))
	for i, id := range ids {
		ph[i] = b.Bind(id)
	}
	return "(" + strings.Join(ph, ", ") + ")"
}
