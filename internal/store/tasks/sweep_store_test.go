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

	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// head reads the current revision of a task.
func head(t *testing.T, env *storetest.Env, task int64) messages.TaskRevision {
	t.Helper()
	revision := ownerInt(t, env, "SELECT revision FROM tasks WHERE id = "+env.DB.Dialect().Placeholder(1), task) //nolint:gosec // dialect placeholder only
	key := messages.RevisionKey{ID: task, Revision: revision}
	got, err := messages.NewStore(env.DB).TaskRevisions(t.Context(), env.DB.SQL(), []messages.RevisionKey{key})
	check(t, err)
	r, ok := got[key]
	if !ok {
		t.Fatalf("task %d has no revision %d with a message", task, revision)
	}
	return r
}

// running makes a task by writer that owner holds, leased until until.
func running(t *testing.T, env *storetest.Env, list int64, writer Actor, owner int64, until *time.Time) int64 {
	t.Helper()
	made, err := create(t, env, list, writer, NewTask{Subject: "s"})
	check(t, err)
	status := "in_progress"
	_, err = patch(t, env, list, made.TaskID, writer, Patch{Status: &status, Owner: &owner, LeasedUntil: until})
	check(t, err)
	return made.TaskID
}

// age moves the messages of a task that match by into the past.
func age(t *testing.T, env *storetest.Env, task int64, by time.Duration, sender ...int64) {
	t.Helper()
	d := env.DB.Dialect()
	stmt := "UPDATE messages SET created_at = " + d.NowPlusMillis(d.Placeholder(1)) + " WHERE task_id = " + d.Placeholder(2)
	args := []any{-by.Milliseconds(), task}
	for _, id := range sender {
		stmt += " AND sender_id = " + d.Placeholder(3)
		args = append(args, id)
	}
	ownerExec(t, env, stmt, args...)
}

// session gives the identity a session whose lease ends leaseIn from now and,
// when closedIn is not nil, that closed closedIn from now.
func session(t *testing.T, env *storetest.Env, identity int64, leaseIn time.Duration, closedIn *time.Duration) {
	t.Helper()
	d := env.DB.Dialect()
	p := d.Placeholder
	name := env.Unique("session")
	args := []any{identity, name, name, leaseIn.Milliseconds()}
	closed := "NULL"
	if closedIn != nil {
		args = append(args, closedIn.Milliseconds())
		closed = d.NowPlusMillis(p(5))
	}
	ownerExec(t, env, "INSERT INTO sessions (identity_id, display_name, resume_hash, opened_at, lease_expires_at, closed_at, next_batch_no, last_acked_batch, watch_generation) VALUES ("+ //nolint:gosec // dialect text only
		p(1)+", "+p(2)+", "+p(3)+", "+d.Now()+", "+d.NowPlusMillis(p(4))+", "+closed+", 1, 0, 0)", args...)
	t.Cleanup(func() { ownerExec(t, env, "DELETE FROM sessions WHERE identity_id = "+p(1), identity) }) //nolint:gosec // dialect placeholder only
}

func newHuman(t *testing.T, env *storetest.Env) int64 {
	t.Helper()
	d := env.DB.Dialect()
	name := env.Unique("human")
	ownerExec(t, env, "INSERT INTO identities (name, kind, admin, created_at) VALUES ("+d.Placeholder(1)+", 'human', "+d.Placeholder(2)+", "+d.Now()+")", name, d.Bool(false)) //nolint:gosec // dialect text only
	return ownerInt(t, env, "SELECT id FROM identities WHERE name = "+d.Placeholder(1), name)                                                                                  //nolint:gosec // dialect placeholder only
}

