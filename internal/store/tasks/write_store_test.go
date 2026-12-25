//go:build store

package tasks

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

func TestRule_task_11_Owner(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		mine := fixture.NewScope(t, env, env.Unique("mine"))
		other := fixture.NewScope(t, env, env.Unique("other"))
		me := fixture.NewAgent(t, env, fixture.WithScope(mine))
		stranger := fixture.NewAgent(t, env, fixture.WithScope(other))
		retired := fixture.NewAgent(t, env, fixture.WithScope(mine))
		d := env.DB.Dialect()
		ownerExec(t, env, "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+d.Placeholder(1), retired.ID) //nolint:gosec // dialect text only
		name := env.Unique("human")
		ownerExec(t, env, "INSERT INTO identities (name, kind, admin, created_at) VALUES ("+d.Placeholder(1)+", 'human', "+d.Placeholder(2)+", "+d.Now()+")", name, d.Bool(false)) //nolint:gosec // dialect text only
		human := ownerInt(t, env, "SELECT id FROM identities WHERE name = "+d.Placeholder(1), name)                                                                                //nolint:gosec // dialect placeholder only
		server := ownerInt(t, env, "SELECT id FROM identities WHERE name = 'server'")

		p, err := tokens.NewStore(env.DB).Lookup(t.Context(), credential.Hash(me.Token))
		check(t, err)
		for who, c := range map[string]struct {
			id   int64
			want bool
		}{
			"the caller": {me.ID, true}, "a human": {human, true},
			"a retired identity": {retired.ID, false}, "the server": {server, false},
			"an unknown id": {1<<53 - 1, false}, "no id": {0, false}, "another scope's agent": {stranger.ID, false},
		} {
			got, err := newStore(env).Owner(t.Context(), env.DB.SQL(), p, c.id)
			if err != nil || got != c.want {
				t.Errorf("Owner(%s) = %v, %v; want %v", who, got, err, c.want)
			}
		}
	})
}

// held runs first up to the list's lock, starts second, sees it wait, and lets
// both finish.
func held(t *testing.T, first, second func(context.Context) (Item, error)) (a, b Item, errA, errB error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	reached, release := hook.Pause(t, "tasks.write.locked")
	doneA, doneB := make(chan struct{}), make(chan struct{})
	go func() { defer close(doneA); a, errA = first(ctx) }()
	select {
	case <-reached:
	case <-doneA:
		t.Fatalf("the first write ended before the lock: %v", errA)
	}
	go func() { defer close(doneB); b, errB = second(ctx) }()
	select {
	case <-doneB:
		t.Fatalf("the second write did not wait: %v", errB)
	case <-time.After(300 * time.Millisecond):
	}
	release()
	<-doneA
	<-doneB
	return a, b, errA, errB
}

func TestRule_task_12(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x, y := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		list := taskList(t, env, x)
		ax, ay := actor(t, env, x), actor(t, env, y)
		made, err := create(t, env, list, ax, NewTask{Subject: "s"})
		check(t, err)
		claim := func(a Actor) func(context.Context) (Item, error) {
			return func(ctx context.Context) (Item, error) { return claimIt(ctx, env, list, made.TaskID, a, nil) }
		}
		got, _, err, second := held(t, claim(ax), claim(ay))
		check(t, err)
		var r *Refusal
		if !errors.As(second, &r) || *r != (Refusal{Word: "not_pending"}) {
			t.Fatalf("second claim = %v, want not_pending", second)
		}
		if got.Status != "in_progress" || got.OwnerID == nil || *got.OwnerID != x.ID || got.Revision != 2 || got.Ready {
			t.Fatalf("claim = %+v", got)
		}

		own, err := create(t, env, list, ax, NewTask{Subject: "mine", Owner: &y.ID})
		check(t, err)
		if _, err := claimIt(t.Context(), env, list, own.TaskID, ay, nil); err != nil {
			t.Fatalf("claim by the owner of a pending task: %v", err)
		}
	})
}

