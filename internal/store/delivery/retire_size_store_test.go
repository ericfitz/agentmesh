//go:build store

package delivery_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Copy one pending delivery into lapsed sessions without opening them
// one by one. The original session is the identity's sole live session.
func retiringOwner(t *testing.T, env *storetest.Env, total int) int64 {
	t.Helper()
	r := newReceiver(t, env, 1)
	who, id := r.caller.IdentityID(), r.session.View.ID()
	seq := r.send(t, 0, nil, "", "pending")
	checkMessages(t, r.receive(t, r.params(1, "")), seq)
	fixture.MoveSessionLease(t, env, id, time.Hour)
	if total == 1 {
		return who
	}
	// The plan noise seed needs exactly 100 subscriptions. At the cap
	// include all 100 chat subscriptions plus the implicit inbox.
	extra := 98
	if total == 200 {
		extra = 99
	}
	r.grow(t, seq, 1, 100)
	fixture.FillLapsed(t, env, who, total)
	db, ctx := env.DB, t.Context()
	d := db.Dialect()
	p := d.Placeholder
	prefix := "general/" + env.Unique("cap") + "-"
	if err := db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, d, who); err != nil {
			return err
		}
		if err := r.seedSubscriptions(ctx, tx, prefix, seq, int64(extra)); err != nil {
			return err
		}
		sub := r.subs[0]
		rows := int64(total - 1)
		//nolint:gosec // Fixed identifiers and placeholders only.
		cursors := "INSERT INTO cursors (session_id,subscription_id,seq) SELECT s.id,b.id,0 FROM sessions s JOIN subscriptions b ON b.identity_id=s.identity_id WHERE s.identity_id=" + p(1) + " AND NOT EXISTS (SELECT 1 FROM cursors c WHERE c.session_id=s.id AND c.subscription_id=b.id)"
		if err := seedRows(ctx, tx, int64(total*(extra+2)-2), cursors, who); err != nil {
			return err
		}
		if err := seedRows(ctx, tx, rows, "UPDATE sessions SET pending_batch_no=1,next_batch_no=2 WHERE identity_id="+p(1)+" AND id<>"+p(2), who, id); err != nil {
			return err
		}
		//nolint:gosec // Fixed identifiers and placeholders only.
		items := "INSERT INTO batch_items (session_id,seq,channel_id) SELECT id," + p(1) + "," + p(2) + " FROM sessions WHERE identity_id=" + p(3) + " AND id<>" + p(4)
		if err := seedRows(ctx, tx, rows, items, seq, sub.ChannelID, who, id); err != nil {
			return err
		}
		//nolint:gosec // Fixed identifiers and placeholders only.
		ends := "INSERT INTO batch_channels (session_id,subscription_id,channel_id,end_seq) SELECT id," + p(1) + "," + p(2) + "," + p(3) + " FROM sessions WHERE identity_id=" + p(4) + " AND id<>" + p(5)
		if err := seedRows(ctx, tx, rows, ends, sub.ID, sub.ChannelID, seq, who, id); err != nil || total != 200 {
			return err
		}
		// Fill every pending batch to 100 items. Charge a channel row
		// for every subscription, including progress without an item.
		//nolint:gosec // Fixed identifiers and placeholders only.
		moreItems := "INSERT INTO batch_items (session_id,seq,channel_id) SELECT s.id,m.seq,m.channel_id FROM sessions s CROSS JOIN messages m WHERE s.identity_id=" + p(1) + " AND m.seq BETWEEN " + p(2) + " AND " + p(3)
		if err := seedRows(ctx, tx, int64(total*99), moreItems, who, seq+1, seq+99); err != nil {
			return err
		}
		//nolint:gosec // Fixed identifiers and placeholders only.
		moreEnds := "INSERT INTO batch_channels (session_id,subscription_id,channel_id,end_seq) SELECT s.id,b.id,b.channel_id," + p(1) + " FROM sessions s JOIN subscriptions b ON b.identity_id=s.identity_id WHERE s.identity_id=" + p(2) + " AND b.id<>" + p(3)
		return seedRows(ctx, tx, int64(total*100), moreEnds, seq+99, who, sub.ID)
	}); err != nil {
		t.Fatal(db.Describe("seed lapsed sessions for retirement", err))
	}
	return who
}

func expireSessions(t *testing.T, env *storetest.Env, who int64) {
	t.Helper()
	d := env.DB.Dialect()
	//nolint:gosec // Dialect clock and placeholders only.
	expire := "UPDATE sessions SET lease_expires_at=" + d.NowPlusMillis(d.Placeholder(1)) + " WHERE identity_id=" + d.Placeholder(2)
	if _, err := env.Owner.ExecContext(t.Context(), expire, (-2 * time.Hour).Milliseconds(), who); err != nil {
		t.Fatal(env.DB.Describe("expire", err))
	}
}

// Opening over expired sessions closes them and cleans their rows; retiring an
// identity closes its sessions and bumps only watch.
func TestOnRetire_Cleanup(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		db := env.DB
		who := retiringOwner(t, env, 200)
		d := db.Dialect()
		expireSessions(t, env, who)
		opened := openFor(t, db, sessionStore(db, 100), who, delivery.OpenParams{})
		for _, table := range []string{"cursors", "batch_channels", "batch_items"} {
			var left int
			//nolint:gosec // Fixed tables above, bound identity and new session.
			q := "SELECT COUNT(*) FROM " + table + " c JOIN sessions s ON s.id=c.session_id WHERE s.identity_id=" + d.Placeholder(1) + " AND s.id<>" + d.Placeholder(2)
			if err := db.SQL().QueryRowContext(ctx, q, who, opened.View.ID()).Scan(&left); err != nil || left != 0 {
				t.Fatalf("expired %s remaining: %d", table, left)
			}
		}
		var closed int
		if err := db.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE identity_id="+d.Placeholder(1)+" AND closed_at IS NOT NULL AND pending_batch_no IS NULL", who).Scan(&closed); err != nil || closed != 200 {
			t.Fatalf("closed %d, want 200", closed)
		}
		for _, n := range []int{1, 200} {
			who := retiringOwner(t, env, n)
			before := countsForRetire(t, env.DB)
			tx, err := db.SQL().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(db.Describe("begin measured retirement", err))
			}
			defer func() { _ = tx.Rollback() }()
			if err := markRetired(ctx, db, tx, who); err != nil {
				t.Fatal(err)
			}
			if err := sessionStore(db, 100).OnRetire(ctx, tx, who); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(db.Describe("commit retirement", err))
			}
			checkRetiredRows(t, env.DB, who, n)
			before.watch++
			if countsForRetire(t, env.DB) != before {
				t.Fatal("retirement must bump only watch, once")
			}
			var changed int
			if err := env.DB.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE identity_id="+db.Dialect().Placeholder(1)+" AND watch_generation=1", who).Scan(&changed); err != nil || changed != n {
				t.Fatalf("changed generations %d, want %d", changed, n)
			}
		}
	})
}
