//go:build store

package delivery_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func subscriptions(db *store.DB) *delivery.Store {
	return delivery.NewStore(db, channels.NewStore(db), delivery.Options{Inboxes: true, SessionRetention: time.Hour})
}

func subscribe(ctx context.Context, db *store.DB, who, ch int64, oldest bool) (sub delivery.Subscription, created bool, err error) {
	err = db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, db.Dialect(), who); err != nil {
			return err
		}
		var e error
		sub, created, e = subscriptions(db).Subscribe(ctx, tx, who, ch, oldest)
		return e
	})
	return
}

func unsubscribe(ctx context.Context, db *store.DB, who, ch int64) (removed bool, err error) {
	err = db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, db.Dialect(), who); err != nil {
			return err
		}
		var e error
		removed, e = subscriptions(db).Unsubscribe(ctx, tx, who, ch)
		return e
	})
	return
}

func advanceCommitOrder(t *testing.T, db *store.DB) int64 {
	t.Helper()
	ctx := t.Context()
	var seq int64
	if err := db.InTx(ctx, func(tx *sql.Tx) error {
		var e error
		seq, _, e = counters.NextSeq(ctx, tx, db.Dialect(), store.LockWait)
		return e
	}); err != nil {
		t.Fatal(err)
	}

	if seq <= 0 {
		t.Fatalf("committed sequence %d", seq)
	}
	return seq
}

func TestRule_delivery_11_Subscribe(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		seq := advanceCommitOrder(t, db)
		for _, oldest := range []bool{false, true} {
			sub, created, err := subscribe(ctx, db, a.ID, ch, oldest)
			want := seq
			if oldest {
				want = 0
			}
			if err != nil || !created || sub.ID <= 0 || sub.StartSeq != want || sub.AckedSeq != nil || sub.ChannelID != ch || sub.IdentityID != a.ID || sub.CreatedAt.IsZero() {
				t.Fatalf("subscribe oldest=%v: %+v, created=%v, %v", oldest, sub, created, err)
			}
			again, created, err := subscribe(ctx, db, a.ID, ch, !oldest)
			if err != nil || created || again != sub {
				t.Fatalf("repeated: %+v, created=%v, %v", again, created, err)
			}
			if ok, err := subscriptions(db).IsSubscribed(ctx, db.SQL(), a.ID, ch); err != nil || !ok {
				t.Fatalf("subscribed=%v, %v", ok, err)
			}
			if ok, err := unsubscribe(ctx, db, a.ID, ch); err != nil || !ok {
				t.Fatalf("removed=%v, %v", ok, err)
			}
		}
	})
}

