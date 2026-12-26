package tasks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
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

// List returns non-comment tasks in tree order after the task `after` (0: from
// the start). next is the last item's id, 0 when the listing ends.
//
// shortcut: every page reads the whole list's skeleton (no text), move to a
// stored tree key when a list outgrows that.
func (s *Store) List(ctx context.Context, q dialect.Queryer, list, after int64, limit int) (items []Item, next int64, err error) {
	nodes, err := s.skeleton(ctx, q, list)
	if err != nil {
		return nil, 0, err
	}
	tree := NewTree(nodes)
	order := tree.Order()
	if after != 0 {
		i := slices.Index(order, after)
		if i < 0 {
			return nil, 0, cursor.ErrInvalid
		}
		order = order[i+1:]
	}
	rest := make([]sized, len(order))
	for i, id := range order {
		n, _ := tree.Node(id)
		rest[i] = sized{messages.TaskKey{TaskID: id, Revision: n.Revision}, n.Size}
	}
	counts, err := s.commentCounts(ctx, q, list)
	if err != nil {
		return nil, 0, err
	}
	revisions, more, err := s.page(ctx, q, rest, limit)
	if err != nil {
		return nil, 0, err
	}
	for _, r := range revisions {
		items = append(items, derive(tree, r, counts[r.TaskID]))
	}
	if more {
		next = revisions[len(revisions)-1].TaskID
	}
	return items, next, nil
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
	revisions, more, err := s.page(ctx, q, rest, limit)
	if err != nil {
		return nil, 0, err
	}
	for _, r := range revisions {
		items = append(items, derive(nil, r, 0)) // a comment needs no tree
	}
	if more {
		next = revisions[len(revisions)-1].TaskID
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
	revisions, more, err := s.page(ctx, q, rest, limit)
	if err != nil {
		return nil, 0, err
	}
	for _, r := range revisions {
		items = append(items, Item{TaskRevision: r})
	}
	if more {
		next = revisions[len(revisions)-1].Revision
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

// page reads the revisions of the page that cut takes from rest.
func (s *Store) page(ctx context.Context, q dialect.Queryer, rest []sized, limit int) (revisions []messages.TaskRevision, more bool, err error) {
	keys, more := cut(rest, limit)
	revisions, err = s.revisions(ctx, q, keys)
	return revisions, more, err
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
// caller just saw, so a missing one is an internal error.
func (s *Store) revisions(ctx context.Context, q dialect.Queryer, keys []messages.TaskKey) ([]messages.TaskRevision, error) {
	found, err := s.messages.TaskRevisions(ctx, q, keys)
	if err != nil {
		return nil, err
	}
	out := make([]messages.TaskRevision, len(keys))
	for i, k := range keys {
		r, ok := found[k]
		if !ok {
			return nil, fmt.Errorf("tasks: task %d has no revision %d", k.TaskID, k.Revision)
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
