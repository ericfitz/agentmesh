//go:build store

package delivery_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// The identity store owns the retirement transaction. Supply its locked,
// retired row here without depending on Joint 2's credential changes.
func markRetired(ctx context.Context, db *store.DB, tx *sql.Tx, who int64) error {
	d := db.Dialect()
	v, err := idrow.Lock(ctx, tx, d, who)
	if err != nil || v.Retired() {
		return err
	}
	//nolint:gosec // The clock and placeholders come from the dialect.
	_, err = tx.ExecContext(ctx, "UPDATE identities SET retired_at="+d.Now()+",admin="+d.Placeholder(1)+" WHERE id="+d.Placeholder(2), d.Bool(false), who)
	if err != nil {
		return db.Describe("test: mark retired", err)
	}
	return nil
}

func retireDelivery(t *testing.T, db *store.DB, who int64) {
	t.Helper()
	ctx := t.Context()
	if err := db.InTx(ctx, func(tx *sql.Tx) error {
		if err := markRetired(ctx, db, tx, who); err != nil {
			return err
		}
		return sessionStore(db, 100).OnRetire(ctx, tx, who)
	}); err != nil {
		t.Fatal(err)
	}
}

func inboxOf(t *testing.T, r receiver) int64 {
	t.Helper()
	db := r.env.DB
	var id int64
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT id FROM channels WHERE owner_id="+db.Dialect().Placeholder(1)+" AND kind='inbox' AND live_name IS NOT NULL", r.caller.IdentityID()).Scan(&id); err != nil {
		t.Fatal(db.Describe("test: inbox", err))
	}
	return id
}

func checkRetiredRows(t *testing.T, db *store.DB, who int64, total int) {
	t.Helper()
	p := db.Dialect().Placeholder(1)
	sessions := "(SELECT id FROM sessions WHERE identity_id=" + p + ")"
	for _, q := range []string{
		"SELECT COUNT(*) FROM sessions WHERE identity_id=" + p + " AND (closed_at IS NULL OR pending_batch_no IS NOT NULL)",
		"SELECT COUNT(*) FROM cursors WHERE session_id IN " + sessions,
		"SELECT COUNT(*) FROM batch_items WHERE session_id IN " + sessions,
		"SELECT COUNT(*) FROM batch_channels WHERE session_id IN " + sessions,
		"SELECT COUNT(*) FROM subscriptions WHERE identity_id=" + p,
		"SELECT COUNT(*) FROM channels WHERE owner_id=" + p + " AND live_name IS NOT NULL",
	} {
		var n int
		if err := db.SQL().QueryRowContext(t.Context(), q, who).Scan(&n); err != nil {
			t.Fatal(db.Describe("test: count retirement state", err))
		}
		if n != 0 {
			t.Fatalf("%s matched %d leftover rows", q, n)
		}
	}
	var n int
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sessions WHERE identity_id="+p, who).Scan(&n); err != nil {
		t.Fatal(db.Describe("test: count tombstones", err))
	}
	if n != total {
		t.Fatalf("retained %d session rows, want %d", n, total)
	}
}

