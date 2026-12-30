//go:build store

package tasks

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// add creates a task or comment and returns its id.
func add(t *testing.T, env *storetest.Env, list int64, a Actor, n NewTask) int64 {
	t.Helper()
	it, err := create(t, env, list, a, n)
	check(t, err)
	return it.TaskID
}

// listed drops the count of the tasks a listing left out.
func listed(items []Item, next int64, _ int, err error) ([]Item, int64, error) {
	return items, next, err
}

// pages reads a listing to its end.
func pages(t *testing.T, page func(context.Context, int64) ([]Item, int64, error)) (out [][]Item) {
	t.Helper()
	for at := int64(0); ; {
		items, next, err := page(t.Context(), at)
		check(t, err)
		out = append(out, items)
		if next == 0 {
			return out
		}
		if len(out) > 50 {
			t.Fatal("paging did not end")
		}
		at = next
	}
}

func ids(items []Item) (out []int64) {
	for _, it := range items {
		out = append(out, it.TaskID)
	}
	return out
}

func TestRule_task_32(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		a, s := actor(t, env, x), newStore(env)
		first := add(t, env, list, a, NewTask{Subject: "1"})
		second := add(t, env, list, a, NewTask{Subject: "2"})
		child := add(t, env, list, a, NewTask{Subject: "1.1", Parent: &first})
		leaf := add(t, env, list, a, NewTask{Subject: "1.1.1", Parent: &child})
		sibling := add(t, env, list, a, NewTask{Subject: "1.2", Parent: &first})

		var got []int64
		var depths []int
		for _, page := range pages(t, func(ctx context.Context, after int64) ([]Item, int64, error) {
			return listed(s.List(ctx, env.DB.SQL(), list, Filter{}, after, 2))
		}) {
			if len(page) > 2 {
				t.Fatalf("page of %d items, limit 2", len(page))
			}
			for _, it := range page {
				got, depths = append(got, it.TaskID), append(depths, it.Depth)
			}
		}
		if want := []int64{first, child, leaf, sibling, second}; !slices.Equal(got, want) || !slices.Equal(depths, []int{1, 2, 3, 2, 1}) {
			t.Fatalf("list = %v depths %v, want %v", got, depths, want)
		}

		for task, want := range map[int64]bool{leaf: true, child: false} {
			it, err := s.Get(t.Context(), env.DB.SQL(), list, task)
			check(t, err)
			if !it.Derived || it.Ready != want {
				t.Errorf("Get(%d) = %+v, want Ready %v", task, it, want)
			}
		}
	})
}

func TestRule_task_41_42(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list, other := fixture.NewCleanedTaskList(t, env, x), fixture.NewCleanedTaskList(t, env, x)
		a, s, q := actor(t, env, x), newStore(env), env.DB.SQL()
		task := add(t, env, list, a, NewTask{Subject: "t"})
		elsewhere := add(t, env, other, a, NewTask{Subject: "o"})
		var made []int64
		for i := range 5 {
			made = append(made, add(t, env, list, a, NewTask{Subject: strconv.Itoa(i), Comment: true, Parent: &task}))
		}

		got, err := s.Get(t.Context(), q, list, task)
		check(t, err)
		all10, next, _, err := s.List(t.Context(), q, list, Filter{}, 0, 10)
		check(t, err)
		if !got.Ready || got.CommentCount != 5 || next != 0 || len(all10) != 1 || all10[0].TaskID != task || all10[0].CommentCount != 5 {
			t.Fatalf("Get = %+v, List = %+v, next %d", got, all10, next)
		}
		one, err := s.Get(t.Context(), q, list, made[0])
		check(t, err)
		if !one.Comment || !one.Derived || one.Depth != 0 || one.Ready {
			t.Errorf("Get(comment) = %+v", one)
		}

		read := pages(t, func(ctx context.Context, after int64) ([]Item, int64, error) {
			return s.Comments(ctx, q, list, task, after, 2)
		})
		var all []int64
		for _, page := range read {
			all = append(all, ids(page)...)
		}
		if len(read) != 3 || !slices.Equal(all, made) {
			t.Fatalf("comments in %d pages: %v, want %v", len(read), all, made)
		}

		for what, id := range map[string]int64{"a comment": made[0], "another list's task": elsewhere, "no task": 1<<53 - 1} {
			if _, _, err := s.Comments(t.Context(), q, list, id, 0, 2); !errors.Is(err, ports.ErrNotFound) {
				t.Errorf("Comments of %s: %v, want ErrNotFound", what, err)
			}
		}
		if _, _, err := s.Comments(t.Context(), q, list, task, elsewhere, 2); !errors.Is(err, cursor.ErrInvalid) {
			t.Errorf("Comments after another list's task: %v, want ErrInvalid", err)
		}
		if _, err := s.Get(t.Context(), q, list, elsewhere); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("Get of another list's task: %v, want ErrNotFound", err)
		}
		if _, _, err := s.History(t.Context(), q, list, elsewhere, 0, 2); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("History of another list's task: %v, want ErrNotFound", err)
		}
	})
}

