//go:build store

package tasks

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/words"
)

func searchID(t *testing.T, env *storetest.Env, task int64) int64 {
	t.Helper()
	return ownerInt(t, env, "SELECT search_id FROM tasks WHERE id = "+env.DB.Dialect().Placeholder(1), task)
}

func storedWords(t *testing.T, env *storetest.Env, id int64) (s string) {
	t.Helper()
	if err := env.Owner.QueryRowContext(t.Context(), "SELECT words FROM search_items WHERE id = "+env.DB.Dialect().Placeholder(1), id).Scan(&s); err != nil {
		t.Fatal(env.DB.Describe("test read", err))
	}
	return s
}

func TestRule_search_01_Rows(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x, y := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		a := actor(t, env, x)
		task := add(t, env, list, a, NewTask{Subject: "heron", Description: "otters"})
		comment := add(t, env, list, a, NewTask{Comment: true, Parent: &task, Subject: "badger"})
		id, cid := searchID(t, env, task), searchID(t, env, comment)
		fixture.AwaitMatch(t, env, id, "heron otter")
		fixture.AwaitMatch(t, env, cid, "badger")

		// An edit of the text: the new word matches and the old does not.
		for _, c := range []struct {
			task, row int64
			patch     Patch
			now, old  string
		}{
			{task, id, Patch{Description: new("walrus")}, "walrus heron", "otter"},
			{task, id, Patch{Subject: new("puffin")}, "walrus puffin", "heron"},
			{comment, cid, Patch{Subject: new("marmot")}, "marmot", "badger"},
		} {
			_, err := patch(t, env, list, c.task, a, c.patch)
			check(t, err)
			fixture.AwaitMatch(t, env, c.row, c.now)
			if fixture.Matches(t, env, c.row, c.old) {
				t.Errorf("row %d still matches %q", c.row, c.old)
			}
		}

		// Nothing else writes the words: an owner's direct change stays.
		b := &dialect.Binder{D: env.DB.Dialect()}
		stmt := "UPDATE search_items SET words = " + b.D.WordsParam(words.Prepare("", "untouched"), b) //nolint:gosec // dialect text only; values are bound
		stmt += " WHERE id = " + b.Bind(id)
		ownerExec(t, env, stmt, b.Args...)
		want := storedWords(t, env, id)

		_, err := claimIt(t.Context(), env, list, task, a, nil)
		check(t, err)
		_, err = releaseIt(t, env, list, task, a)
		check(t, err)
		_, err = patch(t, env, list, task, a, Patch{Status: new("in_progress"), Owner: &y.ID})
		check(t, err)
		age(t, env, task, time.Hour)
		check(t, newStore(env).Current(t.Context(), list))
		if r := head(t, env, task); r.Status != "pending" {
			t.Fatalf("not reclaimed: %+v", r)
		}
		later := time.Now().UTC().Add(time.Hour)
		_, err = deferIt(t, env, list, task, a, Deferral{Until: &later})
		check(t, err)
		_, err = undeferIt(t, env, list, task, a)
		check(t, err)
		refs := []messages.TaskRef{{Type: "relates_to", Target: comment}}
		_, err = patch(t, env, list, task, a, Patch{References: &refs, Metadata: map[string]*string{"k": new("v")}, Priority: new(1)})
		check(t, err)
		if got := storedWords(t, env, id); got != want {
			t.Errorf("words were written again: %q", got)
		}
	})
}

func TestRule_search_36(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		a := actor(t, env, x)
		task := add(t, env, list, a, NewTask{Subject: "s"})
		comment := func() int64 { return add(t, env, list, a, NewTask{Comment: true, Parent: &task, Subject: "c"}) }
		alone, with := comment(), comment()
		rowsOf := func(ids ...int64) (n int64) {
			for _, id := range ids {
				n += ownerInt(t, env, "SELECT COUNT(*) FROM search_items WHERE id = "+env.DB.Dialect().Placeholder(1), id)
			}
			return n
		}
		ids := []int64{searchID(t, env, task), searchID(t, env, alone), searchID(t, env, with)}
		total := func() int64 { return ownerInt(t, env, "SELECT COUNT(*) FROM search_items") }

		before := total()
		refused := errors.New("refused")
		poor := a
		poor.Charge = func(int64) error { return refused }
		if _, err := create(t, env, list, poor, NewTask{Subject: "s"}); !errors.Is(err, refused) {
			t.Fatalf("refused create: %v", err)
		}
		if _, err := deleteIt(t.Context(), env, list, task, poor); !errors.Is(err, refused) {
			t.Fatalf("refused delete: %v", err)
		}
		if _, err := inTx(t.Context(), env, a.Sender, func(tx *sql.Tx) (Item, error) {
			if _, err := newStore(env).Create(t.Context(), tx, list, a, NewTask{Subject: "s"}); err != nil {
				return Item{}, err
			}
			return Item{TaskRevision: messages.TaskRevision{}}, refused
		}); !errors.Is(err, refused) {
			t.Fatalf("rolled-back create: %v", err)
		}
		if n := total(); n != before || rowsOf(ids...) != 3 {
			t.Fatalf("%d search rows, want %d", n, before)
		}

		_, err := deleteIt(t.Context(), env, list, alone, a)
		check(t, err)
		if n := rowsOf(ids[1]); n != 0 || rowsOf(ids...) != 2 {
			t.Fatalf("after a comment's delete: %d rows of it, %d in all", n, rowsOf(ids...))
		}
		_, err = deleteIt(t.Context(), env, list, task, a)
		check(t, err)
		if n := rowsOf(ids...); n != 0 || total() != before-3 {
			t.Fatalf("after the task's delete %d rows are left", n)
		}
	})
}