func retire(t *testing.T, env *storetest.Env, identity int64) {
	t.Helper()
	d := env.DB.Dialect()
	ownerExec(t, env, "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+d.Placeholder(1), identity) //nolint:gosec // dialect text only
}

// passLease moves a task's lease into the past.
func passLease(t *testing.T, env *storetest.Env, task int64) {
	t.Helper()
	d := env.DB.Dialect()
	ownerExec(t, env, "UPDATE tasks SET leased_until = "+d.NowPlusMillis(d.Placeholder(1))+" WHERE id = "+d.Placeholder(2), int64(-1000), task) //nolint:gosec // dialect text only
}

func TestRule_task_15(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		ax := actor(t, env, x)
		later := time.Now().UTC().Add(time.Hour)
		const long, short = time.Hour, 5 * time.Minute
		closedLong, closedShort := -long, -short
		due := map[int64]bool{}
		names := map[int64]string{}
		// add makes a task of a new agent, whose messages are older than the grace.
		add := func(what string, isDue bool, until *time.Time) (task int64, owner fixture.Agent) {
			t.Helper()
			owner = fixture.NewAgent(t, env)
			task = running(t, env, list, ax, owner.ID, until)
			age(t, env, task, long)
			due[task], names[task] = isDue, what
			return task, owner
		}

		passed, _ := add("a passed lease", true, &later)
		passLease(t, env, passed)
		add("an unexpired lease and no session", false, &later)
		add("no lease and no session", true, nil)
		_, o := add("a live session", false, nil)
		session(t, env, o.ID, long, nil)
		_, o = add("a session that expired inside the grace", false, nil)
		session(t, env, o.ID, -short, nil)
		_, o = add("a session that closed inside the grace", false, nil)
		session(t, env, o.ID, long, &closedShort)
		_, o = add("a session that expired before the grace", true, nil)
		session(t, env, o.ID, -long, nil)
		_, o = add("a session that closed before the grace", true, nil)
		session(t, env, o.ID, long, &closedLong)

		// The owner's own revision inside the grace protects; another's does not.
		for what, mine := range map[string]bool{"the owner's own revision": true, "another identity's revision": false} {
			task, owner := add(what, !mine, nil)
			note, subject := actor(t, env, owner), "t"
			if !mine {
				note = ax
			}
			_, err := patch(t, env, list, task, note, Patch{Subject: &subject})
			check(t, err)
		}

		human := newHuman(t, env)
		task := running(t, env, list, ax, human, nil)
		age(t, env, task, long)
		due[task], names[task] = false, "a human without a lease"

		_, err := newStore(env).Current(t.Context(), list)
		check(t, err)
		for task, want := range due {
			if got := head(t, env, task).Status == "pending"; got != want {
				t.Errorf("%s: reclaimed %v, want %v", names[task], got, want)
			}
		}
	})
}

func TestRule_task_16(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x, owner := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		ax := actor(t, env, x)
		ax.Context = map[string]string{"host": "one"}
		priority := 2
		made, err := create(t, env, list, ax, NewTask{Subject: "s", Description: "d", Priority: &priority, Metadata: map[string]string{"a": "1", "b": "2"}})
		check(t, err)
		until := time.Now().UTC().Add(time.Hour)
		_, err = claimIt(t.Context(), env, list, made.TaskID, actor(t, env, owner), &until)
		check(t, err)
		passLease(t, env, made.TaskID)
		before := head(t, env, made.TaskID)

		_, err = newStore(env).Current(t.Context(), list)
		check(t, err)
		got := head(t, env, made.TaskID)
		if got.Status != "pending" || got.OwnerID != nil || got.LeasedUntil != nil || got.Revision != before.Revision+1 ||
			got.ReclaimedFrom == nil || *got.ReclaimedFrom != owner.ID || got.ReclaimedAt == nil {
			t.Fatalf("reclaim = %+v", got)
		}
		if got.Subject != "s" || got.Description != "d" || got.Rank != before.Rank || got.Priority == nil || *got.Priority != priority ||
			!reflect.DeepEqual(got.Metadata, map[string]string{"a": "1", "b": "2"}) || got.Context != nil {
			t.Fatalf("reclaim did not carry the task over: %+v", got)
		}
		claimed, err := claimIt(t.Context(), env, list, made.TaskID, ax, nil)
		check(t, err)
		if claimed.ReclaimedFrom != nil || claimed.ReclaimedAt != nil {
			t.Fatalf("the claim kept the mark: %+v", claimed)
		}
	})
}