func TestRule_task_63(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x, y := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		ax, ay, s, q := actor(t, env, x), actor(t, env, y), newStore(env), env.DB.SQL()
		ax.Context, ay.Context = map[string]string{"by": "x"}, map[string]string{"by": "y"}
		first, err := create(t, env, list, ax, NewTask{Subject: "one"})
		check(t, err)
		written := []messages.TaskRevision{first.TaskRevision}
		for i, a := range []Actor{ay, ax} {
			subject := strconv.Itoa(i + 2)
			it, err := patch(t, env, list, first.TaskID, a, Patch{Subject: &subject})
			check(t, err)
			written = append(written, it.TaskRevision)
		}
		slices.Reverse(written)

		var got []messages.TaskRevision
		for _, page := range pages(t, func(ctx context.Context, before int64) ([]Item, int64, error) {
			return s.History(ctx, q, list, first.TaskID, before, 2)
		}) {
			for _, it := range page {
				if it.Derived {
					t.Errorf("history revision %d is Derived", it.Revision)
				}
				got = append(got, it.TaskRevision)
			}
		}
		if !reflect.DeepEqual(got, written) {
			t.Fatalf("history = %+v, want %+v", got, written)
		}
		if _, _, err := s.History(t.Context(), q, list, first.TaskID, 4, 2); !errors.Is(err, cursor.ErrInvalid) {
			t.Errorf("before a revision the task has not: %v, want ErrInvalid", err)
		}

		for revision, derived := range map[int64]bool{1: false, 3: true} {
			it, ok, err := s.Revision(t.Context(), q, list, first.TaskID, revision)
			check(t, err)
			if !ok || it.Derived != derived || it.Revision != revision {
				t.Errorf("Revision(%d) = %+v, %v; want Derived %v", revision, it, ok, derived)
			}
		}
		for what, key := range map[string][2]int64{"revision": {first.TaskID, 4}, "task": {1<<53 - 1, 1}} {
			if _, ok, err := s.Revision(t.Context(), q, list, key[0], key[1]); ok || err != nil {
				t.Errorf("Revision of a missing %s: %v, %v; want false, nil", what, ok, err)
			}
		}
	})
}

