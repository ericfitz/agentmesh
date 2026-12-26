//go:build store

package delivery_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func subscriptions(db *store.DB) *delivery.Store {
	return subscriptionStore(db, 10)
}

func subscriptionStore(db *store.DB, limit int) *delivery.Store {
	return delivery.NewStore(db, channels.NewStore(db), delivery.Options{Inboxes: true, SessionRetention: time.Hour, MaxSubscriptionsPerIdentity: limit})
}

func subscribe(ctx context.Context, db *store.DB, who, ch int64, oldest bool) (delivery.Subscription, bool, error) {
	return subscribeWithLimit(ctx, db, who, ch, oldest, 10)
}

func subscribeWithLimit(ctx context.Context, db *store.DB, who, ch int64, oldest bool, limit int) (sub delivery.Subscription, created bool, err error) {
	err = db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, db.Dialect(), who); err != nil {
			return err
		}
		hook.Reach(ctx, "delivery.subscribe.before_channel_lock")
		l, e := subscriptionStore(db, limit).LockSubscription(ctx, tx, who, ch)
		if e == nil {
			sub, created, e = l.Subscribe(ctx, oldest)
		}
		return e
	})
	return
}

func unsubscribe(ctx context.Context, db *store.DB, who, ch int64) (removed bool, err error) {
	err = db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, db.Dialect(), who); err != nil {
			return err
		}
		l, e := subscriptions(db).LockSubscription(ctx, tx, who, ch)
		if e == nil {
			removed, e = l.Unsubscribe(ctx)
		}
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
		seq, _, e = counters.NextSeq(ctx, tx, db.Dialect(), 1, store.LockWait)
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
			if ok, err := channels.NewStore(db).IsSubscribed(ctx, db.SQL(), a.ID, ch); err != nil || !ok {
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

func TestRule_delivery_45_SubscriptionCap(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		a := fixture.NewAgent(t, env)
		other := fixture.NewAgent(t, env)
		// One own inbox plus one other inbox. Only the latter counts.
		first, created, err := subscribeWithLimit(ctx, db, a.ID, other.InboxID, true, 1)
		if err != nil || !created {
			t.Fatalf("other inbox: created=%v, %v", created, err)
		}
		again, created, err := subscribeWithLimit(ctx, db, a.ID, other.InboxID, false, 1)
		if err != nil || created || again != first {
			t.Fatalf("repeat at limit: %+v, %v, %v", again, created, err)
		}
		ch := fixture.NewChannel(t, env, a)
		if _, created, err := subscribeWithLimit(ctx, db, a.ID, ch, false, 1); created || !errors.Is(err, delivery.ErrSubscriptionLimit) {
			t.Fatalf("over limit: created=%v, %v", created, err)
		}
		if ok, err := channels.NewStore(db).IsSubscribed(ctx, db.SQL(), a.ID, ch); ok || err != nil {
			t.Fatalf("refused channel subscribed=%v, %v", ok, err)
		}
		if removed, err := unsubscribe(ctx, db, a.ID, other.InboxID); !removed || err != nil {
			t.Fatalf("unsubscribe: removed=%v, %v", removed, err)
		}
		if _, created, err := subscribeWithLimit(ctx, db, a.ID, ch, false, 1); err != nil || !created {
			t.Fatalf("free slot: created=%v, %v", created, err)
		}
	})
}

// A replica can see no inbox before the first enabled startup. Reserving
// one subscription for an owner by subtracting one would over-admit here.
func TestSubscriptionCap_WithoutInbox(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		ids := identities.NewStore(db, identities.Seams{Inbox: inboxStore(db, false)})
		var who int64
		if err := db.InTx(ctx, func(tx *sql.Tx) error {
			v, _, err := ids.Create(ctx, tx, identities.NewIdentity{Name: env.Unique("noinbox"), Kind: access.Agent})
			who = v.ID()
			return err
		}); err != nil {
			t.Fatal(err)
		}
		creator := fixture.NewAgent(t, env)
		x, y := fixture.NewChannel(t, env, creator), fixture.NewChannel(t, env, creator)
		if _, created, err := subscribeWithLimit(ctx, db, who, x, true, 1); err != nil || !created {
			t.Fatalf("first: created=%v, %v", created, err)
		}
		checkFull := func() {
			t.Helper()
			if _, created, err := subscribeWithLimit(ctx, db, who, y, true, 1); !errors.Is(err, delivery.ErrSubscriptionLimit) || created {
				t.Fatalf("extra: created=%v, %v", created, err)
			}
		}
		checkFull()
		// Backfilling an exempt inbox still works when every slot is taken.
		if n, err := inboxStore(db, true).BackfillInboxes(ctx); err != nil || n < 1 {
			t.Fatalf("backfilled %d inboxes: %v", n, err)
		}
		var n int
		if err := db.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM subscriptions s JOIN channels c ON c.id=s.channel_id WHERE c.owner_id=s.identity_id AND s.identity_id="+db.Dialect().Placeholder(1), who).Scan(&n); err != nil || n != 1 {
			t.Fatalf("owner subscriptions=%d: %v", n, err)
		}
		checkFull()
	})
}