func TestRule_task_64_identity_71(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x, gone := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		ax := actor(t, env, x)
		later := time.Now().UTC().Add(time.Hour)
		held := running(t, env, list, ax, gone.ID, &later)
		assigned, err := create(t, env, list, ax, NewTask{Subject: "s", Owner: &gone.ID})
		check(t, err)
		n := rows(t, env, list)
		retire(t, env, gone.ID)
		if after := rows(t, env, list); after != n {
			t.Fatalf("retirement wrote rows: %v, then %v", n, after)
		}

		_, err = newStore(env).Current(t.Context(), list)
		check(t, err)
		server := ownerInt(t, env, "SELECT id FROM identities WHERE name = 'server'")
		p := env.DB.Dialect().Placeholder(1)
		for _, task := range []int64{held, assigned.TaskID} {
			got := head(t, env, task)
			if got.Status != "pending" || got.OwnerID != nil || got.LeasedUntil != nil || got.UpdatedBy != server || got.SessionID != nil || got.DisplayName != "" {
				t.Errorf("task %d: %+v", task, got)
			}
			if k := ownerInt(t, env, "SELECT COUNT(*) FROM messages WHERE sender_kind = 'server' AND session_id IS NULL AND thread_root = seq AND task_id = "+p, task); k != 1 { //nolint:gosec // dialect placeholder only
				t.Errorf("task %d: %d server messages", task, k)
			}
		}
		if got := head(t, env, held); got.ReclaimedFrom == nil || *got.ReclaimedFrom != gone.ID {
			t.Errorf("reclaimed_from of the in_progress task: %v", got.ReclaimedFrom)
		}
		if got := head(t, env, assigned.TaskID); got.ReclaimedFrom != nil || got.ReclaimedAt != nil {
			t.Errorf("a pending task was marked reclaimed: %+v", got)
		}
	})
}

// dueTasks makes n due tasks in a new list.
func dueTasks(t *testing.T, env *storetest.Env, n int) (list int64, ids []int64) {
	t.Helper()
	x := fixture.NewAgent(t, env)
	list = fixture.NewCleanedTaskList(t, env, x)
	a := actor(t, env, x)
	for range n {
		later := time.Now().UTC().Add(time.Hour)
		id := running(t, env, list, a, x.ID, &later)
		passLease(t, env, id)
		ids = append(ids, id)
	}
	return list, ids
}

// reclaimed counts the list's tasks that are pending again.
func reclaimed(t *testing.T, env *storetest.Env, list int64) int64 {
	t.Helper()
	return ownerInt(t, env, "SELECT COUNT(*) FROM tasks WHERE status = 'pending' AND channel_id = "+env.DB.Dialect().Placeholder(1), list) //nolint:gosec // dialect placeholder only
}

func TestSweep_Batches(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		list, ids := dueTasks(t, env, 7)
		s := newStore(env)
		s.batch = 3
		var taken []int
		var seqs []int64
		for range 4 {
			n, err := s.Sweep(t.Context(), list)
			check(t, err)
			taken = append(taken, n)
			// The tasks of one sweep, by task id, have consecutive seqs.
			for i := range n {
				seqs = append(seqs, head(t, env, ids[len(seqs)]).Seq)
				if i > 0 && seqs[len(seqs)-1] != seqs[len(seqs)-2]+1 {
					t.Errorf("seqs %v", seqs)
				}
			}
		}
		if !slices.Equal(taken, []int{3, 3, 1, 0}) || reclaimed(t, env, list) != 7 {
			t.Fatalf("taken %v, reclaimed %d", taken, reclaimed(t, env, list))
		}
		_, err := s.Current(t.Context(), list)
		check(t, err)
	})
}

func TestSweep_Unfinished(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		list, _ := dueTasks(t, env, 3)
		s := newStore(env)
		s.batch, s.sweeps = 1, 2
		if swept, err := s.Current(t.Context(), list); !swept || !errors.Is(err, ErrUnfinished) || reclaimed(t, env, list) != 2 {
			t.Fatalf("first Current = (%v, %v), reclaimed %d", swept, err, reclaimed(t, env, list))
		}
		_, err := s.Current(t.Context(), list)
		check(t, err)
		if n := reclaimed(t, env, list); n != 3 {
			t.Fatalf("reclaimed %d", n)
		}

		// Exactly batch*sweeps due tasks finishes without a needless ErrUnfinished (#255).
		exact, _ := dueTasks(t, env, 2)
		if swept, err := s.Current(t.Context(), exact); !swept || err != nil {
			t.Fatalf("exact Current = (%v, %v), want (true, nil)", swept, err)
		}
		if n := reclaimed(t, env, exact); n != 2 {
			t.Fatalf("exact reclaimed %d, want 2", n)
		}
	})
}