func TestRule_task_13(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x, y := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		list := taskList(t, env, x)
		made, err := create(t, env, list, actor(t, env, x), NewTask{Subject: "s"})
		check(t, err)
		until := time.Now().UTC().Add(time.Hour)
		_, err = claimIt(t.Context(), env, list, made.TaskID, actor(t, env, x), &until)
		check(t, err)
		got, err := releaseIt(t, env, list, made.TaskID, actor(t, env, y))
		check(t, err)
		if got.Status != "pending" || got.OwnerID != nil || got.LeasedUntil != nil || got.UpdatedBy != y.ID || got.Revision != 3 || !got.Ready {
			t.Fatalf("release = %+v", got)
		}
		if n := ownerInt(t, env, "SELECT COUNT(*) FROM tasks WHERE status = 'pending' AND owner_id IS NULL AND leased_until IS NULL AND revision = 3 AND id = "+env.DB.Dialect().Placeholder(1), made.TaskID); n != 1 { //nolint:gosec // dialect placeholder only
			t.Error("the head was not released")
		}
	})
}

// TestRule_task_14_LeaseTimes: a lease with an offset and sub-millisecond
// digits is stored to the millisecond, the last instant of year 9999
// round-trips (#191), and a passed lease is refused.
func TestRule_task_14_LeaseTimes(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list := taskList(t, env, x)
		a := actor(t, env, x)
		made, err := create(t, env, list, a, NewTask{Subject: "s"})
		check(t, err)

		past := time.Now().Add(-time.Minute)
		var r *Refusal
		if _, err := claimIt(t.Context(), env, list, made.TaskID, a, &past); !errors.As(err, &r) || r.Member != "leased_until" {
			t.Fatalf("claim with a passed lease: %v", err)
		}
		offset, err := time.Parse(time.RFC3339Nano, "2030-01-01T05:30:00.123456+05:30")
		check(t, err)
		got, err := claimIt(t.Context(), env, list, made.TaskID, a, &offset)
		check(t, err)
		stored := func() time.Time {
			key := messages.TaskKey{TaskID: made.TaskID, Revision: ownerInt(t, env, "SELECT revision FROM tasks WHERE id = "+env.DB.Dialect().Placeholder(1), made.TaskID)} //nolint:gosec // dialect placeholder only
			revs, err := messages.NewStore(env.DB).TaskRevisions(t.Context(), env.DB.SQL(), []messages.TaskKey{key})
			check(t, err)
			if revs[key].LeasedUntil == nil {
				t.Fatal("no lease stored")
			}
			return *revs[key].LeasedUntil
		}
		want := time.Date(2030, 1, 1, 0, 0, 0, 123e6, time.UTC)
		if !got.LeasedUntil.Equal(want) || !stored().Equal(want) {
			t.Fatalf("lease %v, stored %v, want %v", got.LeasedUntil, stored(), want)
		}
		last := time.Date(9999, 12, 31, 23, 59, 59, 999e6, time.UTC)
		got, err = patch(t, env, list, made.TaskID, a, Patch{LeasedUntil: &last})
		check(t, err)
		if !got.LeasedUntil.Equal(last) || !stored().Equal(last) {
			t.Fatalf("lease %v, stored %v, want %v", got.LeasedUntil, stored(), last)
		}
		if _, err := patch(t, env, list, made.TaskID, a, Patch{LeasedUntil: &past}); !errors.As(err, &r) || r.Member != "leased_until" {
			t.Fatalf("update with a passed lease: %v", err)
		}
	})
}

func TestRule_task_31(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list, elsewhere := taskList(t, env, x), taskList(t, env, x)
		a := actor(t, env, x)
		add := func(n NewTask) int64 {
			t.Helper()
			n.Subject = "s"
			got, err := create(t, env, list, a, n)
			check(t, err)
			return got.TaskID
		}
		first := add(NewTask{})
		last := add(NewTask{})
		before := add(NewTask{Before: &first})
		after := add(NewTask{After: &first})
		sub := add(NewTask{Parent: &first})
		nodes, err := newStore(env).skeleton(t.Context(), env.DB.SQL(), list)
		check(t, err)
		if got, want := NewTree(nodes).Order(), []int64{before, first, sub, after, last}; !reflect.DeepEqual(got, want) {
			t.Fatalf("order %v, want %v", got, want)
		}

		foreign, err := create(t, env, elsewhere, a, NewTask{Subject: "s"})
		check(t, err)
		var r *Refusal
		if _, err := create(t, env, list, a, NewTask{Subject: "s", Parent: &foreign.TaskID}); !errors.As(err, &r) || r.Member != "parent" {
			t.Fatalf("a parent in another list: %v", err)
		}
	})
}

