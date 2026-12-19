//go:build store

package delivery_test

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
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
	db, ctx := env.DB, t.Context()
	d := db.Dialect()
	p := d.Placeholder
	if err := db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, d, who); err != nil {
			return err
		}
		// Each doubling uses the previous rows' distinct IDs and a new prefix.
		//nolint:gosec // Fixed fields, dialect expressions and bound values.
		duplicate := "INSERT INTO sessions (identity_id,display_name,resume_hash,opened_at,lease_expires_at,next_batch_no,last_acked_batch,pending_batch_no,watch_generation)" +
			" SELECT identity_id," + p(1) + "||CAST(id AS VARCHAR(20))," + p(2) + "||CAST(id AS VARCHAR(20))," + d.NowPlusMillis(p(3)) + "," + d.NowPlusMillis(p(4)) +
			",next_batch_no,last_acked_batch,pending_batch_no,watch_generation FROM sessions WHERE identity_id=" + p(5)
		for n := 1; n < total; n *= 2 {
			prefix := fmt.Sprintf("lapsed-%d-", n)
			if err := seedRows(ctx, tx, int64(n), duplicate, prefix, prefix, (-10 * time.Minute).Milliseconds(), (-5 * time.Minute).Milliseconds(), who); err != nil {
				return err
			}
		}
		sub := r.subs[0]
		rows := int64(total - 1)
		//nolint:gosec // Fixed identifiers and placeholders only.
		cursors := "INSERT INTO cursors (session_id,subscription_id,seq) SELECT id," + p(1) + ",0 FROM sessions WHERE identity_id=" + p(2) + " AND id<>" + p(3)
		if err := seedRows(ctx, tx, rows, cursors, sub.ID, who, id); err != nil {
			return err
		}
		//nolint:gosec // Fixed identifiers and placeholders only.
		items := "INSERT INTO batch_items (session_id,seq,channel_id) SELECT id," + p(1) + "," + p(2) + " FROM sessions WHERE identity_id=" + p(3) + " AND id<>" + p(4)
		if err := seedRows(ctx, tx, rows, items, seq, sub.ChannelID, who, id); err != nil {
			return err
		}
		//nolint:gosec // Fixed identifiers and placeholders only.
		ends := "INSERT INTO batch_channels (session_id,subscription_id,channel_id,end_seq) SELECT id," + p(1) + "," + p(2) + "," + p(3) + " FROM sessions WHERE identity_id=" + p(4) + " AND id<>" + p(5)
		return seedRows(ctx, tx, rows, ends, sub.ID, sub.ChannelID, seq, who, id)
	}); err != nil {
		t.Fatal(db.Describe("seed lapsed sessions for retirement", err))
	}
	return who
}

// Measure from the start of delivery cleanup through commit, on a
// connection that has already executed the same statement shapes.
func TestOnRetire_ExchangeCount(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		cfg := env.Config
		cfg.MaxOpenConns, cfg.MaxIdleConns = 1, 1
		ctx := t.Context()
		var counter storetest.ExchangeCounter
		db, err := store.OpenForTest(ctx, cfg, counter.Wrap)
		if err != nil {
			t.Fatal(env.DB.Describe("open retirement pool", err))
		}
		t.Cleanup(func() { _ = db.Close() })
		retireDelivery(t, db, retiringOwner(t, env, 1))
		want := int64(16)
		if env.Engine == dialect.Oracle {
			want = 23
		}
		for _, n := range []int{1, 4096} {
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
			startTurns := counter.Count()
			start := time.Now()
			if err := sessionStore(db, 100).OnRetire(ctx, tx, who); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(db.Describe("commit retirement", err))
			}
			elapsed, turns := time.Since(start), counter.Count()-startTurns
			t.Logf("sessions=%d lapsed=%d exchanges=%d through_commit=%v", n, n-1, turns, elapsed)
			checkRetiredRows(t, env.DB, who, n)
			before.watch++
			if countsForRetire(t, env.DB) != before {
				t.Fatal("retirement must bump only watch, once")
			}
			var changed int
			if err := env.DB.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE identity_id="+db.Dialect().Placeholder(1)+" AND watch_generation=1", who).Scan(&changed); err != nil || changed != n {
				t.Fatalf("changed generations %d, want %d", changed, n)
			}
			if turns != want {
				t.Fatalf("retiring %d sessions took %d exchanges, want %d", n, turns, want)
			}
		}
	})
}
