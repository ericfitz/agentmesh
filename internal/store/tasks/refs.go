package tasks

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

const (
	walkEdges  = 10000 // edges one request's cycle check may visit (task-21)
	walkLevels = 1000  // blocked_by edges from the request's targets to any task reached
	idGroup    = 1000  // ids per statement: Oracle takes no more in one IN list
)

// CycleReason is the one reason of every refused dependency (task-21).
const CycleReason = "would make a cycle or too long a chain of blocked_by references"

// groups cuts ids into runs of at most idGroup, for every statement that
// binds a list of ids.
func groups(ids []int64) [][]int64 { return slices.Collect(slices.Chunk(ids, idGroup)) }

// edges returns, for the ids that have any, the blocked_by targets of their
// current revisions. It is called with at most idGroup ids.
type edges func(ctx context.Context, ids []int64) (map[int64][]int64, error)

// walk is the cycle check of one request: breadth first from starts over
// blocked_by edges, each task's edges read once. Reaching a task of closes,
// a level past walkLevels and more than walkEdges edges are the same
// *Refusal (validation on references, CycleReason). Access is not its concern.
func walk(ctx context.Context, read edges, starts []int64, closes map[int64]bool) error {
	refused := invalid("references", CycleReason)
	seen := map[int64]bool{}
	var level []int64
	// visit puts an unseen task on next, and refuses one of closes.
	visit := func(next []int64, id int64) ([]int64, error) {
		if closes[id] {
			return nil, refused
		}
		if !seen[id] {
			seen[id] = true
			next = append(next, id)
		}
		return next, nil
	}
	var err error
	for _, id := range starts {
		if level, err = visit(level, id); err != nil {
			return err
		}
	}
	visited := 0
	// depth is the level of the tasks in level; the starts are level 0.
	for depth := 0; len(level) > 0; depth++ {
		if depth > walkLevels {
			return refused
		}
		var next []int64
		for _, group := range groups(level) {
			targets, err := read(ctx, group)
			if err != nil {
				return err
			}
			for _, to := range targets {
				if visited += len(to); visited > walkEdges {
					return refused
				}
				for _, id := range to {
					if next, err = visit(next, id); err != nil {
						return err
					}
				}
			}
		}
		level = next
	}
	return nil
}

// Walked is the proof that a request's dependencies were walked before its
// locks: the value task_graph had before the walk. A zero Walked matches no
// value, so a write given one walks under the counter.
type Walked struct {
	next int64 // what the write's bump of task_graph returns if no edge was added since
}

// Walk is the cycle check a create or update makes before it takes any lock
// (task-21, task-22). task is 0 on create. references is nil when the request
// does not name the member, and points at an empty list when it removes them.
// It reads task_graph, then walks from the task's resulting blocked_by targets;
// the task itself and every blocks entry close a cycle, and a blocks entry that
// names the task itself is that refusal too. A refusal is the one *Refusal of
// walk. A task that is not of list is ports.ErrNotFound.
func (s *Store) Walk(ctx context.Context, q dialect.Queryer, list, task int64, references *[]messages.TaskRef, blocks []Link) (Walked, error) {
	value, err := counters.Value(ctx, q, s.db.Dialect(), counters.TaskGraph)
	if err != nil {
		return Walked{}, err
	}
	if task != 0 {
		if _, _, err := s.head(ctx, q, list, task); err != nil {
			return Walked{}, err
		}
	}
	var starts []int64
	switch {
	case references != nil:
		starts = blockers(*references)
	case len(blocks) > 0 && task != 0:
		stored, err := s.edges(q)(ctx, []int64{task})
		if err != nil {
			return Walked{}, err
		}
		starts = stored[task]
	default:
		return Walked{}, nil // the request can add no edge
	}
	if err := s.cycle(ctx, q, task, starts, blocks); err != nil {
		return Walked{}, err
	}
	hook.Reach(ctx, "tasks.walk.done")
	return Walked{value + 1}, nil
}

// selfBlock refuses a blocks entry that names the task itself.
func selfBlock(task int64, blocks []Link) error {
	if task != 0 && slices.ContainsFunc(blocks, func(l Link) bool { return l.Task == task }) {
		return invalid("references", CycleReason)
	}
	return nil
}

// cycle is the whole check of one request: task waits for starts, and every
// blocks entry waits for task (0 while it is being created).
func (s *Store) cycle(ctx context.Context, q dialect.Queryer, task int64, starts []int64, blocks []Link) error {
	if err := selfBlock(task, blocks); err != nil {
		return err
	}
	closes := map[int64]bool{task: task != 0}
	for _, l := range blocks {
		closes[l.Task] = true
	}
	return walk(ctx, s.edges(q), starts, closes)
}

// edges reads the blocked_by rows of the current revisions of tasks, whatever
// their lists.
func (s *Store) edges(q dialect.Queryer) edges {
	return func(ctx context.Context, ids []int64) (map[int64][]int64, error) {
		out := map[int64][]int64{}
		err := s.grouped(ctx, q, "tasks: edges", ids, func(b *dialect.Binder, group []int64) string {
			return "SELECT h.id, f.target_id FROM tasks h" +
				" JOIN task_revision_refs f ON f.task_id = h.id AND f.revision = h.revision AND f.ref_type = 'blocked_by'" +
				" WHERE h.id IN " + in(b, group)
		}, func(rows *sql.Rows) error {
			var from, to int64
			err := rows.Scan(&from, &to)
			out[from] = append(out[from], to)
			return err
		})
		return out, err
	}
}

// References returns the references of a task's current revision. A task that is
// not of list holds none.
func (s *Store) References(ctx context.Context, q dialect.Queryer, list, task int64) ([]messages.TaskRef, error) {
	revision, _, err := s.head(ctx, q, list, task)
	if errors.Is(err, ports.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	key := messages.TaskKey{TaskID: task, Revision: revision}
	current, err := s.messages.TaskRevisions(ctx, q, []messages.TaskKey{key})
	return current[key].References, err
}

// Holds reports whether every link's task is a task or comment of its list.
func (s *Store) Holds(ctx context.Context, q dialect.Queryer, links []Link) (bool, error) {
	for _, l := range links {
		_, _, err := s.head(ctx, q, l.List, l.Task)
		if errors.Is(err, ports.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}
