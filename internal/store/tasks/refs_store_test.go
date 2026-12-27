//go:build store

package tasks

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func counter(t *testing.T, env *storetest.Env, name string) int64 {
	t.Helper()
	v, err := counters.Value(t.Context(), env.DB.SQL(), env.DB.Dialect(), name)
	check(t, err)
	return v
}

func waits(targets ...int64) *[]messages.TaskRef {
	refs := []messages.TaskRef{}
	for _, id := range targets {
		refs = append(refs, messages.TaskRef{Type: "blocked_by", Target: id})
	}
	return &refs
}

func walkIt(t *testing.T, env *storetest.Env, list, task int64, refs *[]messages.TaskRef, blocks ...Link) (Walked, error) {
	t.Helper()
	return newStore(env).Walk(t.Context(), env.DB.SQL(), list, task, refs, blocks)
}

// walked makes an update as a handler does: the walk, then the write.
func walked(t *testing.T, env *storetest.Env, list, task int64, a Actor, p Patch) Item {
	t.Helper()
	w, err := walkIt(t, env, list, task, p.References, p.Blocks...)
	check(t, err)
	a.Walked = w
	got, err := patch(t, env, list, task, a, p)
	check(t, err)
	return got
}

// refCount counts the reference rows of every revision of the lists' tasks.
func refCount(t *testing.T, env *storetest.Env, lists ...int64) (n int64) {
	t.Helper()
	for _, list := range lists {
		n += ownerInt(t, env, "SELECT COUNT(*) FROM task_revision_refs WHERE task_id IN (SELECT id FROM tasks WHERE channel_id = "+ //nolint:gosec // dialect placeholder only
			env.DB.Dialect().Placeholder(1)+")", list)
	}
	return n
}

func TestRule_task_21_Cycle(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		one, two := fixture.NewCleanedTaskList(t, env, x), fixture.NewCleanedTaskList(t, env, x)
		a := actor(t, env, x)
		first := add(t, env, one, a, NewTask{Subject: "a"})
		second := add(t, env, two, a, NewTask{Subject: "b"})
		walked(t, env, one, first, a, Patch{References: waits(second)})

		_, byReference := walkIt(t, env, two, second, waits(first))
		var r *Refusal
		if !errors.As(byReference, &r) || *r != (Refusal{Member: "references", Word: CycleReason}) {
			t.Fatalf("Walk of a cycle = %v", byReference)
		}
		_, byBlocks := walkIt(t, env, one, first, nil, Link{second, two})
		_, self := walkIt(t, env, one, first, nil, Link{first, one})
		_, selfReference := walkIt(t, env, one, first, waits(first))
		for what, err := range map[string]error{"blocks": byBlocks, "blocks itself": self, "itself": selfReference} {
			if !reflect.DeepEqual(err, byReference) {
				t.Errorf("Walk, %s = %v", what, err)
			}
		}
		// Removing the edge in the same request leaves no cycle.
		walked(t, env, one, first, a, Patch{References: waits(), Blocks: []Link{{second, two}}})
		if _, err := walkIt(t, env, two, first, nil); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("Walk for a task of another list: %v", err)
		}

		// The write itself refuses, whatever it was walked with.
		if _, err := patch(t, env, one, first, a, Patch{References: waits(second)}); !reflect.DeepEqual(err, byReference) {
			t.Errorf("write of a cycle with a zero Walked = %v", err)
		}
		if _, err := patch(t, env, one, first, a, Patch{Blocks: []Link{{first, one}}}); !reflect.DeepEqual(err, byReference) {
			t.Errorf("write blocking itself = %v", err)
		}

		ok, err := newStore(env).Holds(t.Context(), env.DB.SQL(), []Link{{first, one}, {second, two}})
		check(t, err)
		not, err := newStore(env).Holds(t.Context(), env.DB.SQL(), []Link{{first, one}, {second, one}})
		check(t, err)
		if !ok || not {
			t.Errorf("Holds = %v, %v", ok, not)
		}
	})
}

