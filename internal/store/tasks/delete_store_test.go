//go:build store

package tasks

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func deleteIt(ctx context.Context, env *storetest.Env, list, id int64, a Actor) (Item, error) {
	return inTx(ctx, env, a.Sender, func(tx *sql.Tx) (Item, error) {
		return newStore(env).Delete(ctx, tx, list, id, a)
	})
}

// named counts the rows of the five tables that name the task, and adds up the
// seqs of its messages, so a message that was replaced shows too.
func named(t *testing.T, env *storetest.Env, id int64) (n [6]int64) {
	t.Helper()
	p := env.DB.Dialect().Placeholder(1)
	for i, q := range []string{
		"SELECT COUNT(*) FROM tasks WHERE id = ",
		"SELECT COUNT(*) FROM task_revisions WHERE task_id = ",
		"SELECT COUNT(*) FROM task_revision_maps WHERE task_id = ",
		"SELECT COUNT(*) FROM task_revision_refs WHERE task_id = ",
		"SELECT COUNT(*) FROM messages WHERE task_id = ",
		"SELECT COALESCE(SUM(seq), 0) FROM messages WHERE task_id = ",
	} {
		n[i] = ownerInt(t, env, q+p, id)
	}
	return n
}

func TestRule_task_24_Delete(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list, elsewhere := fixture.NewCleanedTaskList(t, env, x), fixture.NewCleanedTaskList(t, env, x)
		a, s := actor(t, env, x), newStore(env)
		sid, ok := delivery.ParseSessionID(fixture.OpenSession(t, env, x))
		if !ok {
			t.Fatal("bad session id")
		}
		p := env.DB.Dialect().Placeholder(1)
		ownerExec(t, env, "UPDATE sessions SET display_name = 'desk' WHERE id = "+p, sid) //nolint:gosec // dialect placeholder only
		session, err := delivery.NewStore(env.DB, channels.NewStore(env.DB), delivery.Options{SessionLease: time.Minute, SessionRetention: 24 * time.Hour}).
			ResolveSession(t.Context(), x.ID, delivery.FormatSessionID(sid))
		check(t, err)
		a.Session, a.Context = &session, map[string]string{"host": "h"}

		// Each has metadata and, through refer, references.
		full := func(on int64, subject string) int64 {
			return add(t, env, on, a, NewTask{Subject: subject, Description: "d", Metadata: map[string]string{"k": "v"}})
		}
		comment := func(parent int64) int64 {
			return add(t, env, list, a, NewTask{Comment: true, Subject: "c", Parent: &parent})
		}
		doomed := full(list, "doomed")
		sibling := full(list, "sibling")
		outside := full(elsewhere, "outside")
		refer(t, env, doomed, "relates_to", sibling)
		refer(t, env, sibling, "relates_to", sibling)
		refer(t, env, outside, "relates_to", doomed)
		for _, subject := range []string{"two", "three"} {
			_, err := patch(t, env, list, doomed, a, Patch{Subject: &subject})
			check(t, err)
		}
		c1, c2, kept := comment(doomed), comment(doomed), comment(sibling)
		_, err = patch(t, env, list, sibling, a, Patch{Status: new("completed")})
		check(t, err)

		ids, bystanders := []int64{doomed, c1, c2}, []int64{sibling, kept, outside}
		footprints := func(of []int64) (out [][6]int64) {
			for _, id := range of {
				out = append(out, named(t, env, id))
			}
			return out
		}
		before, others := footprints(ids), footprints(bystanders)
		if before[0] != [6]int64{1, 3, 6, 3, 3, before[0][5]} { // metadata and context of each revision
			t.Fatalf("the task before: %v", before[0])
		}
		graph := counter(t, env, counters.TaskGraph(0))

		refused := errors.New("over the budget")
		var charged []int64
		a.Charge = func(n int64) error {
			charged = append(charged, n)
			return refused
		}
		if _, err := deleteIt(t.Context(), env, list, doomed, a); !errors.Is(err, refused) {
			t.Fatalf("refused charge: %v", err)
		}
		if got := footprints(ids); !reflect.DeepEqual(got, before) {
			t.Fatalf("a refused delete left %v, want %v", got, before)
		}
		charged = nil
		a.Charge = func(n int64) error {
			charged = append(charged, n)
			return nil
		}

		parent := add(t, env, list, a, NewTask{Subject: "parent"})
		child := add(t, env, list, a, NewTask{Subject: "child", Parent: &parent})
		live := comment(parent)
		charged = nil
		held := footprints([]int64{parent, child})
		var refusal *Refusal
		if _, err := deleteIt(t.Context(), env, list, parent, a); !errors.As(err, &refusal) || *refusal != (Refusal{Word: "has_subtasks"}) {
			t.Fatalf("delete of a parent: %v", err)
		}
		if got := footprints([]int64{parent, child}); !reflect.DeepEqual(got, held) || charged != nil {
			t.Fatalf("a refused delete left %v, want %v; charged %v", got, held, charged)
		}

		for what, at := range map[string][2]int64{
			"unknown": {list, 1<<53 - 1}, "of another list": {list, outside}, "of a comment of another list": {elsewhere, c1},
		} {
			if _, err := deleteIt(t.Context(), env, at[0], at[1], a); !errors.Is(err, ports.ErrNotFound) {
				t.Errorf("delete of an id %s: %v", what, err)
			}
		}

		got, err := deleteIt(t.Context(), env, list, doomed, a)
		check(t, err)
		if !slices.Equal(charged, []int64{3}) {
			t.Fatalf("charged %v", charged)
		}
		want := Item{TaskRevision: messages.TaskRevision{TaskID: doomed, Revision: 4, Seq: got.Seq, UpdatedAt: got.UpdatedAt}}
		if !reflect.DeepEqual(got, want) || got.UpdatedAt.IsZero() {
			t.Fatalf("delete = %+v", got)
		}
		revisions := []int64{4, 2, 2}
		for i, id := range ids {
			seq := got.Seq + int64(i)
			if n := named(t, env, id); n != [6]int64{0, 0, 0, 0, 1, seq} {
				t.Errorf("task %d is named by %v", id, n)
			}
			row := "SELECT COUNT(*) FROM messages WHERE msg_type = 'task' AND content IS NULL AND subject IS NULL AND size_bytes = 1" +
				" AND thread_root = seq AND display_name = 'desk'"
			q := env.DB.Dialect().Placeholder
			if n := ownerInt(t, env, row+" AND seq = "+q(1)+" AND task_revision = "+q(2)+" AND channel_id = "+q(3)+" AND sender_id = "+q(4)+" AND session_id = "+q(5), //nolint:gosec // dialect placeholders only
				seq, revisions[i], list, x.ID, sid); n != 1 {
				t.Errorf("task %d has no final message at seq %d", id, seq)
			}
		}
		if after := footprints(bystanders); !reflect.DeepEqual(after, others) {
			t.Errorf("bystanders = %v, want %v", after, others)
		}
		if n := counter(t, env, counters.TaskGraph(0)); n != graph {
			t.Errorf("task_graph moved from %d to %d", graph, n)
		}
		// Newest first, History reorders what it read: the three deleted, then
		// the live comment before them.
		page, err := messages.NewStore(env.DB).History(t.Context(), env.DB.SQL(), messages.HistoryQuery{ChannelID: list, Limit: 4})
		check(t, err)
		if len(page.Items) != 4 {
			t.Fatalf("history has %d messages", len(page.Items))
		}
		for i, m := range page.Items[:3] {
			if want := (messages.RevisionKey{ID: ids[2-i], Revision: revisions[2-i]}); m.Task != nil || m.Deleted == nil || *m.Deleted != want {
				t.Errorf("message %d = %+v", i, m)
			}
		}
		if m := page.Items[3]; m.Deleted != nil || m.Task == nil || m.Task.TaskID != live {
			t.Errorf("the live message = %+v", m)
		}
		if _, err := deleteIt(t.Context(), env, list, doomed, a); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("second delete: %v", err)
		}

		// A comment goes alone.
		last := comment(sibling)
		was := named(t, env, sibling)
		if n := one(t, env, list, sibling).CommentCount; n != 2 {
			t.Fatalf("sibling has %d comments", n)
		}
		_, err = deleteIt(t.Context(), env, list, last, a)
		check(t, err)
		if n := named(t, env, last); n != [6]int64{0, 0, 0, 0, 1, n[5]} {
			t.Errorf("a deleted comment is named by %v", n)
		}
		if now := named(t, env, sibling); now != was || one(t, env, list, sibling).CommentCount != 1 {
			t.Errorf("the parent of a deleted comment = %v, want %v", now, was)
		}
		if _, _, err := s.History(t.Context(), env.DB.SQL(), list, last, 0, 1); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("history of a deleted comment: %v", err)
		}
	})
}