// Use the database clock for lease boundaries on both engines.
func insertSession(t *testing.T, env *storetest.Env, who int64, lease time.Duration, closed bool) int64 {
	t.Helper()
	d := env.DB.Dialect()
	p := d.Placeholder
	end := "NULL"
	if closed {
		end = d.Now()
	}
	stmt := "INSERT INTO sessions (identity_id,display_name,resume_hash,opened_at,lease_expires_at,closed_at,next_batch_no,last_acked_batch,watch_generation) VALUES (" +
		p(1) + "," + p(2) + "," + p(3) + "," + d.Now() + "," + d.NowPlusMillis(p(4)) + "," + end + ",1,0,0)"
	id, err := d.InsertReturningID(t.Context(), env.DB.SQL(), stmt, who, env.Unique("session"), env.Unique("hash"), lease.Milliseconds())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRule_delivery_13_Unsubscribe(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		a, b := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		seq := advanceCommitOrder(t, db)
		live := insertSession(t, env, a.ID, time.Hour, false)
		lapsed := insertSession(t, env, a.ID, -time.Minute, false)
		insertSession(t, env, a.ID, -2*time.Hour, false)
		insertSession(t, env, a.ID, time.Hour, true)
		insertSession(t, env, b.ID, time.Hour, false)
		sub, created, err := subscribe(ctx, db, a.ID, ch, false)
		if err != nil || !created || sub.StartSeq != seq {
			t.Fatalf("subscribe: %+v, want seq %d, created=%v, %v", sub, seq, created, err)
		}
		checkCursors := func(s delivery.Subscription, want int) {
			t.Helper()
			p := db.Dialect().Placeholder
			var count, correct int
			if err := db.SQL().QueryRowContext(ctx, "SELECT COUNT(*),COUNT(CASE WHEN session_id IN ("+p(1)+","+p(2)+") AND seq="+p(3)+" THEN 1 END) FROM cursors WHERE subscription_id="+p(4), live, lapsed, s.StartSeq, s.ID).Scan(&count, &correct); err != nil || count != want || correct != want {
				t.Fatalf("subscription %d: got %d cursors, %d correct, want %d: %v", s.ID, count, correct, want, err)
			}
		}
		checkCursors(sub, 2)
		for _, want := range []bool{true, false} {
			if removed, err := unsubscribe(ctx, db, a.ID, ch); err != nil || removed != want {
				t.Fatalf("unsubscribe=%v, want %v: %v", removed, want, err)
			}
			checkCursors(sub, 0)
		}
		next, created, err := subscribe(ctx, db, a.ID, ch, true)
		if err != nil || !created || next.ID == sub.ID || next.StartSeq != 0 {
			t.Fatalf("resubscribe: %+v, %v", next, err)
		}
		checkCursors(next, 2)
		if removed, err := unsubscribe(ctx, db, a.ID, a.InboxID); !errors.Is(err, delivery.ErrOwnInbox) || removed {
			t.Fatalf("own inbox removed=%v: %v", removed, err)
		}
	})
}

func TestSubscribe_ConcurrentSame(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		other := env.SecondPool(t)
		other.SQL().SetMaxOpenConns(1)
		if err := other.SQL().PingContext(ctx); err != nil {
			t.Fatal(err)
		}
		reached, release := hook.Pause(t, "delivery.subscribe.before_channel_lock")
		defer release()
		var x, y delivery.Subscription
		var firstCreated, secondCreated bool
		first, second := make(chan error, 1), make(chan error, 1)
		go func() { var err error; x, firstCreated, err = subscribe(ctx, env.DB, a.ID, ch, false); first <- err }()
		select {
		case <-reached:
		case err := <-first:
			t.Fatalf("before lock: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		go func() { var err error; y, secondCreated, err = subscribe(ctx, other, a.ID, ch, true); second <- err }()
		env.WaitForLockWaiter(t, second)
		release()
		e1, e2 := <-first, <-second
		if e1 != nil || e2 != nil || !firstCreated || secondCreated || x.ID <= 0 || x != y {
			t.Fatalf("first=%+v %v %v second=%+v %v %v", x, firstCreated, e1, y, secondCreated, e2)
		}
	})
}

func TestSubscribe_ChannelHiddenMeanwhile(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		session := insertSession(t, env, a.ID, time.Hour, false)
		other := env.SecondPool(t)
		reached, release := hook.Pause(t, "delivery.subscribe.before_channel_lock")
		defer release()
		done := make(chan error, 1)
		go func() { _, _, err := subscribe(ctx, env.DB, a.ID, ch, false); done <- err }()
		select {
		case <-reached:
		case err := <-done:
			t.Fatalf("before lock: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		s := channels.NewStore(other)
		if err := other.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := s.LockLive(ctx, tx, ch); err != nil {
				return err
			}
			return s.Hide(ctx, tx, ch)
		}); err != nil {
			t.Fatal(err)
		}
		release()
		if err := <-done; !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("got %v", err)
		}
		if ok, err := subscriptions(env.DB).IsSubscribed(ctx, env.DB.SQL(), a.ID, ch); ok || err != nil {
			t.Fatalf("subscription %v %v", ok, err)
		}
		var n int
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM cursors WHERE session_id="+env.DB.Dialect().Placeholder(1), session).Scan(&n); err != nil || n != 0 {
			t.Fatalf("cursors=%d %v", n, err)
		}
	})
}