func TestRule_task_65(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list, other := fixture.NewCleanedTaskList(t, env, x), fixture.NewCleanedTaskList(t, env, x)
		a, s, q := actor(t, env, x), newStore(env), env.DB.SQL()
		long := strings.Repeat("d", 65536)
		var task int64
		for i := range 20 {
			id := add(t, env, list, a, NewTask{Subject: "s", Description: long})
			if i == 0 {
				task = id
			}
		}
		for range 20 {
			add(t, env, list, a, NewTask{Subject: "s", Description: long, Comment: true, Parent: &task})
		}
		for i := range 19 { // 20 revisions with the create
			description := long[1:] + string(rune('A'+i))
			_, err := patch(t, env, list, task, a, Patch{Description: &description})
			check(t, err)
		}

		for what, page := range map[string]func(context.Context, int64) ([]Item, int64, error){
			"List": func(ctx context.Context, at int64) ([]Item, int64, error) {
				return listed(s.List(ctx, q, list, Filter{}, at, 200))
			},
			"Comments": func(ctx context.Context, at int64) ([]Item, int64, error) {
				return s.Comments(ctx, q, list, task, at, 200)
			},
			"History": func(ctx context.Context, at int64) ([]Item, int64, error) {
				return s.History(ctx, q, list, task, at, 200)
			},
		} {
			// Every item is 65537 bytes: 15 fit in 1 MiB and 16 do not.
			read := pages(t, page)
			if len(read) != 2 || len(read[0]) != 15 || len(read[1]) != 5 {
				t.Errorf("%s: pages %d, first %d; want 15 then 5", what, len(read), len(read[0]))
				continue
			}
			size := 0
			for _, it := range read[0] {
				size += len(it.Subject) + len(it.Description)
			}
			if size > messages.MaxPageBytes || size+65537 <= messages.MaxPageBytes {
				t.Errorf("%s: first page of %d bytes", what, size)
			}
		}

		elsewhere := add(t, env, other, a, NewTask{Subject: "o"})
		for what, after := range map[string]int64{"another list's task": elsewhere, "no task": 1<<53 - 1} {
			if _, _, _, err := s.List(t.Context(), q, list, Filter{}, after, 2); !errors.Is(err, cursor.ErrInvalid) {
				t.Errorf("List after %s: %v, want ErrInvalid", what, err)
			}
		}
	})
}

// TestList_CursorTaskMoved: a cursor whose task moved under another parent
// continues after the task's new position.
func TestList_CursorTaskMoved(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		a, s, q := actor(t, env, x), newStore(env), env.DB.SQL()
		var made []int64
		for i := range 4 {
			made = append(made, add(t, env, list, a, NewTask{Subject: strconv.Itoa(i)}))
		}
		page, next, _, err := s.List(t.Context(), q, list, Filter{}, 0, 2)
		check(t, err)
		if !slices.Equal(ids(page), made[:2]) || next != made[1] {
			t.Fatalf("first page %v, next %d", ids(page), next)
		}
		_, err = patch(t, env, list, made[1], a, Patch{Parent: &made[2]})
		check(t, err)
		page, next, _, err = s.List(t.Context(), q, list, Filter{}, next, 2)
		check(t, err)
		if !slices.Equal(ids(page), made[3:]) || next != 0 {
			t.Fatalf("next page %v, next %d; want %v", ids(page), next, made[3:])
		}
	})
}

// refer appends references to task's current revision with owner SQL, so that a
// read or a reclaim is tested without a write.
func refer(t *testing.T, env *storetest.Env, task int64, typ string, targets ...int64) {
	t.Helper()
	revision := head(t, env, task).Revision
	p := env.DB.Dialect().Placeholder
	n := ownerInt(t, env, "SELECT COUNT(*) FROM task_revision_refs WHERE task_id = "+p(1)+" AND revision = "+p(2), task, revision)
	for i, target := range targets {
		ownerExec(t, env, "INSERT INTO task_revision_refs (task_id, revision, ordinal, ref_type, target_id) VALUES ("+ //nolint:gosec // dialect placeholders only
			p(1)+", "+p(2)+", "+p(3)+", "+p(4)+", "+p(5)+")", task, revision, n+int64(i)+1, typ, target)
	}
}

func one(t *testing.T, env *storetest.Env, list, task int64) Item {
	t.Helper()
	it, err := newStore(env).Get(t.Context(), env.DB.SQL(), list, task)
	check(t, err)
	return it
}

func setStatus(t *testing.T, env *storetest.Env, list, task int64, a Actor, status string) {
	t.Helper()
	_, err := patch(t, env, list, task, a, Patch{Status: &status})
	check(t, err)
}

