package tasks

import (
	"cmp"
	"slices"
	"strings"
)

// Node is one non-comment task of a list's skeleton.
type Node struct {
	ID, Parent     int64 // Parent 0 at the top level
	Rank, Status   string
	Owner          int64 // 0 when unowned
	Revision, Size int64 // the head's revision and its message's size_bytes
	Priority       int   // 0 to 4; 5 when the task has none, so that it sorts last (task-35)
	Blocked        bool  // an open blocked_by target (task-33)
	Deferred       bool  // the task's own deferral holds, either form (task-52)
}

// Tree is a list's skeleton. It trusts its input: the foreign key and the
// parent check under the list's lock rule out an unknown parent and a cycle.
type Tree struct {
	nodes    map[int64]Node
	children map[int64][]Node // by parent, in sibling order
}

// NewTree builds the tree of one list.
func NewTree(nodes []Node) *Tree {
	t := &Tree{nodes: map[int64]Node{}, children: map[int64][]Node{}}
	for _, n := range nodes {
		t.nodes[n.ID] = n
		t.children[n.Parent] = append(t.children[n.Parent], n)
	}
	for _, siblings := range t.children {
		slices.SortFunc(siblings, func(a, b Node) int {
			return cmp.Or(strings.Compare(a.Rank, b.Rank), cmp.Compare(a.ID, b.ID))
		})
	}
	return t
}

// Node returns the task id, and whether the list has it.
func (t *Tree) Node(id int64) (Node, bool) {
	n, ok := t.nodes[id]
	return n, ok
}

// Order is every task depth first, siblings by rank bytes then id (task-32).
func (t *Tree) Order() []int64 {
	order := make([]int64, 0, len(t.nodes))
	var walk func(parent int64)
	walk = func(parent int64) {
		for _, n := range t.children[parent] {
			order = append(order, n.ID)
			walk(n.ID)
		}
	}
	walk(0)
	return order
}

// Depth is id's level, the top level being 1 (task-20).
func (t *Tree) Depth(id int64) int {
	depth := 0
	for ; id != 0; id = t.nodes[id].Parent {
		depth++
	}
	return depth
}

// Height is the number of levels of id's subtree, id included.
func (t *Tree) Height(id int64) int {
	below := 0
	for _, n := range t.children[id] {
		below = max(below, t.Height(n.ID))
	}
	return below + 1
}

// IsAncestor reports whether a is above of. A task is not its own ancestor.
func (t *Tree) IsAncestor(a, of int64) bool {
	for of != 0 {
		if of = t.nodes[of].Parent; of == a {
			return a != 0
		}
	}
	return false
}

// Children are the tasks under parent by rank; parent 0 is the top level.
func (t *Tree) Children(parent int64) []Node { return t.children[parent] }

// Hidden reports whether the task or an ancestor is deferred (task-52).
func (t *Tree) Hidden(id int64) bool {
	for ; id != 0; id = t.nodes[id].Parent {
		if t.nodes[id].Deferred {
			return true
		}
	}
	return false
}

// Ready is task-34: Startable with no owner, and not Hidden.
func (t *Tree) Ready(id int64) bool { return t.Startable(id, 0) && !t.Hidden(id) }

// Startable is Ready without the deferral terms: pending, owned by owner (0:
// unowned), not blocked and, when unowned, without an open subtask (task-35:
// an owner keeps seeing a task it has split). It is what the ready filter lists
// with include_deferred.
func (t *Tree) Startable(id, owner int64) bool {
	return !t.nodes[id].Blocked && t.startableUnblocked(id, owner)
}

func (t *Tree) startableUnblocked(id, owner int64) bool {
	n, ok := t.nodes[id]
	open := slices.ContainsFunc(t.children[id], func(c Node) bool {
		return c.Status != "completed" && c.Status != "rejected"
	})
	return ok && n.Status == "pending" && n.Owner == owner && (owner != 0 || !open)
}

// Flat is every task by priority, then tree order (task-35).
func (t *Tree) Flat() []int64 {
	ids := t.Order()
	slices.SortStableFunc(ids, func(a, b int64) int { return cmp.Compare(t.nodes[a].Priority, t.nodes[b].Priority) })
	return ids
}