// TestRule_task_22_Lists: blocks writes into its own list and another, one
// revision per target, by the acting identity (task-64).
func TestRule_task_22_Lists(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x, y := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		own, other := fixture.NewCleanedTaskList(t, env, x), fixture.NewCleanedTaskList(t, env, x)
		ax, ay := actor(t, env, x), actor(t, env, y)
		near := add(t, env, own, ax, NewTask{Subject: "near"})
		far := add(t, env, other, ax, NewTask{Subject: "far"})
		blocker := add(t, env, other, ax, NewTask{Subject: "blocker"})
		ay.Context = map[string]string{"host": "h", "empty": ""}

		blocks := []Link{{far, other}, {near, own}}
		w, err := walkIt(t, env, own, 0, waits(blocker), blocks...)
		check(t, err)
		ay.Walked = w
		made, err := create(t, env, own, ay, NewTask{Subject: "new", References: *waits(blocker), Blocks: blocks})
		check(t, err)

		written := func(list, task int64) Item {
			t.Helper()
			history, _, err := newStore(env).History(t.Context(), env.DB.SQL(), list, task, 0, 1)
			check(t, err)
			return history[0]
		}
		for i, l := range blocks {
			got := written(l.List, l.Task)
			if got.Revision != 2 || got.Seq != made.Seq+int64(i)+1 || got.UpdatedBy != y.ID || got.Status != "pending" ||
				!reflect.DeepEqual(got.Context, map[string]string{"host": "h"}) || !slices.Equal(got.References, *waits(made.TaskID)) {
				t.Errorf("target %d = %+v", i, got)
			}
		}

		// Task 13 of the defaults: only the target that lacks the reference.
		late := add(t, env, other, ax, NewTask{Subject: "late"})
		got := walked(t, env, own, made.TaskID, ax, Patch{Blocks: []Link{{far, other}, {late, other}}})
		if got.Revision != made.Revision || got.Seq != made.Seq || written(other, far).Revision != 2 || written(other, late).Revision != 2 {
			t.Errorf("blocks again = %+v", got)
		}

		chat := fixture.NewChannel(t, env, x)
		before, beforeOther := rows(t, env, own), rows(t, env, other)
		for what, l := range map[string]Link{
			"a task of another list": {near, other}, "an unknown task": {1<<53 - 1, other},
			"a chat channel": {far, chat}, "no channel": {far, 1<<53 - 1},
		} {
			if _, err := create(t, env, own, ax, NewTask{Subject: "s", Blocks: []Link{{late, other}, l}}); !errors.Is(err, ports.ErrNotFound) {
				t.Errorf("blocks %s: %v", what, err)
			}
		}
		if rows(t, env, own) != before || rows(t, env, other) != beforeOther {
			t.Error("a refused blocks entry wrote rows")
		}
	})
}

func TestRule_task_61_References(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		a := actor(t, env, x)
		first := add(t, env, list, a, NewTask{Subject: "1"})
		second := add(t, env, list, a, NewTask{Subject: "2"})
		task := add(t, env, list, a, NewTask{Subject: "t"})
		graph := func() int64 { return counter(t, env, counters.TaskGraph(0)) }
		relates := []messages.TaskRef{{Type: "relates_to", Target: first}}

		at := graph()
		got := walked(t, env, list, task, a, Patch{References: &relates})
		if got.Revision != 2 || !slices.Equal(got.References, relates) || graph() != at || got.Blocked {
			t.Fatalf("relates_to = %+v, task_graph moved %d", got, graph()-at)
		}
		got = walked(t, env, list, task, a, Patch{References: waits(first)})
		if got.Revision != 3 || !slices.Equal(got.References, *waits(first)) || graph() != at+1 || !got.Blocked || got.Ready {
			t.Fatalf("relates_to to blocked_by = %+v, task_graph moved %d", got, graph()-at)
		}
		w, err := walkIt(t, env, list, task, waits(first))
		check(t, err)
		if w == (Walked{}) {
			t.Error("a re-sent stored edge was not walked")
		}
		if got = walked(t, env, list, task, a, Patch{References: waits(first)}); got.Revision != 3 || graph() != at+1 {
			t.Errorf("an equal list = %+v, task_graph moved %d", got, graph()-at)
		}
		got = walked(t, env, list, task, a, Patch{References: waits(second)})
		if got.Revision != 4 || !slices.Equal(got.References, *waits(second)) || graph() != at+2 {
			t.Errorf("replaced = %+v", got)
		}
		got = walked(t, env, list, task, a, Patch{References: waits()})
		if got.Revision != 5 || got.References != nil || graph() != at+2 || got.Blocked || !got.Ready {
			t.Errorf("removed = %+v", got)
		}
	})
}