func TestRule_identity_58_SessionsAndSubscriptions(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db, ctx := env.DB, t.Context()
		r, other := newReceiver(t, env, 1), newReceiver(t, env, 0)
		who := r.caller.IdentityID()
		sub, ok, err := subscribe(ctx, db, other.caller.IdentityID(), r.subs[0].ChannelID, true)
		if err != nil || !ok {
			t.Fatalf("second subscription: %v, %v", ok, err)
		}
		other.subs = append(other.subs, sub)
		first := r.send(t, 0, nil, "", "still visible")
		saved := other.receive(t, other.params(20, ""))
		checkMessages(t, saved, first)
		// A live session, a lapsed one and one beyond retention all have
		// unacknowledged state. A pre-existing tombstone must not be closed twice.
		for _, age := range []time.Duration{0, -time.Minute, -2 * time.Hour} {
			if age != 0 {
				r.session = openFor(t, db, sessionStore(db, 100), who, delivery.OpenParams{})
			}
			checkMessages(t, r.receive(t, r.params(20, "")), first)
			if age != 0 {
				fixture.MoveSessionLease(t, env, r.session.View.ID(), age)
			}
		}
		closed := openFor(t, db, sessionStore(db, 100), who, delivery.OpenParams{})
		if !closeFor(t, db, sessionStore(db, 100), who, closed.View.ID()) {
			t.Fatal("close fixture")
		}
		r.session = closed
		generation, _ := r.watchState(t)
		retireDelivery(t, db, who)
		checkRetiredRows(t, db, who, 4)
		if g, _ := r.watchState(t); g != generation {
			t.Fatal("retirement closed a tombstone again")
		}
		replay := other.receive(t, other.params(20, ""))
		checkMessages(t, replay, first)
		if replay.Token != saved.Token || replay.Messages[0].SenderName != r.caller.Name() {
			t.Fatal("retirement changed another session's batch or the sender's name")
		}
		other.receive(t, other.params(20, replay.Token))
		other.checkCursor(t, 0, first, 0)
		other.checkMark(t, 0, first)
	})
}

func checkInboxHidden(t *testing.T, db *store.DB, id int64) {
	t.Helper()
	var deleted sql.NullTime
	var live sql.NullString
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT deleted_at,live_name FROM channels WHERE id="+db.Dialect().Placeholder(1), id).Scan(&deleted, &live); err != nil {
		t.Fatal(db.Describe("test: inbox tombstone", err))
	}
	if !deleted.Valid || live.Valid {
		t.Fatal("inbox did not become a tombstone")
	}
	if _, err := channels.NewStore(db).Get(t.Context(), db.SQL(), id); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("hidden inbox lookup: %v", err)
	}
}

func TestRule_identity_59_InboxHidden(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		owner, other := newReceiver(t, env, 1), newReceiver(t, env, 0)
		ch := inboxOf(t, owner)
		other.subs = append(other.subs, delivery.Subscription{ChannelID: ch})
		dm := other.send(t, 0, nil, "", "private")
		ordinary := owner.send(t, 0, nil, "", "public")
		ms := messages.NewStore(db)
		check := func(wantPrivate bool) {
			t.Helper()
			got, err := ms.BySeqs(ctx, db.SQL(), []int64{dm, ordinary}, func(int64) bool { return true })
			if err != nil {
				t.Fatal(err)
			}
			if wantPrivate {
				if len(got) != 2 || got[0].Seq != dm {
					t.Fatal("inbox message missing before retirement")
				}
				got = got[1:]
			}
			if len(got) != 1 || got[0].Seq != ordinary || got[0].SenderName != owner.caller.Name() {
				t.Fatal("wrong messages or sender name in BySeqs")
			}
			page, err := ms.History(ctx, db.SQL(), messages.HistoryQuery{ChannelID: ch, Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			if wantPrivate {
				if len(page.Items) != 1 || page.Items[0].Seq != dm {
					t.Fatal("inbox history missing before retirement")
				}
			} else if len(page.Items) != 0 || page.LowestRetained != nil {
				t.Fatal("hidden channel disclosed history")
			}
		}
		check(true)
		retireDelivery(t, db, owner.caller.IdentityID())
		checkInboxHidden(t, db, ch)
		check(false)
	})
}

