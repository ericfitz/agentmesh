//go:build store

package delivery_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func resetDelivery(ctx context.Context, db *store.DB, who int64) error {
	return db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, db.Dialect(), who); err != nil {
			return err
		}
		return sessionStore(db, 100).OnCredentialReset(ctx, tx, who)
	})
}

func countRows(t *testing.T, db *store.DB, q string, who int64) int {
	t.Helper()
	var n int
	if err := db.SQL().QueryRowContext(t.Context(), q, who).Scan(&n); err != nil {
		t.Fatal(db.Describe("test: count", err))
	}
	return n
}

func generation(t *testing.T, db *store.DB, session int64) int64 {
	t.Helper()
	var g int64
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT watch_generation FROM sessions WHERE id="+db.Dialect().Placeholder(1), session).Scan(&g); err != nil {
		t.Fatal(db.Describe("test: generation", err))
	}
	return g
}

// At the 200 cap a reset frees open_session, and an old session id is not
// resumable.
func TestOnCredentialReset_EndsAllSessions(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db, ctx := env.DB, t.Context()
		a := fixture.NewAgent(t, env)
		s := sessionStore(db, 100)
		old := openFor(t, db, s, a.ID, delivery.OpenParams{})
		id := old.View.ID()
		seedPending(t, db, id)
		fixture.FillLapsed(t, env, a.ID, 200)
		refusedOpen(t, env, s, a.ID, delivery.OpenParams{})
		gen := generation(t, db, id)
		before := countsForRetire(t, db)
		checkPending(t, db, id, 1)
		subsQ := "SELECT COUNT(*) FROM subscriptions WHERE identity_id=" + db.Dialect().Placeholder(1)
		subs := countRows(t, db, subsQ, a.ID)
		if subs == 0 {
			t.Fatal("fixture has no subscription to preserve")
		}

		if err := resetDelivery(ctx, db, a.ID); err != nil {
			t.Fatal(err)
		}
		if n := countRows(t, db, "SELECT COUNT(*) FROM sessions WHERE closed_at IS NULL AND identity_id="+db.Dialect().Placeholder(1), a.ID); n != 0 {
			t.Fatalf("%d sessions left unclosed", n)
		}
		// Reset ends sessions and their batch state, but keeps subscriptions
		// (ports.CredentialResetter).
		checkPending(t, db, id, 0)
		if n := countRows(t, db, subsQ, a.ID); n != subs {
			t.Fatalf("%d subscriptions after reset, want %d", n, subs)
		}
		after := countsForRetire(t, db)
		if after.watch != before.watch+1 || after.seq != before.seq || after.messages != before.messages {
			t.Fatalf("counters %+v, want only watch+1 from %+v", after, before)
		}
		if generation(t, db, id) != gen+1 {
			t.Fatal("ended session's watch generation did not move")
		}
		// The cap is free again, and the old session id cannot be resumed.
		fresh := openFor(t, db, s, a.ID, delivery.OpenParams{ResumeToken: old.ResumeToken})
		if fresh.Resumed || fresh.View.ID() == id {
			t.Fatal("an ended session was resumed")
		}
	})
}

func TestOnCredentialReset_NoOpenSession(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db := env.DB
		owner := fixture.NewAgent(t, env)
		unused := storetest.SeedIdentity(t, env, env.Unique("unused"), access.Agent, false)
		for _, who := range []int64{owner.ID, unused} {
			before := countsForRetire(t, db)
			if err := resetDelivery(t.Context(), db, who); err != nil {
				t.Fatal(err)
			}
			if countsForRetire(t, db) != before {
				t.Fatal("a reset without sessions moved a counter")
			}
		}
	})
}

// Over the cap the reset fails and changes nothing.
func TestOnCredentialReset_OverflowRollsBack(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db := env.DB
		a := fixture.NewAgent(t, env)
		old := openFor(t, db, sessionStore(db, 100), a.ID, delivery.OpenParams{})
		seedPending(t, db, old.View.ID())
		fixture.FillLapsed(t, env, a.ID, 201)
		before := countsForRetire(t, db)
		if err := resetDelivery(t.Context(), db, a.ID); err == nil {
			t.Fatal("reset over the cap succeeded")
		}
		if n := countRows(t, db, "SELECT COUNT(*) FROM sessions WHERE closed_at IS NULL AND identity_id="+db.Dialect().Placeholder(1), a.ID); n != 201 {
			t.Fatalf("%d sessions unclosed, want 201", n)
		}
		checkPending(t, db, old.View.ID(), 1)
		if countsForRetire(t, db) != before {
			t.Fatal("a failed reset moved a counter")
		}
	})
}