func TestRule_api_30_BlocksCharge(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		own, other := fixture.NewCleanedTaskList(t, env, x), fixture.NewCleanedTaskList(t, env, x)
		a := actor(t, env, x)
		near := add(t, env, own, a, NewTask{Subject: "near", Description: "0123456789"})
		far := add(t, env, other, a, NewTask{Subject: "far", Metadata: map[string]string{"k": "v"}})
		blocks := []Link{{near, own}, {far, other}}

		var charged []int64
		refusal := errors.New("over the budget")
		var answer = refusal
		a.Context = map[string]string{"host": "h"}
		a.Charge = func(n int64) error {
			charged = append(charged, n)
			return answer
		}
		before, beforeOther := rows(t, env, own), rows(t, env, other)
		n := NewTask{Subject: "s", Blocks: blocks}
		if _, err := create(t, env, own, a, n); err != refusal { //nolint:errorlint // returned as it is
			t.Fatalf("create over the budget: %v", err)
		}
		if len(charged) != 1 || rows(t, env, own) != before || rows(t, env, other) != beforeOther || refCount(t, env, own, other) != 0 {
			t.Fatalf("charged %v, rows %v and %v", charged, rows(t, env, own), rows(t, env, other))
		}

		charged, answer = nil, nil
		made, err := create(t, env, own, a, n)
		check(t, err)
		sum := ownerInt(t, env, "SELECT SUM(size_bytes) FROM messages WHERE seq >= "+env.DB.Dialect().Placeholder(1), made.Seq) //nolint:gosec // dialect placeholder only
		// Subject and context 6, near 19, far 10.
		if len(charged) != 1 || charged[0] != sum || sum != 35 {
			t.Errorf("charged %v, stored %d", charged, sum)
		}
	})
}

// TestRule_api_72_GraphRace: the first request walks, the second commits whole,
// then the first writes.
func TestRule_api_72_GraphRace(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		scope := fixture.NewScope(t, env, env.Unique("sc"))
		x, y := fixture.NewAgent(t, env, fixture.WithScope(scope)), fixture.NewAgent(t, env, fixture.WithScope(scope))
		own, other := fixture.NewCleanedTaskList(t, env, x), fixture.NewCleanedTaskList(t, env, x)
		ax, ay := actor(t, env, x), actor(t, env, y)
		var task [4]int64
		for i := range task {
			task[i] = add(t, env, own, ax, NewTask{Subject: "s"})
		}
		waiter := add(t, env, other, ax, NewTask{Subject: "w"})
		graph := func() int64 { return counter(t, env, counters.TaskGraph(scope)) }

		at := graph()
		w, err := walkIt(t, env, own, task[0], waits(task[1]))
		check(t, err)
		walked(t, env, own, task[2], ay, Patch{References: waits(task[3])})
		late := ax
		late.Walked = w
		_, err = patch(t, env, own, task[0], late, Patch{References: waits(task[1])})
		check(t, err)
		if graph() != at+2 {
			t.Fatalf("task_graph moved %d, want 2", graph()-at)
		}

		// The first is a create that waits for x and that waiter waits for; the
		// second makes x wait for waiter.
		blocked := add(t, env, own, ax, NewTask{Subject: "x"})
		n := NewTask{Subject: "new", References: *waits(blocked), Blocks: []Link{{waiter, other}}}
		late.Walked, err = walkIt(t, env, own, 0, &n.References, n.Blocks...)
		check(t, err)
		walked(t, env, own, blocked, ay, Patch{References: waits(waiter)})
		before, beforeOther, refs := rows(t, env, own), rows(t, env, other), refCount(t, env, own, other)
		at, order := graph(), counter(t, env, counters.CommitOrder)

		_, lost := create(t, env, own, late, n)
		_, byWalk := walkIt(t, env, own, 0, &n.References, n.Blocks...)
		var r *Refusal
		if !errors.As(lost, &r) || !reflect.DeepEqual(lost, byWalk) {
			t.Fatalf("the losing write = %v, Walk = %v", lost, byWalk)
		}
		if rows(t, env, own) != before || rows(t, env, other) != beforeOther || refCount(t, env, own, other) != refs ||
			graph() != at || counter(t, env, counters.CommitOrder) != order {
			t.Errorf("the losing write left rows %v and %v, task_graph %d, commit_order %d",
				rows(t, env, own), rows(t, env, other), graph()-at, counter(t, env, counters.CommitOrder)-order)
		}
	})
}