func TestRule_task_33(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list, other := fixture.NewCleanedTaskList(t, env, x), fixture.NewCleanedTaskList(t, env, x)
		a := actor(t, env, x)
		task := add(t, env, list, a, NewTask{Subject: "t"})
		target := add(t, env, list, a, NewTask{Subject: "target"})
		comment := add(t, env, list, a, NewTask{Subject: "c", Comment: true, Parent: &target})
		far := add(t, env, other, a, NewTask{Subject: "far"})
		farDone := add(t, env, other, a, NewTask{Subject: "far done"})
		setStatus(t, env, other, farDone, a, "completed")
		blocked := func(id int64, want bool, when string) {
			t.Helper()
			if it := one(t, env, list, id); it.Blocked != want || it.Ready == want {
				t.Errorf("%s: blocked %v ready %v, want blocked %v", when, it.Blocked, it.Ready, want)
			}
		}

		blocked(task, false, "no reference")
		refer(t, env, task, "relates_to", target)
		refer(t, env, task, "blocked_by", comment, farDone)
		blocked(task, false, "relates_to, a comment and a closed task of another list")
		refer(t, env, task, "blocked_by", target)
		blocked(task, true, "a pending target")
		_, err := claimIt(t.Context(), env, list, target, a, nil)
		check(t, err)
		blocked(task, true, "an in_progress target")
		for _, status := range []string{"completed", "rejected"} {
			setStatus(t, env, list, target, a, status)
			blocked(task, false, status+" target")
			setStatus(t, env, list, target, a, "pending")
			blocked(task, true, "reopened target")
		}

		distant := add(t, env, list, a, NewTask{Subject: "d"})
		refer(t, env, distant, "blocked_by", far)
		blocked(distant, true, "an open target of another list")
	})
}

func TestRule_task_23_Show(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		own, open, shut := fixture.NewCleanedTaskList(t, env, x), fixture.NewCleanedTaskList(t, env, x), fixture.NewCleanedTaskList(t, env, x)
		a, s, q := actor(t, env, x), newStore(env), env.DB.SQL()
		task := add(t, env, own, a, NewTask{Subject: "t"})
		note := add(t, env, own, a, NewTask{Subject: "note", Comment: true, Parent: &task})
		seen := add(t, env, open, a, NewTask{Subject: "seen"})
		hidden := add(t, env, shut, a, NewTask{Subject: "hidden"})
		namer := add(t, env, open, a, NewTask{Subject: "namer"})
		unseen := add(t, env, shut, a, NewTask{Subject: "unseen"})
		refer(t, env, task, "blocked_by", seen, hidden)
		refer(t, env, task, "relates_to", note)
		refer(t, env, namer, "blocked_by", task)
		refer(t, env, unseen, "blocked_by", task)

		cur := one(t, env, own, task)
		history, _, err := s.History(t.Context(), q, own, task, 0, 1)
		check(t, err)
		show := func(readable map[int64]bool) []Item {
			t.Helper()
			items := []Item{cur, history[0]}
			check(t, s.Show(t.Context(), q, items, readable))
			return items
		}
		got := show(map[int64]bool{own: true, open: true, shut: false})
		refs := []Ref{
			{Type: "blocked_by", Task: seen, List: open, Subject: "seen", Status: "pending"},
			{Type: "blocked_by", Task: hidden},
			{Type: "relates_to", Task: note, List: own, Subject: "note"},
		}
		if !got[0].Blocked || !slices.Equal(got[0].Refs, refs) ||
			!slices.Equal(got[0].OpenBlockers, []Link{{seen, open}}) || !slices.Equal(got[0].Blocks, []Link{{namer, open}}) {
			t.Errorf("Show = %+v", got[0])
		}
		if !slices.Equal(got[1].Refs, refs) || got[1].OpenBlockers != nil || got[1].Blocks != nil {
			t.Errorf("Show of history = %+v", got[1])
		}
		if unlisted := show(map[int64]bool{own: true, open: true}); !reflect.DeepEqual(unlisted, got) {
			t.Errorf("an undecided list is shown as %+v, want %+v", unlisted, got)
		}

		shown, naming, err := s.Lists(t.Context(), q, own, []int64{task}, nil)
		check(t, err)
		if !slices.Equal(shown, []int64{own, open, shut}) || !slices.Equal(naming, []int64{open, shut}) {
			t.Errorf("Lists = %v, %v", shown, naming)
		}
		shown, naming, err = s.Lists(t.Context(), q, own, nil, []int64{hidden, 1<<53 - 1})
		check(t, err)
		if !slices.Equal(shown, []int64{shut}) || naming != nil {
			t.Errorf("Lists of targets = %v, %v", shown, naming)
		}
		shown, naming, err = s.Lists(t.Context(), q, open, []int64{task, 1<<53 - 1}, nil)
		check(t, err)
		if shown != nil || naming != nil {
			t.Errorf("Lists of another list's task = %v, %v", shown, naming)
		}
	})
}