func TestSweep_Overlap(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		list, ids := dueTasks(t, env, 1)
		before := rows(t, env, list)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		reached, release := hook.Pause(t, "tasks.sweep.locked")
		first, second := make(chan error, 1), make(chan error, 1)
		go func() { _, err := newStore(env).Current(ctx, list); first <- err }()
		select {
		case <-reached:
		case err := <-first:
			t.Fatalf("the first Current ended before the lock: %v", err)
		}
		go func() { _, err := newStore(env).Current(ctx, list); second <- err }()
		select {
		case err := <-second:
			t.Fatalf("the second Current did not wait: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		release()
		check(t, <-first)
		check(t, <-second)
		want := [3]int64{before[0], before[1] + 1, before[2] + 1}
		if after := rows(t, env, list); after != want || head(t, env, ids[0]).Status != "pending" {
			t.Fatalf("rows %v, want %v", after, want)
		}
	})
}

// TestSweep_SecondRun: nothing due writes nothing, and a deleted list is
// skipped. A sweep that takes no task stops before it takes a seq.
func TestSweep_SecondRun(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		list, _ := dueTasks(t, env, 1)
		s := newStore(env)
		_, err := s.Current(t.Context(), list)
		check(t, err)
		want := rows(t, env, list)
		if swept, err := s.Current(t.Context(), list); swept || err != nil {
			t.Fatalf("second Current = (%v, %v), want (false, nil)", swept, err)
		}
		n, err := s.Sweep(t.Context(), list)
		if check(t, err); n != 0 || rows(t, env, list) != want {
			t.Fatalf("second run took %d, rows %v, want %v", n, rows(t, env, list), want)
		}

		gone, _ := dueTasks(t, env, 1)
		want = rows(t, env, gone)
		check(t, env.DB.InTx(t.Context(), func(tx *sql.Tx) error { return s.channels.Hide(t.Context(), tx, gone) }))
		_, err = s.Current(t.Context(), gone)
		check(t, err)
		n, err = s.Sweep(t.Context(), gone)
		if check(t, err); n != 0 || rows(t, env, gone) != want || reclaimed(t, env, gone) != 0 {
			t.Fatalf("a deleted list: took %d, rows %v, want %v", n, rows(t, env, gone), want)
		}
	})
}

func TestSweep_KeepsReferences(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x, gone := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		a := actor(t, env, x)
		first, err := create(t, env, list, a, NewTask{Subject: "s"})
		check(t, err)
		second, err := create(t, env, list, a, NewTask{Subject: "s"})
		check(t, err)
		later := time.Now().UTC().Add(time.Hour)
		task := running(t, env, list, a, gone.ID, &later)
		refer(t, env, task, "blocked_by", first.TaskID)
		refer(t, env, task, "relates_to", second.TaskID)
		before := head(t, env, task)
		retire(t, env, gone.ID)

		_, err = newStore(env).Current(t.Context(), list)
		check(t, err)
		got := head(t, env, task)
		if got.Status != "pending" || got.Revision != before.Revision+1 {
			t.Fatalf("reclaim = %+v", got)
		}
		if len(before.References) != 2 || !slices.Equal(got.References, before.References) {
			t.Errorf("references %v, want the two of %v", got.References, before.References)
		}
	})
}