// rows counts the list's heads, revisions and messages, seen through q.
func rows(t *testing.T, env *storetest.Env, list int64) [3]int64 {
	t.Helper()
	p := env.DB.Dialect().Placeholder(1)
	var out [3]int64
	for i, q := range []string{
		"SELECT COUNT(*) FROM tasks WHERE channel_id = " + p,
		"SELECT COUNT(*) FROM task_revisions WHERE task_id IN (SELECT id FROM tasks WHERE channel_id = " + p + ")",
		"SELECT COUNT(*) FROM messages WHERE msg_type = 'task' AND channel_id = " + p,
	} {
		out[i] = ownerInt(t, env, q, list)
	}
	return out
}

func TestRule_task_60_62(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list, elsewhere := taskList(t, env, x), taskList(t, env, x)
		a := actor(t, env, x)
		a.Context = map[string]string{"host": "one", "empty": ""}
		made, err := create(t, env, list, a, NewTask{Subject: "s", Metadata: map[string]string{"k": "v", "empty": ""}})
		check(t, err)
		want := map[string]string{"host": "one"}
		if made.Revision != 1 || !made.Derived || made.Depth != 1 || !made.Ready || made.ChannelID != list ||
			!reflect.DeepEqual(made.Context, want) || !reflect.DeepEqual(made.Metadata, map[string]string{"k": "v"}) {
			t.Fatalf("create = %+v", made)
		}
		note, err := create(t, env, list, a, NewTask{Comment: true, Subject: "c", Parent: &made.TaskID})
		check(t, err)
		if !note.Comment || note.Status != "" || note.Depth != 0 || note.Ready || rows(t, env, list) != [3]int64{2, 2, 2} {
			t.Fatalf("comment = %+v, rows %v", note, rows(t, env, list))
		}

		a.Context = map[string]string{"host": "two"}
		same := "s"
		for what, p := range map[string]Patch{"context only": {}, "{}": {Subject: &same}, "an absent field removed": {Remove: []string{"description"}}} {
			got, err := patch(t, env, list, made.TaskID, a, p)
			check(t, err)
			if got.Revision != 1 || got.Seq != made.Seq || got.CommentCount != 1 || !reflect.DeepEqual(got.Context, want) || !got.Derived {
				t.Errorf("%s: %+v", what, got)
			}
		}
		if n := rows(t, env, list); n != [3]int64{2, 2, 2} {
			t.Fatalf("no-change updates wrote rows: %v", n)
		}

		a.Context = nil
		done := "completed"
		got, err := patch(t, env, list, made.TaskID, a, Patch{Status: &done})
		check(t, err)
		if got.Revision != 2 || got.Context != nil || got.Seq <= made.Seq || got.CommentCount != 1 || got.Ready || rows(t, env, list) != [3]int64{2, 3, 3} {
			t.Fatalf("update = %+v, rows %v", got, rows(t, env, list))
		}
		sub := "t"
		if got, err = patch(t, env, list, note.TaskID, a, Patch{Subject: &sub}); err != nil || got.Revision != 2 || got.Subject != "t" || *got.ParentID != made.TaskID {
			t.Fatalf("comment update = %+v, %v", got, err)
		}

		p := env.DB.Dialect().Placeholder(1)
		chat := fixture.NewChannel(t, env, x)
		if _, err := create(t, env, chat, a, NewTask{Subject: "s"}); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("create on a chat channel: %v", err)
		}
		for what, run := range map[string]func() error{
			"update":  func() error { _, err := patch(t, env, elsewhere, made.TaskID, a, Patch{Subject: &sub}); return err },
			"claim":   func() error { _, err := claimIt(t.Context(), env, elsewhere, made.TaskID, a, nil); return err },
			"release": func() error { _, err := releaseIt(t, env, elsewhere, made.TaskID, a); return err },
			"unknown": func() error { _, err := claimIt(t.Context(), env, list, 1<<53-1, a, nil); return err },
		} {
			if err := run(); !errors.Is(err, ports.ErrNotFound) {
				t.Errorf("%s of a task not in the list: %v", what, err)
			}
		}
		if n := ownerInt(t, env, "SELECT COUNT(*) FROM messages WHERE channel_id = "+p, chat) + rows(t, env, elsewhere)[2]; n != 0 {
			t.Errorf("%d task messages outside the list", n)
		}
	})
}