// TestShow_ManyTargets: more ids than one IN list takes.
func TestShow_ManyTargets(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		a, s, q := actor(t, env, x), newStore(env), env.DB.SQL()
		var made, targets []int64
		next := int64(1 << 40)
		for range 40 {
			id := add(t, env, list, a, NewTask{Subject: "s"})
			made = append(made, id)
			refs := make([]int64, 32)
			for i := range refs {
				next++
				refs[i] = next
			}
			refer(t, env, id, "relates_to", refs...)
			targets = append(targets, refs...)
		}
		items, _, _, err := s.List(t.Context(), q, list, Filter{}, 0, 200)
		check(t, err)
		check(t, s.Show(t.Context(), q, items, map[int64]bool{list: true}))
		if len(items) != 40 || len(items[39].Refs) != 32 {
			t.Fatalf("%d items, the last with %d refs", len(items), len(items[len(items)-1].Refs))
		}
		_, _, err = s.Lists(t.Context(), q, list, made, targets)
		check(t, err)
	})
}

func TestRule_task_35(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x, idle := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		a, s, q := actor(t, env, x), newStore(env), env.DB.SQL()
		task := func(subject string, priority int, parent *int64) int64 {
			t.Helper()
			n := NewTask{Subject: subject, Parent: parent}
			if priority >= 0 {
				n.Priority = &priority
			}
			return add(t, env, list, a, n)
		}
		last := task("no priority", -1, nil)
		two := task("2", 2, nil)
		parent := task("parent", 0, nil)
		sub := task("sub", 4, &parent)
		blocked := task("blocked", 1, nil)
		zero := task("0", 0, nil)
		mine := task("mine", -1, nil)
		stuck := task("mine, blocked", 0, nil)
		refer(t, env, blocked, "blocked_by", last)
		refer(t, env, stuck, "blocked_by", last)
		// An open subtask keeps a task out only of the unowned form.
		refer(t, env, task("under mine", -1, &mine), "blocked_by", last)
		for _, id := range []int64{mine, stuck} {
			_, err := patch(t, env, list, id, a, Patch{Owner: &x.ID})
			check(t, err)
		}

		read := func(owner int64) (out [][]int64) {
			t.Helper()
			for _, page := range pages(t, func(ctx context.Context, after int64) ([]Item, int64, error) {
				return listed(s.List(ctx, q, list, Filter{Ready: true, Owner: owner}, after, 2))
			}) {
				out = append(out, ids(page))
			}
			return out
		}
		want := [][]int64{{zero, two}, {sub, last}}
		if got := read(0); !reflect.DeepEqual(got, want) {
			t.Errorf("ready = %v, want %v", got, want)
		}
		if got := read(x.ID); !reflect.DeepEqual(got, [][]int64{{mine}}) {
			t.Errorf("ready of the owner = %v, want %d", got, mine)
		}
		if got := read(idle.ID); !reflect.DeepEqual(got, [][]int64{nil}) {
			t.Errorf("ready of an owner of nothing = %v", got)
		}
	})
}

// TestList_ReadyCursorClaimed: a ready cursor whose task is no longer ready
// continues after the task's position.
func TestList_ReadyCursorClaimed(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		a, s, q := actor(t, env, x), newStore(env), env.DB.SQL()
		first, second := add(t, env, list, a, NewTask{Subject: "1"}), add(t, env, list, a, NewTask{Subject: "2"})
		page, next, _, err := s.List(t.Context(), q, list, Filter{Ready: true}, 0, 1)
		check(t, err)
		if !slices.Equal(ids(page), []int64{first}) || next != first {
			t.Fatalf("first page %v, next %d", ids(page), next)
		}
		_, err = claimIt(t.Context(), env, list, first, a, nil)
		check(t, err)
		page, next, _, err = s.List(t.Context(), q, list, Filter{Ready: true}, next, 1)
		check(t, err)
		if !slices.Equal(ids(page), []int64{second}) || next != 0 {
			t.Fatalf("next page %v, next %d; want %d", ids(page), next, second)
		}
	})
}