// The later of two overlapping deletes waits for the list and finds no head.
func TestDelete_Overlap(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		a := actor(t, env, x)
		task := add(t, env, list, a, NewTask{Subject: "s"})
		// held locks the writer's row in both, so each delete has its own writer.
		y := fixture.NewAgent(t, env)
		b := actor(t, env, y)
		run := func(by Actor) func(context.Context) (Item, error) {
			return func(ctx context.Context) (Item, error) { return deleteIt(ctx, env, list, task, by) }
		}
		_, _, first, second := held(t, run(a), run(b))
		if first != nil || !errors.Is(second, ports.ErrNotFound) {
			t.Fatalf("overlapping deletes: %v and %v", first, second)
		}
		if n := named(t, env, task); n != [6]int64{0, 0, 0, 0, 1, n[5]} {
			t.Errorf("after both, the task is named by %v", n)
		}
	})
}

// TestRule_channel_12_Tasks: a task of a hidden list blocks nothing and is
// missing at once, before any purge.
func TestRule_channel_12_Tasks(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		own, other := fixture.NewTaskList(t, env, x), fixture.NewTaskList(t, env, x)
		a, s := actor(t, env, x), newStore(env)
		target := add(t, env, other, a, NewTask{Subject: "target"})
		waiter := add(t, env, own, a, NewTask{Subject: "waiter"})
		back := add(t, env, own, a, NewTask{Subject: "back"})
		refer(t, env, waiter, "blocked_by", target)
		refer(t, env, target, "blocked_by", back)
		check(t, env.DB.InTx(t.Context(), func(tx *sql.Tx) error { return s.channels.Hide(t.Context(), tx, other) }))
		items := []Item{one(t, env, own, waiter)}
		if items[0].Blocked || !items[0].Ready {
			t.Fatalf("after the hide: %+v", items[0])
		}
		check(t, s.Show(t.Context(), env.DB.SQL(), items, map[int64]bool{own: true, other: true}))
		if !slices.Equal(items[0].Refs, []Ref{{Type: "blocked_by", Task: target, Missing: true}}) || items[0].OpenBlockers != nil {
			t.Errorf("shown as %+v", items[0])
		}
		// Through the hidden task this would be a cycle.
		refs := []messages.TaskRef{{Type: "blocked_by", Target: waiter}}
		_, err := patch(t, env, own, back, a, Patch{References: &refs})
		check(t, err)
	})
}

