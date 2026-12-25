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

	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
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
			return s.List(ctx, env.DB.SQL(), list, after, 2)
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

func TestRule_task_42(t *testing.T) {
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
		listed, next, err := s.List(t.Context(), q, list, 0, 10)
		check(t, err)
		if got.CommentCount != 5 || next != 0 || len(listed) != 1 || listed[0].TaskID != task || listed[0].CommentCount != 5 {
			t.Fatalf("Get = %+v, List = %+v, next %d", got, listed, next)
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
			"List": func(ctx context.Context, at int64) ([]Item, int64, error) { return s.List(ctx, q, list, at, 200) },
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
			if _, _, err := s.List(t.Context(), q, list, after, 2); !errors.Is(err, cursor.ErrInvalid) {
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
		page, next, err := s.List(t.Context(), q, list, 0, 2)
		check(t, err)
		if !slices.Equal(ids(page), made[:2]) || next != made[1] {
			t.Fatalf("first page %v, next %d", ids(page), next)
		}
		_, err = patch(t, env, list, made[1], a, Patch{Parent: &made[2]})
		check(t, err)
		page, next, err = s.List(t.Context(), q, list, next, 2)
		check(t, err)
		if !slices.Equal(ids(page), made[3:]) || next != 0 {
			t.Fatalf("next page %v, next %d; want %v", ids(page), next, made[3:])
		}
	})
}