func TestRule_task_52_List(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		a, s, q := actor(t, env, x), newStore(env), env.DB.SQL()
		made := func(n NewTask) int64 {
			t.Helper()
			n.Subject = "s"
			return add(t, env, list, a, n)
		}
		top := made(NewTask{})
		child := made(NewTask{Parent: &top})
		leaf := made(NewTask{Parent: &child})
		mine := made(NewTask{Parent: &top, Owner: &x.ID})
		under := made(NewTask{Parent: &mine})
		open := made(NewTask{})
		held := made(NewTask{Owner: &x.ID})
		last := made(NewTask{})
		_, err := deferIt(t, env, list, top, a, Deferral{Indefinite: true})
		check(t, err)

		// read pages the listing and checks that every page counts the same.
		read := func(f Filter, leftOut int) (got []int64) {
			t.Helper()
			for _, page := range pages(t, func(ctx context.Context, after int64) ([]Item, int64, error) {
				items, next, n, err := s.List(ctx, q, list, f, after, 1)
				if n != leftOut {
					t.Errorf("%+v after %d: %d left out, want %d", f, after, n, leftOut)
				}
				return items, next, err
			}) {
				got = append(got, ids(page)...)
			}
			return got
		}
		for _, c := range []struct {
			f       Filter
			leftOut int
			want    []int64
		}{
			{Filter{}, 5, []int64{open, held, last}},
			{Filter{Deferred: true}, 0, []int64{top, child, leaf, mine, under, open, held, last}},
			// top, child and mine have open subtasks: the unowned form does not count them.
			{Filter{Ready: true}, 2, []int64{open, last}},
			{Filter{Ready: true, Deferred: true}, 0, []int64{leaf, under, open, last}},
			{Filter{Ready: true, Owner: x.ID}, 1, []int64{held}},
			{Filter{Ready: true, Owner: x.ID, Deferred: true}, 0, []int64{mine, held}},
		} {
			if got := read(c.f, c.leftOut); !slices.Equal(got, c.want) {
				t.Errorf("%+v: %v, want %v", c.f, got, c.want)
			}
		}

		for _, f := range []Filter{{}, {Ready: true}} {
			page, next, _, err := s.List(t.Context(), q, list, f, 0, 1)
			check(t, err)
			if !slices.Equal(ids(page), []int64{open}) || next != open {
				t.Fatalf("%+v: first page %v, next %d", f, ids(page), next)
			}
			_, err = deferIt(t, env, list, open, a, Deferral{Indefinite: true})
			check(t, err)
			page, _, _, err = s.List(t.Context(), q, list, f, next, 1)
			check(t, err)
			want := held
			if f.Ready {
				want = last
			}
			if !slices.Equal(ids(page), []int64{want}) {
				t.Errorf("%+v: after a deferred cursor %v, want %d", f, ids(page), want)
			}
			_, err = undeferIt(t, env, list, open, a)
			check(t, err)
		}
	})
}

// removedWhile runs read up to its revisions, deletes task and lets it finish.
func removedWhile(t *testing.T, env *storetest.Env, list, task int64, a Actor, read func(context.Context)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	reached, release := hook.Pause(t, "tasks.read.revisions")
	done := make(chan struct{})
	go func() { defer close(done); read(ctx) }()
	select {
	case <-reached:
	case <-done:
		t.Fatal("the read ended before its revisions")
	}
	_, err := deleteIt(ctx, env, list, task, a)
	check(t, err)
	release()
	<-done
}