func TestRule_channel_20_InboxDeletedWithOwner(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		owner, reader := newReceiver(t, env, 0), newReceiver(t, env, 0)
		id := inboxOf(t, owner)
		ch := channels.NewStore(db)
		target, err := ch.Get(ctx, db.SQL(), id)
		if err != nil {
			t.Fatal(err)
		}
		exists := func() bool {
			t.Helper()
			// Start immediately before this name. Another live caller has no
			// subscription to it, so deleting subscriptions alone cannot pass.
			before := cursor.Position{Name: target.View.Name(), ID: id - 1}
			kind := access.ChannelInbox
			items, _, err := ch.List(ctx, db.SQL(), channels.ListFilter{Caller: reader.caller, Settings: access.NewSettings(true, false), Kind: &kind, After: &before, Limit: 1})
			if err != nil {
				t.Fatal(err)
			}
			return slices.ContainsFunc(items, func(v channels.Listed) bool { return v.View.ID() == id })
		}
		if !exists() {
			t.Fatal("live inbox missing from list")
		}
		// The operator may have turned inboxes off since provisioning.
		if err := db.InTx(ctx, func(tx *sql.Tx) error {
			if err := markRetired(ctx, db, tx, owner.caller.IdentityID()); err != nil {
				return err
			}
			return delivery.NewStore(db, ch, delivery.Options{Inboxes: false}).OnRetire(ctx, tx, owner.caller.IdentityID())
		}); err != nil {
			t.Fatal(err)
		}
		checkInboxHidden(t, db, id)
		if exists() {
			t.Fatal("retired inbox present in channel list")
		}
		if _, err := ch.Get(ctx, db.SQL(), inboxOf(t, reader)); err != nil {
			t.Fatal("other inbox disappeared")
		}
	})
}

func TestRule_channel_14_HiddenMessagesEverywhere(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		owner, sender := newReceiver(t, env, 0), newReceiver(t, env, 1)
		ch := inboxOf(t, owner)
		sender.subs = append(sender.subs, delivery.Subscription{ChannelID: ch})
		seq := sender.send(t, 1, nil, "", "sent by me")
		who := sender.caller.IdentityID()
		db, ctx := env.DB, t.Context()
		ms := messages.NewStore(db)
		q := messages.HistoryQuery{ChannelID: ch, SenderID: &who, Limit: 1}
		if got, err := ms.History(ctx, db.SQL(), q); err != nil || len(got.Items) != 1 || got.Items[0].Seq != seq {
			t.Fatalf("sender history before retirement: %v", err)
		}
		retireDelivery(t, db, owner.caller.IdentityID())
		if got, err := ms.History(ctx, db.SQL(), q); err != nil || len(got.Items) != 0 || got.LowestRetained != nil {
			t.Fatalf("sender history leaked after retirement: %v", err)
		}
		// The sender must not use its knowledge of the old seq to reply on
		// another, still-live channel. The old inbox itself refuses writes too.
		reply := func(channel int64) error {
			return db.InTx(ctx, func(tx *sql.Tx) error {
				v, err := idrow.LockLive(ctx, tx, db.Dialect(), who)
				if err != nil {
					return err
				}
				_, err = ms.Append(ctx, tx, messages.NewMessage{Sender: v, ChannelID: channel, Content: "reply", ReplyTo: &seq, SenderMayRead: true})
				return err
			})
		}
		if err := reply(sender.subs[0].ChannelID); !errors.Is(err, messages.ErrReplyTarget) {
			t.Fatalf("reply to hidden message on live channel: %v", err)
		}
		if err := reply(ch); !errors.Is(err, messages.ErrChannelGone) {
			t.Fatalf("reply in hidden inbox: %v", err)
		}
	})
}

type retireCounts struct{ seq, watch, messages int64 }

func countsForRetire(t *testing.T, db *store.DB) retireCounts {
	t.Helper()
	ctx := t.Context()
	seq, watch, err := counters.Read(ctx, db.SQL(), db.Dialect())
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := db.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM messages").Scan(&n); err != nil {
		t.Fatal(db.Describe("test: count messages", err))
	}
	return retireCounts{seq, watch, n}
}