func TestCurrent_Lists(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		one, _ := dueTasks(t, env, 1)
		x := fixture.NewAgent(t, env)
		quiet := fixture.NewCleanedTaskList(t, env, x)
		later := time.Now().UTC().Add(time.Hour)
		running(t, env, quiet, actor(t, env, x), x.ID, &later)
		two, _ := dueTasks(t, env, 1)
		s := newStore(env)
		_, err := s.Current(t.Context())
		check(t, err)
		if reclaimed(t, env, one) != 0 || reclaimed(t, env, two) != 0 {
			t.Fatal("a Current of no list reclaimed")
		}
		want := rows(t, env, quiet)
		_, err = s.Current(t.Context(), one, quiet, two)
		check(t, err)
		if reclaimed(t, env, one) != 1 || reclaimed(t, env, two) != 1 || rows(t, env, quiet) != want {
			t.Fatalf("reclaimed %d and %d, the third list %v, want %v", reclaimed(t, env, one), reclaimed(t, env, two), rows(t, env, quiet), want)
		}

		// The unfinished list has the lower id, so it is swept first.
		long, _ := dueTasks(t, env, 2)
		other, _ := dueTasks(t, env, 1)
		s.batch, s.sweeps = 1, 1
		if _, err := s.Current(t.Context(), other, long); !errors.Is(err, ErrUnfinished) || reclaimed(t, env, long) != 1 || reclaimed(t, env, other) != 1 {
			t.Fatalf("Current = %v, reclaimed %d and %d", err, reclaimed(t, env, long), reclaimed(t, env, other))
		}
	})
}

// passDeferral moves a task's deferral into the past.
func passDeferral(t *testing.T, env *storetest.Env, task int64) {
	t.Helper()
	d := env.DB.Dialect()
	ownerExec(t, env, "UPDATE tasks SET deferred_until = "+d.NowPlusMillis(d.Placeholder(1))+" WHERE id = "+d.Placeholder(2), int64(-1000), task) //nolint:gosec // dialect text only
}

func TestRule_task_51_Expiry(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x, gone := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		list := fixture.NewCleanedTaskList(t, env, x)
		a, s := actor(t, env, x), newStore(env)
		later := time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond)
		target := add(t, env, list, a, NewTask{Subject: "target"})
		made := func(owner int64, d Deferral) int64 {
			t.Helper()
			return add(t, env, list, a, NewTask{Subject: "s", Owner: &owner, Metadata: map[string]string{"k": "v"},
				References: []messages.TaskRef{{Type: "relates_to", Target: target}}, Deferral: d})
		}
		passed := made(x.ID, Deferral{Until: &later})
		made(x.ID, Deferral{Indefinite: true})
		made(x.ID, Deferral{Until: &later})
		orphanForever := made(gone.ID, Deferral{Indefinite: true})
		orphanTimed := made(gone.ID, Deferral{Until: &later})
		orphanPassed := made(gone.ID, Deferral{Until: &later})

		// current runs Current twice: the first writes one revision for each of
		// tasks, the second nothing.
		current := func(tasks ...int64) {
			t.Helper()
			before := rows(t, env, list)
			_, err := s.Current(t.Context(), list)
			check(t, err)
			want := [3]int64{before[0], before[1] + int64(len(tasks)), before[2] + int64(len(tasks))}
			_, err = s.Current(t.Context(), list)
			check(t, err)
			if got := rows(t, env, list); got != want {
				t.Fatalf("rows %v, want %v", got, want)
			}
		}
		current()

		server := ownerInt(t, env, "SELECT id FROM identities WHERE name = 'server'")
		swept := func(task int64, owner *int64, indefinite bool, until *time.Time) {
			t.Helper()
			got := head(t, env, task)
			if got.Revision != 2 || got.Status != "pending" || got.Deferred != indefinite ||
				(got.DeferredUntil == nil) != (until == nil) || (until != nil && !got.DeferredUntil.Equal(*until)) ||
				!reflect.DeepEqual(got.OwnerID, owner) || got.ReclaimedFrom != nil || got.ReclaimedAt != nil ||
				got.UpdatedBy != server || got.SessionID != nil ||
				!reflect.DeepEqual(got.Metadata, map[string]string{"k": "v"}) ||
				!slices.Equal(got.References, []messages.TaskRef{{Type: "relates_to", Target: target}}) {
				t.Errorf("task %d: %+v", task, got)
			}
		}
		passDeferral(t, env, passed)
		current(passed)
		swept(passed, &x.ID, false, nil)

		passDeferral(t, env, orphanPassed)
		retire(t, env, gone.ID)
		current(orphanForever, orphanTimed, orphanPassed)
		swept(orphanForever, nil, true, nil)
		swept(orphanTimed, nil, false, &later)
		swept(orphanPassed, nil, false, nil)
	})
}
