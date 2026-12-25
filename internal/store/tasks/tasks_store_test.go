//go:build store

package tasks

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

// The commit_order counter is server-wide, and so is a hook point: no test
// here runs in parallel.

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func ownerExec(t *testing.T, env *storetest.Env, stmt string, args ...any) {
	t.Helper()
	if _, err := env.Owner.ExecContext(context.WithoutCancel(t.Context()), stmt, args...); err != nil {
		t.Fatal(env.DB.Describe("test setup", err))
	}
}

func ownerInt(t *testing.T, env *storetest.Env, stmt string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := env.Owner.QueryRowContext(t.Context(), stmt, args...).Scan(&n); err != nil {
		t.Fatal(env.DB.Describe("test read", err))
	}
	return n
}

func newStore(env *storetest.Env) *Store { return NewStore(env.DB, 15*time.Minute) }

// taskList makes a task list whose rows the cleanup removes.
func taskList(t *testing.T, env *storetest.Env, a fixture.Agent) int64 {
	t.Helper()
	ch := fixture.NewTaskList(t, env, a)
	p := env.DB.Dialect().Placeholder(1)
	t.Cleanup(func() {
		mine := " WHERE task_id IN (SELECT id FROM tasks WHERE channel_id = " + p + ")"
		for _, q := range []string{
			"DELETE FROM messages WHERE channel_id = " + p,
			"DELETE FROM task_revision_maps" + mine,
			"DELETE FROM task_revisions" + mine,
			"DELETE FROM tasks WHERE channel_id = " + p + " AND parent_id IS NOT NULL",
			"DELETE FROM tasks WHERE channel_id = " + p,
		} {
			ownerExec(t, env, q, ch)
		}
	})
	return ch
}

// actor reads the writer's stored row; its charge accepts everything.
func actor(t *testing.T, env *storetest.Env, a fixture.Agent) Actor {
	t.Helper()
	v, err := idrow.View(t.Context(), env.DB.SQL(), env.DB.Dialect(), a.ID)
	check(t, err)
	return Actor{Sender: v, Charge: func(int64) error { return nil }}
}

// inTx runs one write as a handler does: under the writer's identity row lock.
func inTx(ctx context.Context, env *storetest.Env, who access.IdentityView, write func(tx *sql.Tx) (Item, error)) (Item, error) {
	var out Item
	err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, env.DB.Dialect(), who.ID()); err != nil {
			return err
		}
		var err error
		out, err = write(tx)
		return err
	})
	return out, err
}

func create(t *testing.T, env *storetest.Env, list int64, a Actor, n NewTask) (Item, error) {
	t.Helper()
	return inTx(t.Context(), env, a.Sender, func(tx *sql.Tx) (Item, error) {
		return newStore(env).Create(t.Context(), tx, list, a, n)
	})
}

func patch(t *testing.T, env *storetest.Env, list, id int64, a Actor, p Patch) (Item, error) {
	t.Helper()
	return inTx(t.Context(), env, a.Sender, func(tx *sql.Tx) (Item, error) {
		return newStore(env).Update(t.Context(), tx, list, id, a, p)
	})
}

func claimIt(ctx context.Context, env *storetest.Env, list, id int64, a Actor, until *time.Time) (Item, error) {
	return inTx(ctx, env, a.Sender, func(tx *sql.Tx) (Item, error) {
		return newStore(env).Claim(ctx, tx, list, id, a, until)
	})
}

func releaseIt(t *testing.T, env *storetest.Env, list, id int64, a Actor) (Item, error) {
	t.Helper()
	return inTx(t.Context(), env, a.Sender, func(tx *sql.Tx) (Item, error) {
		return newStore(env).Release(t.Context(), tx, list, id, a)
	})
}
