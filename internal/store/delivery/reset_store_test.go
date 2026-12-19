//go:build store

package delivery_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func resetDelivery(ctx context.Context, db *store.DB, who int64, after func() error) error {
	return db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, db.Dialect(), who); err != nil {
			return err
		}
		if err := sessionStore(db, 100).OnCredentialReset(ctx, tx, who); err != nil {
			return err
		}
		if after != nil {
			return after()
		}
		return nil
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

// At the 250 cap a reset frees open_session, an old session id is not
// resumable, and no child rows remain for the ended sessions.
func TestOnCredentialReset_EndsAllSessions(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db, ctx := env.DB, t.Context()
		r := newReceiver(t, env, 1)
		who := r.caller.IdentityID()
		s := sessionStore(db, 100)
		first := r.send(t, 0, nil, "", "pending")
		checkMessages(t, r.receive(t, r.params(20, "")), first)
		seedPending(t, db, r.session.View.ID())
		fixture.FillLapsed(t, env, who, 250)
		refusedOpen(t, env, s, who, delivery.OpenParams{})
		gen, _ := r.watchState(t)
		before := countsForRetire(t, db)

		if err := resetDelivery(ctx, db, who, nil); err != nil {
			t.Fatal(err)
		}
		p := db.Dialect().Placeholder(1)
		if n := countRows(t, db, "SELECT COUNT(*) FROM sessions WHERE closed_at IS NULL AND identity_id="+p, who); n != 0 {
			t.Fatalf("%d sessions left unclosed", n)
		}
		sessions := "(SELECT id FROM sessions WHERE identity_id=" + p + ")"
		for _, table := range []string{"cursors", "batch_items", "batch_channels"} {
			if n := countRows(t, db, "SELECT COUNT(*) FROM "+table+" WHERE session_id IN "+sessions, who); n != 0 {
				t.Fatalf("%s kept %d rows of ended sessions", table, n)
			}
		}
		if n := countRows(t, db, "SELECT COUNT(*) FROM subscriptions WHERE identity_id="+p, who); n != 1 {
			t.Fatalf("reset changed subscriptions: %d", n)
		}
		after := countsForRetire(t, db)
		if after.watch != before.watch+1 || after.seq != before.seq || after.messages != before.messages {
			t.Fatalf("counters %+v, want only watch+1 from %+v", after, before)
		}
		if g, _ := r.watchState(t); g != gen+1 {
			t.Fatal("ended session's watch generation did not move")
		}
		// The cap is free again, and the old session id cannot be resumed.
		fresh := openFor(t, db, s, who, delivery.OpenParams{ResumeToken: r.session.ResumeToken})
		if fresh.Resumed || fresh.View.ID() == r.session.View.ID() {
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
			if err := resetDelivery(t.Context(), db, who, nil); err != nil {
				t.Fatal(err)
			}
			if countsForRetire(t, db) != before {
				t.Fatal("a reset without sessions moved a counter")
			}
		}
		checkInboxLive(t, db, owner.InboxID)
	})
}

// A failure while ending sessions, or later in the transaction, leaves every
// session, child row and counter as it was.
func TestOnCredentialReset_RollsBack(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db := env.DB
		r := newReceiver(t, env, 1)
		who := r.caller.IdentityID()
		checkMessages(t, r.receive(t, r.params(20, "")), r.send(t, 0, nil, "", "pending"))
		seedPending(t, db, r.session.View.ID())
		before := countsForRetire(t, db)
		later := errors.New("later step failed")
		if err := resetDelivery(t.Context(), db, who, func() error { return later }); !errors.Is(err, later) {
			t.Fatalf("got %v", err)
		}
		fixture.FillLapsed(t, env, who, 251)
		if err := resetDelivery(t.Context(), db, who, nil); err == nil {
			t.Fatal("reset over the cap succeeded")
		}
		p := db.Dialect().Placeholder(1)
		if n := countRows(t, db, "SELECT COUNT(*) FROM sessions WHERE closed_at IS NULL AND identity_id="+p, who); n != 251 {
			t.Fatalf("%d sessions unclosed, want 251", n)
		}
		checkPending(t, db, r.session.View.ID(), 1)
		if countsForRetire(t, db) != before {
			t.Fatal("a failed reset moved a counter")
		}
	})
}

func checkInboxLive(t *testing.T, db *store.DB, id int64) {
	t.Helper()
	if n := countRows(t, db, "SELECT COUNT(*) FROM channels WHERE live_name IS NOT NULL AND id="+db.Dialect().Placeholder(1), id); n != 1 {
		t.Fatal("reset hid the inbox")
	}
}