// TestRule_task_21_Scopes: no blocked_by edge joins two scopes, or a scope and
// a list outside every scope.
func TestRule_task_21_Scopes(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env, fixture.WithScope(fixture.NewScope(t, env, env.Unique("sc"))))
		y := fixture.NewAgent(t, env, fixture.WithScope(fixture.NewScope(t, env, env.Unique("sc"))))
		z := fixture.NewAgent(t, env)
		own, other := fixture.NewCleanedTaskList(t, env, x), fixture.NewCleanedTaskList(t, env, y)
		unscoped := fixture.NewCleanedTaskList(t, env, z)
		ax := actor(t, env, x)
		mine := add(t, env, own, ax, NewTask{Subject: "mine"})
		theirs := add(t, env, other, actor(t, env, y), NewTask{Subject: "theirs"})
		open := add(t, env, unscoped, actor(t, env, z), NewTask{Subject: "open"})

		want := &Refusal{Member: "references", Word: ScopeReason}
		_, byReference := walkIt(t, env, own, mine, waits(theirs))
		_, byBlocks := walkIt(t, env, own, 0, nil, Link{open, unscoped})
		_, fromUnscoped := walkIt(t, env, unscoped, open, waits(theirs))
		for what, err := range map[string]error{"references": byReference, "blocks": byBlocks, "from unscoped": fromUnscoped} {
			if !reflect.DeepEqual(err, error(want)) {
				t.Errorf("Walk, %s = %v", what, err)
			}
		}
		relates := []messages.TaskRef{{Type: "relates_to", Target: theirs}}
		if _, err := walkIt(t, env, own, mine, &relates); err != nil {
			t.Errorf("relates_to across scopes: %v", err)
		}

		before, beforeOther, refs := rows(t, env, own), rows(t, env, other), refCount(t, env, own, other)
		if _, err := patch(t, env, own, mine, ax, Patch{References: waits(theirs)}); !reflect.DeepEqual(err, error(want)) {
			t.Errorf("write with a zero Walked = %v", err)
		}
		if rows(t, env, own) != before || rows(t, env, other) != beforeOther || refCount(t, env, own, other) != refs {
			t.Error("a refused write left rows")
		}
	})
}

// TestRule_api_72_ScopesDoNotWait: while one scope's counter is held, a
// blocked_by edge is added in another.
func TestRule_api_72_ScopesDoNotWait(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		var scope, list, first, second [2]int64
		var a [2]Actor
		for i := range scope {
			scope[i] = fixture.NewScope(t, env, env.Unique("sc"))
			x := fixture.NewAgent(t, env, fixture.WithScope(scope[i]))
			list[i], a[i] = fixture.NewCleanedTaskList(t, env, x), actor(t, env, x)
			first[i] = add(t, env, list[i], a[i], NewTask{Subject: "1"})
			second[i] = add(t, env, list[i], a[i], NewTask{Subject: "2"})
		}

		tx, err := env.DB.SQL().BeginTx(context.WithoutCancel(t.Context()), nil)
		check(t, err)
		t.Cleanup(func() { _ = tx.Rollback() })
		_, err = counters.Bump(t.Context(), tx, env.DB.Dialect(), counters.TaskGraph(scope[0]), store.LockWait)
		check(t, err)

		at := counter(t, env, counters.TaskGraph(scope[1]))
		walked(t, env, list[1], first[1], a[1], Patch{References: waits(second[1])})
		if n := counter(t, env, counters.TaskGraph(scope[1])) - at; n != 1 {
			t.Errorf("the second scope's counter moved %d, want 1", n)
		}
	})
}

func TestWrite_Shown(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		own, open, shut := fixture.NewCleanedTaskList(t, env, x), fixture.NewCleanedTaskList(t, env, x), fixture.NewCleanedTaskList(t, env, x)
		a := actor(t, env, x)
		a.Readable = map[int64]bool{own: true, open: true}
		seen := add(t, env, open, a, NewTask{Subject: "seen"})
		hidden := add(t, env, shut, a, NewTask{Subject: "hidden"})
		waiting := add(t, env, open, a, NewTask{Subject: "waiting"})
		unseen := add(t, env, shut, a, NewTask{Subject: "unseen"})

		refs := *waits(seen, hidden)
		got, err := create(t, env, own, a, NewTask{Subject: "t", References: refs, Blocks: []Link{{waiting, open}, {unseen, shut}}})
		check(t, err)
		want := []Ref{{Type: "blocked_by", Task: seen, List: open, Subject: "seen", Status: "pending"}, {Type: "blocked_by", Task: hidden}}
		if !got.Blocked || got.Ready || !slices.Equal(got.Refs, want) || !slices.Equal(got.OpenBlockers, []Link{{seen, open}}) ||
			!slices.Equal(got.Blocks, []Link{{waiting, open}}) || got.Seq == 0 || got.UpdatedBy != x.ID {
			t.Fatalf("create = %+v", got)
		}
		_, err = claimIt(t.Context(), env, own, got.TaskID, a, nil)
		var r *Refusal
		if !errors.As(err, &r) || *r != (Refusal{Word: "blocked"}) {
			t.Errorf("claim of a blocked task: %v", err)
		}
		same, err := patch(t, env, own, got.TaskID, a, Patch{})
		check(t, err)
		if !same.Blocked || !slices.Equal(same.Refs, want) || !slices.Equal(same.Blocks, got.Blocks) {
			t.Errorf("no change = %+v", same)
		}

	})
}
