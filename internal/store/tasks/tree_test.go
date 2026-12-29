package tasks

import (
	"slices"
	"testing"
)

func TestTree_Order(t *testing.T) {
	tr := NewTree([]Node{
		{ID: 1, Rank: "b"},
		{ID: 2, Rank: "a"},
		{ID: 3, Parent: 1, Rank: "b"},
		{ID: 4, Parent: 1, Rank: "a"},
		{ID: 6, Parent: 4, Rank: "a"},
		{ID: 5, Parent: 4, Rank: "a"}, // same rank as 6: the id decides
		{ID: 7, Rank: "Z"},            // byte order: uppercase before lowercase
	})
	if got, want := tr.Order(), []int64{7, 2, 1, 4, 5, 6, 3}; !slices.Equal(got, want) {
		t.Errorf("Order() = %v, want %v", got, want)
	}
	for id, want := range map[int64]int{1: 1, 4: 2, 5: 3} {
		if got := tr.Depth(id); got != want {
			t.Errorf("Depth(%d) = %d, want %d", id, got, want)
		}
	}
	for id, want := range map[int64]int{1: 3, 4: 2, 5: 1} {
		if got := tr.Height(id); got != want {
			t.Errorf("Height(%d) = %d, want %d", id, got, want)
		}
	}
	if !tr.IsAncestor(1, 5) || tr.IsAncestor(5, 1) || tr.IsAncestor(2, 5) || tr.IsAncestor(1, 1) {
		t.Error("IsAncestor")
	}
	if c := tr.Children(1); len(c) != 2 || c[0].ID != 4 || c[1].ID != 3 {
		t.Errorf("Children(1) = %v", c)
	}
	if n, ok := tr.Node(3); !ok || n.Parent != 1 {
		t.Errorf("Node(3) = %v, %v", n, ok)
	}
	if _, ok := tr.Node(99); ok {
		t.Error("Node(99) found")
	}
}

func TestRule_task_34_Startable(t *testing.T) {
	for _, c := range []struct {
		name  string
		node  Node
		child string // status of a child, "" for none
		owner int64  // of the owner form, 0 for none
		want  bool
	}{
		{"leaf", Node{Status: "pending"}, "", 0, true},
		{"not pending", Node{Status: "completed"}, "", 0, false},
		{"owned", Node{Status: "pending", Owner: 9}, "", 0, false},
		{"blocked", Node{Status: "pending", Blocked: true}, "", 0, false},
		{"pending child", Node{Status: "pending"}, "pending", 0, false},
		{"child in progress", Node{Status: "pending"}, "in_progress", 0, false},
		{"completed child", Node{Status: "pending"}, "completed", 0, true},
		{"rejected child", Node{Status: "pending"}, "rejected", 0, true},
		{"the owner's", Node{Status: "pending", Owner: 9}, "", 9, true},
		{"the owner's with a pending child", Node{Status: "pending", Owner: 9}, "pending", 9, true},
		{"the owner's, blocked", Node{Status: "pending", Owner: 9, Blocked: true}, "", 9, false},
		{"unowned, owner form", Node{Status: "pending"}, "", 9, false},
		{"another owner's", Node{Status: "pending", Owner: 8}, "", 9, false},
	} {
		c.node.ID = 1
		nodes := []Node{c.node}
		if c.child != "" {
			nodes = append(nodes, Node{ID: 2, Parent: 1, Status: c.child})
		}
		if got := NewTree(nodes).Startable(1, c.owner); got != c.want {
			t.Errorf("%s: Startable = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestTree_Flat(t *testing.T) {
	tr := NewTree([]Node{
		{ID: 1, Rank: "a", Priority: 5}, // none
		{ID: 2, Rank: "b", Priority: 4},
		{ID: 3, Rank: "c", Priority: 0},
		{ID: 4, Parent: 1, Rank: "a", Priority: 0}, // before 3 in tree order
		{ID: 5, Rank: "d", Priority: 4},
	})
	if got, want := tr.Flat(), []int64{4, 3, 2, 5, 1}; !slices.Equal(got, want) {
		t.Errorf("Flat() = %v, want %v", got, want)
	}
}

func TestRule_task_52_Hidden(t *testing.T) {
	tr := NewTree([]Node{
		{ID: 1, Rank: "a", Status: "pending", Deferred: true},
		{ID: 2, Parent: 1, Rank: "a", Status: "pending"},
		{ID: 3, Parent: 2, Rank: "a", Status: "pending"},
		{ID: 4, Rank: "b", Status: "pending"},
		{ID: 5, Rank: "c", Status: "pending", Deferred: true},
	})
	for id, want := range map[int64]bool{1: true, 2: true, 3: true, 4: false, 5: true} {
		if got := tr.Hidden(id); got != want {
			t.Errorf("Hidden(%d) = %v", id, got)
		}
	}
	// 3, 4 and 5 have no subtask: only deferral (ancestor on 3, own on 5) keeps them from being ready.
	if tr.Ready(3) || !tr.Startable(3, 0) || !tr.Ready(4) || tr.Ready(5) || !tr.Startable(5, 0) {
		t.Errorf("Ready(3)=%v Startable(3)=%v Ready(4)=%v Ready(5)=%v Startable(5)=%v",
			tr.Ready(3), tr.Startable(3, 0), tr.Ready(4), tr.Ready(5), tr.Startable(5, 0))
	}
}
