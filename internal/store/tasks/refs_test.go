package tasks

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
)

// graph is an in-memory blocked_by graph. It records the ids of each read.
type graph struct {
	next  map[int64][]int64
	calls [][]int64
}

func (g *graph) read(_ context.Context, ids []int64) (map[int64][]int64, error) {
	g.calls = append(g.calls, slices.Clone(ids))
	out := map[int64][]int64{}
	for _, id := range ids {
		if to := g.next[id]; to != nil {
			out[id] = to
		}
	}
	return out, nil
}

// chain is n edges in a line from task 1.
func chain(n int) *graph {
	g := &graph{next: map[int64][]int64{}}
	for i := range int64(n) {
		g.next[i+1] = []int64{i + 2}
	}
	return g
}

// fan is 10000 edges: task 1 to 5000 tasks, each of them to task 2.
func fan() *graph {
	g := &graph{next: map[int64][]int64{}}
	for id := range int64(5000) {
		g.next[1] = append(g.next[1], id+10)
		g.next[id+10] = []int64{2}
	}
	return g
}

func TestRule_task_21_WalkBounds(t *testing.T) {
	over := fan()
	over.next[2] = []int64{1} // edge 10001, to a task already visited
	want := invalid("references", CycleReason)
	for _, c := range []struct {
		name    string
		g       *graph
		starts  []int64
		closes  map[int64]bool
		refused bool
	}{
		{"chain at the bound", chain(1000), []int64{1}, nil, false},
		{"chain over the bound", chain(1001), []int64{1}, nil, true},
		{"budget used up", fan(), []int64{1}, nil, false},
		{"budget exceeded", over, []int64{1}, nil, true},
		{"cycle", chain(3), []int64{1}, map[int64]bool{4: true}, true},
		{"start closes", chain(3), []int64{1}, map[int64]bool{1: true}, true},
		{"no starts", chain(3), nil, nil, false},
	} {
		err := walk(t.Context(), c.g.read, c.starts, c.closes)
		var r *Refusal
		switch {
		case !c.refused && err != nil:
			t.Errorf("%s: walk = %v, want nil", c.name, err)
		case c.refused && (!errors.As(err, &r) || r.Member != "references" || !reflect.DeepEqual(err, want)):
			t.Errorf("%s: walk = %#v, want %#v", c.name, err, want)
		}
		if (c.name == "start closes" || c.name == "no starts") && len(c.g.calls) != 0 {
			t.Errorf("%s: read %v", c.name, c.g.calls)
		}
	}

	diamond := &graph{next: map[int64][]int64{1: {2, 3}, 2: {4}, 3: {4}, 4: {5}}}
	if err := walk(t.Context(), diamond.read, []int64{1, 1}, nil); err != nil {
		t.Fatal(err)
	}
	read := slices.Concat(diamond.calls...)
	slices.Sort(read)
	if !slices.Equal(read, []int64{1, 2, 3, 4, 5}) {
		t.Errorf("diamond read %v, want each task once", read)
	}
}

func TestWalk_Groups(t *testing.T) {
	g := &graph{next: map[int64][]int64{}}
	for id := range int64(2500) {
		g.next[1] = append(g.next[1], id+2)
	}
	if err := walk(t.Context(), g.read, []int64{1}, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range g.calls {
		if len(c) > 1000 {
			t.Errorf("one read of %d ids", len(c))
		}
	}
	if read := slices.Concat(g.calls...); len(read) != 2501 {
		t.Errorf("read %d tasks, want 2501", len(read))
	}
}