func TestOnRetire_Twice(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		db, who := env.DB, r.caller.IdentityID()
		retireDelivery(t, db, who)
		before := countsForRetire(t, db)
		gen, _ := r.watchState(t)
		retireDelivery(t, db, who)
		if g, _ := r.watchState(t); g != gen || countsForRetire(t, db) != before {
			t.Fatal("a second retirement moved a generation or counter")
		}
		checkRetiredRows(t, db, who, 1)
	})
}

func TestOnRetire_NoOpenSession(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db := env.DB
		// An inbox and a subscription can exist without any session.
		owner := fixture.NewAgent(t, env)
		unused := storetest.SeedIdentity(t, env, env.Unique("unused"), access.Agent, false)
		for _, who := range []int64{owner.ID, unused} {
			before := countsForRetire(t, db)
			retireDelivery(t, db, who)
			if countsForRetire(t, db) != before {
				t.Fatal("retirement without a session moved a counter")
			}
			checkRetiredRows(t, db, who, 0)
		}
		checkInboxHidden(t, db, owner.InboxID)
	})
}

// The shared channel and counter stores take *sql.Tx. Record statements
// below database/sql so the log includes their actual writes too. Borrow
// one already-configured runtime connection only within its Raw callback.
type retireDriver interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ExecerContext
	driver.QueryerContext
}

type retireTrace struct {
	retireDriver
	log     []string
	observe func(string, []driver.NamedValue)
}

// Preserve driver-specific binds, including Oracle RETURNING INTO.
func (c *retireTrace) CheckNamedValue(v *driver.NamedValue) error {
	if checker, ok := c.retireDriver.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(v)
	}
	return driver.ErrSkip
}

func (c *retireTrace) record(q string, args []driver.NamedValue) {
	if c.observe != nil {
		c.observe(q, args)
	}
	c.log = append(c.log, strings.ToUpper(strings.Join(strings.Fields(q), " ")))
}
func (c *retireTrace) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.record(q, args)
	return c.retireDriver.ExecContext(ctx, q, args)
}
func (c *retireTrace) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.record(q, args)
	return c.retireDriver.QueryContext(ctx, q, args)
}

// The original pool owns this connection.
func (*retireTrace) Close() error { return nil }

type retireConnector struct {
	trace  *retireTrace
	driver driver.Driver
}

func (c *retireConnector) Driver() driver.Driver { return c.driver }
func (c *retireConnector) Connect(context.Context) (driver.Conn, error) {
	if c.trace == nil {
		return nil, errors.New("unexpected second trace connection")
	}
	x := c.trace
	c.trace = nil
	return x, nil
}

func traceSessions(t *testing.T, env *storetest.Env, run func(*store.DB, *sql.Tx, *retireTrace) error) {
	t.Helper()
	db := env.SecondPool(t)
	ctx := t.Context()
	conn, err := db.SQL().Conn(ctx)
	if err != nil {
		t.Fatal(db.Describe("test: trace connection", err))
	}
	defer func() { _ = conn.Close() }()
	err = conn.Raw(func(raw any) error {
		dc, ok := raw.(retireDriver)
		if !ok {
			return errors.New("retirement trace cannot observe this driver")
		}
		trace := &retireTrace{retireDriver: dc}
		pool := sql.OpenDB(&retireConnector{trace: trace, driver: db.SQL().Driver()})
		pool.SetMaxOpenConns(1)
		defer func() { _ = pool.Close() }()
		tx, err := pool.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		return run(db, tx, trace)
	})
	if err != nil {
		t.Fatal(db.Describe("test: trace sessions", err))
	}
}

func tracedRetire(t *testing.T, env *storetest.Env, who int64) []string {
	t.Helper()
	var log []string
	traceSessions(t, env, func(db *store.DB, tx *sql.Tx, trace *retireTrace) error {
		ctx := t.Context()
		if err := markRetired(ctx, db, tx, who); err != nil {
			return err
		}
		trace.log = nil
		if err := sessionStore(db, 100).OnRetire(ctx, tx, who); err != nil {
			return err
		}
		log = trace.log
		return tx.Commit()
	})
	return log
}

