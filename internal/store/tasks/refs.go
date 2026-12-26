package tasks

import (
	"context"
	"slices"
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