func TestRead_RevisionGone(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		a, s, q := actor(t, env, x), newStore(env), env.DB.SQL()
		var made []int64
		for i := range 3 {
			made = append(made, add(t, env, list, a, NewTask{Subject: strconv.Itoa(i)}))
		}
		// A subtest each: a hook point is paused once per test.
		t.Run("list", func(t *testing.T) {
			var page []Item
			var next int64
			var err error
			removedWhile(t, env, list, made[1], a, func(ctx context.Context) { page, next, _, err = s.List(ctx, q, list, Filter{}, 0, 2) })
			check(t, err)
			if !slices.Equal(ids(page), made[:1]) || next != made[0] {
				t.Errorf("List = %v, next %d; want %d", ids(page), next, made[0])
			}
		})
		t.Run("get", func(t *testing.T) {
			var err error
			removedWhile(t, env, list, made[2], a, func(ctx context.Context) { _, err = s.Get(ctx, q, list, made[2]) })
			if !errors.Is(err, ports.ErrNotFound) {
				t.Errorf("Get = %v, want ErrNotFound", err)
			}
		})
		// Item 8 (#258): deleting every task of a first page during the read
		// advances to the remaining live tasks instead of ending with next=0.
		t.Run("list first page all deleted", func(t *testing.T) {
			l := fixture.NewCleanedTaskList(t, env, x)
			var ts []int64
			for i := range 3 {
				ts = append(ts, add(t, env, l, a, NewTask{Subject: strconv.Itoa(i)}))
			}
			var page []Item
			var next int64
			var err error
			removedWhile(t, env, l, ts[0], a, func(ctx context.Context) { page, next, _, err = s.List(ctx, q, l, Filter{}, 0, 1) })
			check(t, err)
			if !slices.Equal(ids(page), ts[1:2]) || next != ts[1] {
				t.Errorf("List = %v, next %d; want [%d], next %d", ids(page), next, ts[1], ts[1])
			}
		})
		t.Run("comments first page all deleted", func(t *testing.T) {
			l := fixture.NewCleanedTaskList(t, env, x)
			parent := add(t, env, l, a, NewTask{Subject: "parent"})
			var cs []int64
			for i := range 3 {
				cs = append(cs, add(t, env, l, a, NewTask{Subject: strconv.Itoa(i), Comment: true, Parent: &parent}))
			}
			var page []Item
			var next int64
			var err error
			removedWhile(t, env, l, cs[0], a, func(ctx context.Context) { page, next, err = s.Comments(ctx, q, l, parent, 0, 1) })
			check(t, err)
			if !slices.Equal(ids(page), cs[1:2]) || next != cs[1] {
				t.Errorf("Comments = %v, next %d; want [%d], next %d", ids(page), next, cs[1], cs[1])
			}
		})
		t.Run("history deleted", func(t *testing.T) {
			l := fixture.NewCleanedTaskList(t, env, x)
			doomed := add(t, env, l, a, NewTask{Subject: "doomed"})
			var err error
			removedWhile(t, env, l, doomed, a, func(ctx context.Context) { _, _, err = s.History(ctx, q, l, doomed, 0, 5) })
			if !errors.Is(err, ports.ErrNotFound) {
				t.Errorf("History = %v, want ErrNotFound", err)
			}
		})
		t.Run("comments parent deleted", func(t *testing.T) {
			for _, tc := range []struct {
				name       string
				withCursor bool
			}{
				{"no cursor", false},
				{"with cursor", true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					l := fixture.NewCleanedTaskList(t, env, x)
					parent := add(t, env, l, a, NewTask{Subject: "parent"})
					var after int64
					if tc.withCursor {
						after = add(t, env, l, a, NewTask{Subject: "c", Comment: true, Parent: &parent})
					}
					reached, release := hook.Pause(t, "tasks.comments.after_head")
					done := make(chan error, 1)
					go func() {
						_, _, err := s.Comments(t.Context(), q, l, parent, after, 5)
						done <- err
					}()
					<-reached
					_, derr := deleteIt(t.Context(), env, l, parent, a)
					check(t, derr)
					release()
					if err := <-done; !errors.Is(err, ports.ErrNotFound) {
						t.Errorf("Comments = %v, want ErrNotFound", err)
					}
				})
			}
		})
	})
}
