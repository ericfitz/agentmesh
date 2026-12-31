//go:build store

package delivery_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

func inboxStore(db *store.DB, enabled bool) *delivery.Store {
	return delivery.NewStore(db, channels.NewStore(db), delivery.Options{Inboxes: enabled})
}

func TestRule_channel_06_BackfillAtStart(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		db := env.DB
		d := db.Dialect()
		off := inboxStore(db, false)
		ids := identities.NewStore(db, identities.Seams{Inbox: off})
		var owners [3]int64
		for i := range owners {
			if err := db.InTx(ctx, func(tx *sql.Tx) error {
				v, _, err := ids.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("missing"), Kind: access.Agent})
				owners[i] = v.ID()
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.SQL().ExecContext(ctx, "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+d.Placeholder(1), owners[2]); err != nil {
			t.Fatal(err)
		}
		if n, err := off.BackfillInboxes(ctx); err != nil || n != 0 {
			t.Fatalf("disabled: %d, %v", n, err)
		}

		other := env.SecondPool(t)
		other.SQL().SetMaxOpenConns(1)
		if err := other.SQL().PingContext(ctx); err != nil {
			t.Fatal(err)
		}
		reached, release := hook.Pause(t, "delivery.backfill.after_lock")
		defer release()
		first, second := make(chan error, 1), make(chan error, 1)
		var a, b int
		go func() { n, err := inboxStore(db, true).BackfillInboxes(ctx); a = n; first <- err }()
		select {
		case <-reached:
		case err := <-first:
			t.Fatalf("finished before locking: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		go func() { n, err := inboxStore(other, true).BackfillInboxes(ctx); b = n; second <- err }()
		env.WaitForLockWaiter(t, second)
		release()
		err1, err2 := <-first, <-second
		if err1 != nil || err2 != nil || a+b != 2 {
			t.Fatalf("overlapping runs: (%d,%v), (%d,%v)", a, err1, b, err2)
		}
		if n, err := inboxStore(db, true).BackfillInboxes(ctx); err != nil || n != 0 {
			t.Fatalf("restart: %d, %v", n, err)
		}
		for i, id := range owners {
			var total, subscriptions int
			if err := db.SQL().QueryRowContext(ctx, "SELECT COUNT(*), COUNT(s.identity_id) FROM channels c LEFT JOIN subscriptions s ON s.channel_id=c.id AND s.identity_id=c.owner_id AND s.start_seq=0 WHERE c.kind='inbox' AND c.owner_id="+d.Placeholder(1), id).Scan(&total, &subscriptions); err != nil {
				t.Fatal(err)
			}
			want := 1
			if i == 2 {
				want = 0
			}
			if total != want || subscriptions != want {
				t.Fatalf("owner %d: %d inboxes, %d subscriptions, want %d", id, total, subscriptions, want)
			}
		}
		var server int
		if err := db.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM channels c JOIN identities i ON i.id=c.owner_id WHERE i.kind='server'").Scan(&server); err != nil || server != 0 {
			t.Fatalf("server inboxes: %d, %v", server, err)
		}
	})
}

// Another replica's first bootstrap apply can hold the row far longer than a
// request's lock wait: startup outwaits it.
func TestBackfill_OutwaitsBootstrap(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		lockWait, hold := 400*time.Millisecond, 1500*time.Millisecond
		if env.Engine == dialect.Oracle {
			lockWait, hold = time.Second, 4*time.Second
		}
		defer store.SetLockWaitForTest(lockWait)()
		other := env.SecondPool(t)
		tx, err := env.DB.SQL().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if err := locks.Acquire(ctx, tx, env.DB.Dialect(), "bootstrap", store.LockWait); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, err := inboxStore(other, true).BackfillInboxes(ctx); done <- err }()
		select {
		case err := <-done:
			t.Fatalf("backfill ended while the row was held: %v", err)
		case <-time.After(hold): // past 3x the overridden LockWait it once gave up after
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
