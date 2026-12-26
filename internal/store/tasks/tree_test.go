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

func TestTree_Ready(t *testing.T) {
	for _, c := range []struct {
		name  string
		node  Node
		child string // status of a child, "" for none
		want  bool
	}{
		{"leaf", Node{Status: "pending"}, "", true},
		{"not pending", Node{Status: "completed"}, "", false},
		{"owned", Node{Status: "pending", Owner: 9}, "", false},
		{"pending child", Node{Status: "pending"}, "pending", false},
		{"child in progress", Node{Status: "pending"}, "in_progress", false},
		{"completed child", Node{Status: "pending"}, "completed", true},
		{"rejected child", Node{Status: "pending"}, "rejected", true},
	} {
		c.node.ID = 1
		nodes := []Node{c.node}
		if c.child != "" {
			nodes = append(nodes, Node{ID: 2, Parent: 1, Status: c.child})
		}
		if got := NewTree(nodes).Ready(1); got != c.want {
			t.Errorf("%s: Ready = %v, want %v", c.name, got, c.want)
		}
	}
}