func TestOnRetire_BumpsWatch(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		who, db := r.caller.IdentityID(), env.DB
		ids := []int64{r.session.View.ID()}
		for range 2 {
			ids = append(ids, openFor(t, db, sessionStore(db, 100), who, delivery.OpenParams{}).View.ID())
		}
		before := countsForRetire(t, db)
		log := tracedRetire(t, env, who)
		before.watch++
		if got := countsForRetire(t, db); got != before {
			t.Fatalf("retirement changed counts to %+v, want %+v", got, before)
		}
		selected, closed, hidden, bump := -1, -1, -1, -1
		for i, st := range log {
			switch {
			case strings.HasPrefix(st, "UPDATE SESSIONS SET "):
				if closed >= 0 {
					t.Fatal("more than one session update")
				}
				closed = i
			case strings.HasPrefix(st, "SELECT ") && strings.Contains(st, "FROM SESSIONS "):
				if selected >= 0 || !strings.HasPrefix(st, "SELECT ID FROM SESSIONS ") {
					t.Fatal("expected one session id read")
				}
				selected = i
			case strings.HasPrefix(st, "UPDATE CHANNELS SET DELETED_AT"):
				hidden = i
			case strings.HasPrefix(st, "UPDATE COUNTERS "):
				if bump >= 0 {
					t.Fatal("more than one counter update")
				}
				bump = i
			}
		}
		if selected < 0 || selected >= closed {
			t.Fatalf("session select at %d, close at %d", selected, closed)
		}
		if closed < 0 || closed >= hidden {
			t.Fatalf("session close at %d, inbox at %d", closed, hidden)
		}
		if hidden < 0 || hidden >= bump || bump != len(log)-1 {
			t.Fatalf("inbox hide at %d, watch bump at %d, last statement %d", hidden, bump, len(log)-1)
		}
		for _, id := range ids {
			var gen int64
			if err := db.SQL().QueryRowContext(t.Context(), "SELECT watch_generation FROM sessions WHERE id="+db.Dialect().Placeholder(1)+" AND closed_at IS NOT NULL", id).Scan(&gen); err != nil || gen != 1 {
				t.Fatalf("session %d generation %d, want 1: %v", id, gen, err)
			}
		}
	})
}

// Use one explicit transaction per racer. InTx would retry a deadlock,
// which would prevent this test from noticing a lock-order regression.
type retireAction func(context.Context, *store.DB, *sql.Tx) error

func runRetireAction(ctx context.Context, db *store.DB, fn retireAction, pause bool) error {
	tx, err := db.SQL().BeginTx(ctx, nil)
	if err != nil {
		return db.Describe("test: begin action", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(ctx, db, tx); err != nil {
		return err
	}
	if pause {
		hook.Reach(ctx, "delivery.test.retire.before_commit")
	}
	if err := tx.Commit(); err != nil {
		return db.Describe("test: commit action", err)
	}
	return nil
}

// Race the same target against its own receive and subscribe and another
// identity sending to its inbox. The sender locks both identities in id
// order as the chat handler does, then locks the live channel before Append.
func retireActions(t *testing.T, r, sender receiver) []retireAction {
	t.Helper()
	who := r.caller.IdentityID()
	dm := inboxOf(t, r)
	r.subs = append(r.subs, delivery.Subscription{ChannelID: dm})
	r.send(t, 0, nil, "", "waiting")
	return []retireAction{
		func(ctx context.Context, db *store.DB, tx *sql.Tx) error {
			if err := markRetired(ctx, db, tx, who); err != nil {
				return err
			}
			return sessionStore(db, 100).OnRetire(ctx, tx, who)
		},
		func(ctx context.Context, db *store.DB, tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, db.Dialect(), who); err != nil {
				return err
			}
			batch, err := sessionStore(db, 100).Receive(ctx, tx, r.params(20, ""))
			if err == nil && batch.Token == "" {
				return errors.New("no batch before retirement")
			}
			return err
		},
		func(ctx context.Context, db *store.DB, tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, db.Dialect(), who); err != nil {
				return err
			}
			_, made, err := subscriptions(db).Subscribe(ctx, tx, who, sender.subs[0].ChannelID, true)
			if err == nil && !made {
				return errors.New("no subscription before retirement")
			}
			return err
		},
		func(ctx context.Context, db *store.DB, tx *sql.Tx) error {
			from := sender.caller.IdentityID()
			ids, err := idrow.LockAll(ctx, tx, db.Dialect(), from, who)
			if err != nil {
				return err
			}
			if _, err := channels.NewStore(db).LockLive(ctx, tx, dm); err != nil {
				return err
			}
			_, err = messages.NewStore(db).Append(ctx, tx, messages.NewMessage{ChannelID: dm, Sender: ids[from], Content: "race"})
			return err
		},
	}
}