func TestRule_api_30_Charge(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list := taskList(t, env, x)
		a := actor(t, env, x)
		a.Context = map[string]string{"host": "h"}
		var charged []int64
		refusal := errors.New("over the budget")
		var answer error
		// The charge looks through the write's own transaction.
		var during *sql.Tx
		var seen [2]int
		p := env.DB.Dialect().Placeholder(1)
		a.Charge = func(n int64) error {
			charged = append(charged, n)
			check(t, during.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM tasks WHERE channel_id = "+p, list).Scan(&seen[0]))
			check(t, during.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages WHERE msg_type = 'task' AND channel_id = "+p, list).Scan(&seen[1]))
			return answer
		}
		write := func(run func(tx *sql.Tx) (Item, error)) (Item, error) {
			return inTx(t.Context(), env, a.Sender, func(tx *sql.Tx) (Item, error) {
				during = tx
				return run(tx)
			})
		}
		s := newStore(env)
		made, err := write(func(tx *sql.Tx) (Item, error) {
			return s.Create(t.Context(), tx, list, a, NewTask{Subject: "s", Description: "dd"})
		})
		check(t, err)
		size := func(seq int64) int64 {
			return ownerInt(t, env, "SELECT size_bytes FROM messages WHERE seq = "+p, seq)
		}
		// subject 1, description 2, context 5.
		if len(charged) != 1 || charged[0] != 8 || size(made.Seq) != 8 || seen != [2]int{0, 0} {
			t.Fatalf("charged %v, stored %d, rows at the charge %v", charged, size(made.Seq), seen)
		}

		answer = refusal
		before := rows(t, env, list)
		done := "completed"
		for what, run := range map[string]func(tx *sql.Tx) (Item, error){
			"create": func(tx *sql.Tx) (Item, error) { return s.Create(t.Context(), tx, list, a, NewTask{Subject: "s"}) },
			"update": func(tx *sql.Tx) (Item, error) {
				return s.Update(t.Context(), tx, list, made.TaskID, a, Patch{Status: &done})
			},
			"claim": func(tx *sql.Tx) (Item, error) { return s.Claim(t.Context(), tx, list, made.TaskID, a, nil) },
		} {
			charged = nil
			var inside [3]int
			_, err := write(func(tx *sql.Tx) (Item, error) {
				_, err := run(tx)
				// The refused write left the transaction untouched.
				check(t, tx.QueryRowContext(t.Context(), "SELECT COUNT(*), SUM(revision) FROM tasks WHERE channel_id = "+p, list).Scan(&inside[0], &inside[1]))
				return Item{}, err
			})
			if err != refusal || len(charged) != 1 || inside != [3]int{1, 1} { //nolint:errorlint // returned as it is
				t.Errorf("%s: %v, charged %v, heads %v", what, err, charged, inside)
			}
		}
		if after := rows(t, env, list); after != before {
			t.Errorf("rows %v, want %v", after, before)
		}

		charged = nil
		_, err = write(func(tx *sql.Tx) (Item, error) {
			return s.Update(t.Context(), tx, list, made.TaskID, a, Patch{})
		})
		check(t, err)
		if len(charged) != 0 {
			t.Errorf("a no-change update charged %v", charged)
		}
		answer = nil
		got, err := write(func(tx *sql.Tx) (Item, error) {
			return s.Claim(t.Context(), tx, list, made.TaskID, a, nil)
		})
		check(t, err)
		if len(charged) != 1 || charged[0] != size(got.Seq) {
			t.Errorf("claim charged %v, stored %d", charged, size(got.Seq))
		}
	})
}

func TestWrite_OverlappingCreates(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x, y := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		list := taskList(t, env, x)
		add := func(a Actor) func(context.Context) (Item, error) {
			return func(ctx context.Context) (Item, error) {
				return inTx(ctx, env, a.Sender, func(tx *sql.Tx) (Item, error) {
					return newStore(env).Create(ctx, tx, list, a, NewTask{Subject: "s"})
				})
			}
		}
		first, second, err, errSecond := held(t, add(actor(t, env, x)), add(actor(t, env, y)))
		check(t, err)
		check(t, errSecond)
		if first.Rank >= second.Rank || rows(t, env, list) != [3]int64{2, 2, 2} {
			t.Fatalf("ranks %q then %q, rows %v", first.Rank, second.Rank, rows(t, env, list))
		}
	})
}