func TestRule_task_23_Missing(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		own, other := fixture.NewCleanedTaskList(t, env, x), fixture.NewCleanedTaskList(t, env, x)
		a, s := actor(t, env, x), newStore(env)
		target := add(t, env, other, a, NewTask{Subject: "target"})
		waiter := add(t, env, own, a, NewTask{Subject: "waiter"})
		refer(t, env, waiter, "blocked_by", target)
		if it := one(t, env, own, waiter); !it.Blocked || it.Ready {
			t.Fatalf("before the delete: %+v", it)
		}
		_, err := deleteIt(t.Context(), env, other, target, a)
		check(t, err)

		it := one(t, env, own, waiter)
		if it.Blocked || !it.Ready || !slices.Equal(it.References, []messages.TaskRef{{Type: "blocked_by", Target: target}}) {
			t.Fatalf("after the delete: %+v", it)
		}
		for what, readable := range map[string]map[int64]bool{"reads both": {own: true, other: true}, "reads none": nil} {
			items := []Item{it}
			check(t, s.Show(t.Context(), env.DB.SQL(), items, readable))
			if !slices.Equal(items[0].Refs, []Ref{{Type: "blocked_by", Task: target, Missing: true}}) || items[0].OpenBlockers != nil {
				t.Errorf("a reader that %s: %+v", what, items[0])
			}
		}
	})
}