func forceRetireOrder(t *testing.T, env *storetest.Env, other *store.DB, r, sender receiver, op int, retireFirst bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	actions := retireActions(t, r, sender)
	first, second := 0, op
	if !retireFirst {
		first, second = op, 0
	}
	reached, release := hook.Pause(t, "delivery.test.retire.before_commit")
	var wg sync.WaitGroup
	defer func() { release(); cancel(); wg.Wait() }()
	one, two := make(chan error, 1), make(chan error, 1)
	wg.Go(func() { one <- runRetireAction(ctx, env.DB, actions[first], true) })
	select {
	case <-reached:
	case err := <-one:
		t.Fatalf("first action before overlap: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	wg.Go(func() { two <- runRetireAction(ctx, other, actions[second], false) })
	env.WaitForLockWaiter(t, two)
	release()
	if err := <-one; err != nil {
		t.Fatal(err)
	}
	var want error
	if retireFirst {
		want = ports.ErrRetired
		if op == 3 {
			want = ports.ErrNotFound
		}
	}
	if err := <-two; !errors.Is(err, want) {
		t.Fatalf("second action: %v, want %v", err, want)
	}
	checkRetiredRows(t, env.DB, r.caller.IdentityID(), 1)
}

func TestOnRetire_LockOrder(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		other := env.SecondPool(t)
		if err := other.SQL().PingContext(t.Context()); err != nil {
			t.Fatal(other.Describe("test: warm pool", err))
		}
		sender := newReceiver(t, env, 1)
		for i, name := range []string{"receive", "subscribe", "append"} {
			for _, first := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s_retire_first_%t", name, first), func(t *testing.T) {
					forceRetireOrder(t, env, other, newReceiver(t, env, 0), sender, i+1, first)
				})
			}
		}
		// In addition to the six forced orders, start all four actions
		// without a barrier on each of 50 fresh identities.
		for round := range 50 {
			r := newReceiver(t, env, 0)
			actions := retireActions(t, r, sender)
			var wg sync.WaitGroup
			errs := make([]error, len(actions))
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			for i, fn := range actions {
				db := other
				if i == 0 {
					db = env.DB
				}
				wg.Go(func() { errs[i] = runRetireAction(ctx, db, fn, false) })
			}
			wg.Wait()
			cancel()
			for i, err := range errs {
				if err == nil {
					continue
				}
				if env.DB.Class(err) == dialect.Deadlock {
					t.Fatalf("round %d action %d: deadlock", round, i)
				}
				if i == 0 || i == 3 && !errors.Is(err, ports.ErrNotFound) || i != 3 && !errors.Is(err, ports.ErrRetired) {
					t.Fatalf("round %d action %d: %v", round, i, err)
				}
			}
			checkRetiredRows(t, env.DB, r.caller.IdentityID(), 1)
		}
	})
}