func TestSubscriptionCap_DeletedChannelFreesSlot(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		a := fixture.NewAgent(t, env)
		x, y := fixture.NewChannel(t, env, a), fixture.NewChannel(t, env, a)
		if _, created, err := subscribeWithLimit(ctx, db, a.ID, x, true, 1); err != nil || !created {
			t.Fatalf("first: created=%v, %v", created, err)
		}
		if _, created, err := subscribeWithLimit(ctx, db, a.ID, y, true, 1); !errors.Is(err, delivery.ErrSubscriptionLimit) || created {
			t.Fatalf("before deletion: created=%v, %v", created, err)
		}
		ch := channels.NewStore(db)
		if err := db.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := ch.LockLive(ctx, tx, x); err != nil {
				return err
			}
			return ch.Hide(ctx, tx, x)
		}); err != nil {
			t.Fatal(err)
		}
		// Hide leaves data for a later purge. The caller cannot use unsubscribe
		// to remove it and should not have to wait for maintenance (channel-12).
		if _, err := unsubscribe(ctx, db, a.ID, x); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("unsubscribe from deleted channel: %v", err)
		}
		if _, created, err := subscribeWithLimit(ctx, db, a.ID, y, true, 1); err != nil || !created {
			t.Fatalf("slot still occupied after deletion: created=%v, %v", created, err)
		}
	})
}

func TestSubscriptionCap_Concurrent(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		a := fixture.NewAgent(t, env)
		x, y := fixture.NewChannel(t, env, a), fixture.NewChannel(t, env, a)
		if _, created, err := subscribeWithLimit(ctx, env.DB, a.ID, fixture.NewChannel(t, env, a), true, 2); err != nil || !created {
			t.Fatalf("one below limit: created=%v, %v", created, err)
		}
		other := env.SecondPool(t)
		other.SQL().SetMaxOpenConns(1)
		if err := other.SQL().PingContext(ctx); err != nil {
			t.Fatal(err)
		}
		reached, release := hook.Pause(t, "delivery.subscribe.before_channel_lock")
		defer release()
		first, second := make(chan error, 1), make(chan error, 1)
		go func() { _, _, err := subscribeWithLimit(ctx, env.DB, a.ID, x, true, 2); first <- err }()
		select {
		case <-reached:
		case err := <-first:
			t.Fatalf("before lock: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		go func() { _, _, err := subscribeWithLimit(ctx, other, a.ID, y, true, 2); second <- err }()
		env.WaitForLockWaiter(t, second)
		release()
		if e1, e2 := <-first, <-second; e1 != nil || !errors.Is(e2, delivery.ErrSubscriptionLimit) {
			t.Fatalf("first=%v, second=%v", e1, e2)
		}
		db := env.DB
		p := db.Dialect().Placeholder
		var n, winner int
		stmt := "SELECT COUNT(*),COUNT(CASE WHEN channel_id=" + p(1) + " THEN 1 END) FROM subscriptions WHERE identity_id=" + p(2) + " AND channel_id<>" + p(3)
		if err := db.SQL().QueryRowContext(ctx, stmt, x, a.ID, a.InboxID).Scan(&n, &winner); err != nil || n != 2 || winner != 1 {
			t.Fatalf("got %d channels, winner count %d: %v", n, winner, err)
		}
	})
}

func TestSubscriptionCap_Lowered(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		r := newReceiver(t, env, 2)
		who := r.caller.IdentityID()
		want := []int64{r.send(t, 0, nil, "", "first"), r.send(t, 1, nil, "", "second")}
		s := delivery.NewStore(db, channels.NewStore(db), delivery.Options{Inboxes: true, SessionRetention: time.Hour, SessionLease: time.Minute, MaxSubscriptionsPerIdentity: 1})
		var batch delivery.Batch
		if err := db.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, db.Dialect(), who); err != nil {
				return err
			}
			var err error
			batch, err = s.Receive(ctx, tx, r.params(2, ""))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		checkMessages(t, batch, want...)
		next := fixture.NewChannel(t, env, fixture.NewAgent(t, env))
		for _, sub := range r.subs {
			if _, created, err := subscribeWithLimit(ctx, db, who, next, true, 1); created || !errors.Is(err, delivery.ErrSubscriptionLimit) {
				t.Fatalf("lowered: created=%v, %v", created, err)
			}
			if _, created, err := subscribeWithLimit(ctx, db, who, sub.ChannelID, true, 1); created || err != nil {
				t.Fatalf("repeated: created=%v, %v", created, err)
			}
			if ok, err := unsubscribe(ctx, db, who, sub.ChannelID); err != nil || !ok {
				t.Fatalf("unsubscribe: %v, %v", ok, err)
			}
		}
		if _, created, err := subscribeWithLimit(ctx, db, who, next, true, 1); err != nil || !created {
			t.Fatalf("now below limit: created=%v, %v", created, err)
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
		if ok, err := channels.NewStore(env.DB).IsSubscribed(ctx, env.DB.SQL(), a.ID, ch); ok || err != nil {
			t.Fatalf("subscription %v %v", ok, err)
		}
		var n int
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM cursors WHERE session_id="+env.DB.Dialect().Placeholder(1), session).Scan(&n); err != nil || n != 0 {
			t.Fatalf("cursors=%d %v", n, err)
		}
	})
}
