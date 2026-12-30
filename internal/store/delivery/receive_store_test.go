//go:build store

package delivery_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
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
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

// These tests share one isolated schema. Keep them sequential: grow
// reserves a contiguous tail and watchState observes the global counter.
type receiver struct {
	env     *storetest.Env
	caller  access.Principal
	session delivery.Opened
	subs    []delivery.Subscription
}

func newReceiver(t *testing.T, env *storetest.Env, n int) receiver {
	t.Helper()
	a := fixture.NewAgent(t, env)
	db, ctx := env.DB, t.Context()
	principal, err := tokens.NewStore(db).Lookup(ctx, credential.Hash(a.Token))
	if err != nil {
		t.Fatal(err)
	}
	r := receiver{env: env, caller: principal}
	for range n {
		ch := fixture.NewChannel(t, env, a)
		sub, created, err := subscribe(ctx, db, a.ID, ch, true)
		if err != nil || !created {
			t.Fatalf("subscribe: created=%v, err=%v", created, err)
		}
		r.subs = append(r.subs, sub)
	}
	r.session = openFor(t, db, sessionStore(db, 100), a.ID, delivery.OpenParams{})
	return r
}

func (r receiver) params(count int, ack string) delivery.ReceiveParams {
	return delivery.ReceiveParams{Caller: r.caller, Settings: access.NewSettings(true, false), SessionID: r.session.View.ID(), Count: count, Ack: ack}
}

func doReceive(ctx context.Context, db *store.DB, p delivery.ReceiveParams) (out delivery.Batch, err error) {
	err = db.InTx(ctx, func(tx *sql.Tx) error {
		if _, e := idrow.LockLive(ctx, tx, db.Dialect(), p.Caller.IdentityID()); e != nil {
			return e
		}
		var e error
		out, e = sessionStore(db, 100).Receive(ctx, tx, p)
		return e
	})
	return out, err
}

func (r receiver) receive(t *testing.T, p delivery.ReceiveParams) delivery.Batch {
	t.Helper()
	b, err := doReceive(t.Context(), r.env.DB, p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func checkMessages(t *testing.T, b delivery.Batch, want ...int64) {
	t.Helper()
	got := make([]int64, len(b.Messages))
	for i, m := range b.Messages {
		got[i] = m.Seq
	}
	if !slices.Equal(got, want) {
		t.Fatalf("batch seqs %v, want %v", got, want)
	}
	if len(want) > 0 && b.Token == "" {
		t.Fatal("nonempty batch has no token")
	}
}

func (r receiver) send(t *testing.T, i int, session *access.SessionView, subject, content string) int64 {
	t.Helper()
	db, ctx := r.env.DB, t.Context()
	var out messages.Appended
	if err := db.InTx(ctx, func(tx *sql.Tx) error {
		who, err := idrow.LockLive(ctx, tx, db.Dialect(), r.caller.IdentityID())
		if err != nil {
			return err
		}
		out, err = messages.NewStore(db).Append(ctx, tx, messages.NewMessage{ChannelID: r.subs[i].ChannelID, Sender: who, Session: session, Subject: subject, Content: content})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out.Seq
}

func (r receiver) grow(t *testing.T, first int64, existing, total int) {
	t.Helper()
	fixture.GrowBacklog(t, r.env, r.caller.IdentityID(), r.subs, first, existing, total)
}

func (r receiver) checkCursor(t *testing.T, i int, seq, gap int64) {
	t.Helper()
	window{env: r.env}.check(t, r.session.View.ID(), r.subs[i].ID, seq, gap)
}

func (r receiver) checkMark(t *testing.T, i int, want int64) {
	t.Helper()
	db := r.env.DB
	var got sql.NullInt64
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT acked_seq FROM subscriptions WHERE id="+db.Dialect().Placeholder(1), r.subs[i].ID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != (sql.NullInt64{Int64: want, Valid: want != 0}) {
		t.Fatalf("acked mark %v, want %d (zero means NULL)", got, want)
	}
}

func TestRule_delivery_23_OnePending(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		fixture.MoveSessionLease(t, env, r.session.View.ID(), 10*time.Second)
		before := fixture.ReadSessionLease(t, env.DB, r.session.View.ID())
		idle := r.receive(t, r.params(20, ""))
		if idle.Token != "" || len(idle.Messages) != 0 || len(idle.Gaps) != 0 {
			t.Fatal("idle receive created a pending batch")
		}
		if !fixture.ReadSessionLease(t, env.DB, r.session.View.ID()).After(before) {
			t.Fatal("idle receive did not renew lease")
		}
		a := r.send(t, 0, nil, "", "first")
		first := r.receive(t, r.params(1, ""))
		checkMessages(t, first, a)
		if first.Messages[0].Content != "first" {
			t.Fatal("first hand-out lost the content")
		}
		b := r.send(t, 0, nil, "", "second")
		again := r.receive(t, r.params(100, ""))
		checkMessages(t, again, a)
		if again.Token != first.Token || again.Messages[0].Content != "first" {
			t.Fatal("pending hand-out changed")
		}
		r.checkCursor(t, 0, 0, 0)
		next := r.receive(t, r.params(1, first.Token))
		checkMessages(t, next, b)
		if next.Token == first.Token {
			t.Fatal("token reused")
		}
		if got := r.receive(t, r.params(1, next.Token)); got.Token != "" || len(got.Messages) != 0 {
			t.Fatal("ack left a spurious batch")
		}
	})
}

func TestRule_delivery_24_AckOrder(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		other := r
		other.session = openFor(t, env.DB, sessionStore(env.DB, 100), r.caller.IdentityID(), delivery.OpenParams{})
		a := r.send(t, 0, nil, "", "1")
		b := r.send(t, 0, nil, "", "2")
		first := r.receive(t, r.params(1, ""))
		checkMessages(t, first, a)
		foreign := other.receive(t, other.params(1, ""))
		checkMessages(t, foreign, a)
		next := r.receive(t, r.params(1, first.Token))
		checkMessages(t, next, b)
		if next.Token == first.Token || foreign.Token == first.Token {
			t.Fatal("batch number or session missing from token")
		}
		replay := r.receive(t, r.params(1, first.Token))
		checkMessages(t, replay, b)
		if replay.Token != next.Token {
			t.Fatal("an acknowledged token acknowledged twice")
		}
		prefix := "b_" + strconv.FormatInt(r.session.View.ID(), 10) + "."
		if first.Token != prefix+"1" || next.Token != prefix+"2" {
			t.Fatal("unexpected initial batch numbering")
		}
		before := fixture.ReadSessionLease(t, env.DB, r.session.View.ID())
		for _, bad := range []string{prefix + "3", foreign.Token, "malformed", prefix + "0", prefix + "02", prefix + "+2", prefix + "-1", prefix + "9223372036854775808", next.Token + ".1"} {
			if _, err := doReceive(t.Context(), env.DB, r.params(1, bad)); !errors.Is(err, delivery.ErrBadAck) {
				t.Fatalf("invalid acknowledgement: %v", err)
			}
		}
		if !before.Equal(fixture.ReadSessionLease(t, env.DB, r.session.View.ID())) {
			t.Fatal("invalid ack renewed lease")
		}
		r.checkCursor(t, 0, a, 0)
		r.checkMark(t, 0, a)
		pending := r.receive(t, r.params(1, ""))
		checkMessages(t, pending, b)
		if pending.Token != next.Token {
			t.Fatal("invalid ack changed pending batch")
		}
		for _, ack := range []string{next.Token, first.Token, next.Token} {
			if got := r.receive(t, r.params(1, ack)); got.Token != "" || len(got.Messages) != 0 {
				t.Fatal("ack on drained session returned another batch")
			}
		}
		r.checkCursor(t, 0, b, 0)
		r.checkMark(t, 0, b)
		if _, err := doReceive(t.Context(), env.DB, r.params(1, prefix+"3")); !errors.Is(err, delivery.ErrBadAck) {
			t.Fatalf("future ack without pending batch: %v", err)
		}
	})
}

func TestRule_delivery_25_OwnMessages(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		other := openFor(t, env.DB, sessionStore(env.DB, 100), r.caller.IdentityID(), delivery.OpenParams{})
		r.send(t, 0, &r.session.View, "", "own")
		a := r.send(t, 0, &other.View, "", "sibling")
		b := r.send(t, 0, nil, "", "no session")
		end := r.send(t, 0, &r.session.View, "", "own at end")
		first := r.receive(t, r.params(20, ""))
		checkMessages(t, first, a, b)
		r.checkCursor(t, 0, 0, 0)
		own := r.send(t, 0, &r.session.View, "", "include me")
		p := r.params(20, first.Token)
		p.IncludeOwn = true
		checkMessages(t, r.receive(t, p), own)
		r.checkCursor(t, 0, end, 0)
		r.checkMark(t, 0, end)
	})
}

func TestRule_delivery_26_ChannelFilter(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 3)
		a := r.send(t, 0, nil, "", "a")
		b := r.send(t, 1, nil, "", "b")
		c := r.send(t, 2, nil, "", "c")
		p := r.params(20, "")
		p.Filter = []int64{r.subs[2].ChannelID, r.subs[0].ChannelID}
		first := r.receive(t, p)
		checkMessages(t, first, a, c)
		changed := r.params(1, "")
		changed.Filter = []int64{r.subs[1].ChannelID}
		replay := r.receive(t, changed)
		checkMessages(t, replay, a, c)
		if replay.Token != first.Token {
			t.Fatal("a later filter replaced a pending batch")
		}
		p.Ack = first.Token
		idle := r.receive(t, p)
		if idle.Token != "" || len(idle.Messages) > 0 {
			t.Fatal("filter included an unselected channel")
		}
		r.checkCursor(t, 0, a, 0)
		r.checkCursor(t, 1, 0, 0)
		r.checkMark(t, 1, 0)
		r.checkCursor(t, 2, c, 0)
		checkMessages(t, r.receive(t, r.params(20, "")), b)
	})
}

func TestRule_delivery_10_EverySessionDelivered(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		other := r
		other.session = openFor(t, env.DB, sessionStore(env.DB, 100), r.caller.IdentityID(), delivery.OpenParams{})
		seq := r.send(t, 0, nil, "", "both")
		first := r.receive(t, r.params(20, ""))
		checkMessages(t, first, seq)
		r.receive(t, r.params(20, first.Token))
		other.checkCursor(t, 0, 0, 0)
		checkMessages(t, other.receive(t, other.params(20, "")), seq)
	})
}

func TestRule_delivery_20_AckMovesCursor(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 2)
		a := r.send(t, 0, nil, "", "a")
		b := r.send(t, 1, nil, "", "b")
		c := r.send(t, 0, nil, "", "c")
		d := r.send(t, 1, nil, "", "d")
		batch := r.receive(t, r.params(3, ""))
		checkMessages(t, batch, a, b, c)
		r.checkCursor(t, 0, 0, 0)
		r.checkCursor(t, 1, 0, 0)
		checkMessages(t, r.receive(t, r.params(3, batch.Token)), d)
		r.checkCursor(t, 0, c, 0)
		r.checkCursor(t, 1, b, 0)
	})
}

func TestRule_delivery_21_AckMovesMark(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		slower := r
		slower.session = openFor(t, env.DB, sessionStore(env.DB, 100), r.caller.IdentityID(), delivery.OpenParams{})
		a := r.send(t, 0, nil, "", "1")
		b := r.send(t, 0, nil, "", "2")
		smaller := slower.receive(t, slower.params(1, ""))
		checkMessages(t, smaller, a)
		first := r.receive(t, r.params(2, ""))
		checkMessages(t, first, a, b)
		r.checkMark(t, 0, 0)
		r.receive(t, r.params(1, first.Token))
		r.checkMark(t, 0, b)
		checkMessages(t, slower.receive(t, slower.params(1, smaller.Token)), b)
		slower.checkCursor(t, 0, a, 0)
		r.checkMark(t, 0, b)
		fresh := r
		fresh.session = openFor(t, env.DB, sessionStore(env.DB, 100), r.caller.IdentityID(), delivery.OpenParams{Backlog: "all"})
		fresh.checkCursor(t, 0, b, 0)
		if got := fresh.receive(t, fresh.params(1, "")); got.Token != "" {
			t.Fatal("new session repeated acknowledged messages")
		}
	})
}

func TestRule_delivery_15_NoReadNoDelivery(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 2)
		r.send(t, 0, nil, "", "hidden")
		b := r.send(t, 1, nil, "", "visible")
		if err := channels.SetACLForTest(t.Context(), env.DB, r.subs[0].ChannelID, nil); err != nil {
			t.Fatal(err)
		}
		first := r.receive(t, r.params(20, ""))
		checkMessages(t, first, b)
		if next := r.receive(t, r.params(20, first.Token)); next.Token != "" || len(next.Messages) != 0 {
			t.Fatal("unreadable channel delivered")
		}
		r.checkCursor(t, 0, 0, 0)
		r.checkMark(t, 0, 0)
		r.checkCursor(t, 1, b, 0)
	})
}

func TestRule_delivery_27_CatchUpGap(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		a := r.send(t, 0, nil, "", "skip")
		b := r.send(t, 0, nil, "", "skip")
		c := r.send(t, 0, nil, "", "keep")
		r.session = openFor(t, env.DB, sessionStore(env.DB, 100), r.caller.IdentityID(), delivery.OpenParams{Backlog: "all", CatchupMessages: 1})
		r.checkCursor(t, 0, c-1, a)
		first := r.receive(t, r.params(20, ""))
		checkMessages(t, first, c)
		expected := []delivery.Gap{{ChannelID: r.subs[0].ChannelID, FromSeq: a, ToSeq: b, Reason: "catch_up"}}
		if !slices.Equal(first.Gaps, expected) {
			t.Fatalf("catch-up gap %v, want %v", first.Gaps, expected)
		}
		repeat := r.receive(t, r.params(20, ""))
		if !slices.Equal(repeat.Gaps, expected) || repeat.Token != first.Token {
			t.Fatal("redelivery lost catch-up gap")
		}
		r.checkCursor(t, 0, c-1, a)
		next := r.receive(t, r.params(20, first.Token))
		if len(next.Gaps) != 0 || next.Token != "" {
			t.Fatal("acknowledged gap was repeated")
		}
		r.checkCursor(t, 0, c, 0)
		r.checkMark(t, 0, c)
	})
}

func seedRows(ctx context.Context, tx *sql.Tx, n int64, stmt string, args ...any) error {
	res, err := tx.ExecContext(ctx, stmt, args...)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows != n {
		return fmt.Errorf("delivery fixture affected %d rows, want %d", rows, n)
	}
	return nil
}

// Use the isolated run's seqs as a portable source of unique names.
func (r receiver) seedSubscriptions(ctx context.Context, tx *sql.Tx, prefix string, start, n int64) error {
	d := r.env.DB.Dialect()
	p := d.Placeholder
	//nolint:gosec // Fixed schema names and dialect text. All values are bound.
	ins := "INSERT INTO channels (name,live_name,kind,creator_id,created_at) SELECT nm,nm,'chat'," + p(1) + "," + d.Now() +
		" FROM (SELECT " + p(2) + "||CAST(seq-" + p(3) + " AS VARCHAR(20)) AS nm FROM messages WHERE seq BETWEEN " + p(4) + " AND " + p(5) + ") names"
	if err := seedRows(ctx, tx, n, ins, r.caller.IdentityID(), prefix, start, start, start+n-1); err != nil {
		return err
	}
	if err := seedRows(ctx, tx, n, "INSERT INTO acl_identities (identity_id,channel_id,permissions) SELECT "+p(1)+",id,"+p(2)+" FROM channels WHERE live_name LIKE "+p(3), r.caller.IdentityID(), int(access.Read|access.Write), prefix+"%"); err != nil {
		return err
	}
	//nolint:gosec // Fixed identifiers, dialect clock and placeholders.
	sub := "INSERT INTO subscriptions (identity_id,channel_id,start_seq,created_at) SELECT " + p(1) + ",id,0," + d.Now() + " FROM channels WHERE live_name LIKE " + p(2)
	if err := seedRows(ctx, tx, n, sub, r.caller.IdentityID(), prefix+"%"); err != nil {
		return err
	}
	return nil
}

// Exercise the API's 1,000-gap boundary in the store with real cursors.
// Each channel has one skipped message and one subsequent own message.
// Only the gap rows determine the cut, since no item consumes Count.
func TestRule_delivery_27_GapLimit(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		const n = 1001
		r := newReceiver(t, env, 1)
		db, ctx := env.DB, t.Context()
		d := db.Dialect()
		p := d.Placeholder
		prefix := "general/" + env.Unique("gap") + "-"
		// Use the seqs from the isolated fixture as a portable source of
		// 1,001 unique names. Both runs are distributed in the same order.
		seed := func(own *access.SessionView) int64 {
			t.Helper()
			start := r.send(t, 0, own, "", "gap fixture")
			r.grow(t, start, 1, n)
			if err := db.InTx(ctx, func(tx *sql.Tx) error {
				if _, err := idrow.LockLive(ctx, tx, d, r.caller.IdentityID()); err != nil {
					return err
				}
				if own == nil {
					if err := r.seedSubscriptions(ctx, tx, prefix, start, n); err != nil {
						return err
					}
				}
				//nolint:gosec // Fixed identifiers and dialect placeholders only.
				move := "UPDATE messages m SET channel_id=(SELECT c.id FROM channels c WHERE c.live_name=" + p(1) + "||CAST(m.seq-" + p(2) + " AS VARCHAR(20))) WHERE m.seq BETWEEN " + p(3) + " AND " + p(4)
				return seedRows(ctx, tx, n, move, prefix, start, start, start+n-1)
			}); err != nil {
				t.Fatal(db.Describe("seed gap test", err))
			}
			return start
		}
		first := seed(nil)
		r.session = openFor(t, db, sessionStore(db, 100), r.caller.IdentityID(), delivery.OpenParams{Backlog: "none"})
		if idle := r.receive(t, r.params(100, "")); idle.Token != "" || len(idle.Gaps) != 0 || len(idle.Messages) != 0 {
			t.Fatal("a catch-up gap alone created a batch")
		}
		seen := map[int64]bool{}
		checkMarks := func(want int) {
			t.Helper()
			var got int
			if err := db.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM subscriptions WHERE identity_id="+p(1)+" AND acked_seq IS NOT NULL", r.caller.IdentityID()).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Fatalf("%d moved subscription marks, want %d", got, want)
			}
		}
		checkMarks(0)
		seed(&r.session.View)
		ack := ""
		for _, want := range []int{1000, 1} {
			b := r.receive(t, r.params(100, ack))
			if b.Token == "" || b.Token == ack || len(b.Messages) != 0 || len(b.Gaps) != want {
				t.Fatalf("got %d items and %d gaps, want a token and %d gaps only", len(b.Messages), len(b.Gaps), want)
			}
			checkMarks(len(seen))
			for _, gap := range b.Gaps {
				if seen[gap.ChannelID] || gap.Reason != "catch_up" || gap.FromSeq < first || gap.FromSeq >= first+n || gap.ToSeq != first+n-1 {
					t.Fatalf("missing or repeated catch-up range: %+v", gap)
				}
				seen[gap.ChannelID] = true
			}
			ack = b.Token
		}
		final := r.receive(t, r.params(100, ack))
		if final.Token != "" || len(final.Gaps) != 0 || len(seen) != n {
			t.Fatal("gaps were lost or not exhausted")
		}
		checkMarks(n)
	})
}

type pageRead struct {
	round   int
	channel int64
	query   string
	args    []any
	rows    int
}

// pageLog counts metadata separately for each subscription, including
// grouped refills. BySeqs is a separate fetch for selected content.
type pageLog struct {
	*sql.Tx
	reads     []pageRead
	endBinds  []int
	pageCalls int
}

func (l *pageLog) ExecContext(ctx context.Context, stmt string, args ...any) (sql.Result, error) {
	if strings.HasPrefix(stmt, "INSERT INTO batch_channels ") {
		l.endBinds = append(l.endBinds, len(args))
	}
	return l.Tx.ExecContext(ctx, stmt, args...)
}

func (l *pageLog) QueryContext(ctx context.Context, stmt string, args ...any) (*sql.Rows, error) {
	lower := strings.ToLower(stmt)
	if strings.Contains(lower, "from messages") && strings.Contains(lower, "size_bytes") && !strings.Contains(lower, "m.seq in (") {
		l.pageCalls++
		counts, err := l.pageSizes(ctx, stmt, args...)
		if err != nil {
			return nil, err
		}
		binds := slices.Clone(args)
		for ch, n := range counts {
			l.reads = append(l.reads, pageRead{round: l.pageCalls, channel: ch, query: stmt, args: binds, rows: n})
		}
	}
	return l.Tx.QueryContext(ctx, stmt, args...)
}

// Count the same query on the stable test data without consuming the
// *sql.Rows that the store will scan. Close it before the real read.
func (l *pageLog) pageSizes(ctx context.Context, stmt string, args ...any) (map[int64]int, error) {
	rows, err := l.Tx.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	counts := map[int64]int{}
	for rows.Next() {
		var seq, ch int64
		var size int
		var sender sql.NullInt64
		if err := rows.Scan(&seq, &ch, &size, &sender); err != nil {
			return nil, err
		}
		counts[ch]++
	}
	return counts, rows.Err()
}

func (r receiver) logged(t *testing.T, p delivery.ReceiveParams) (delivery.Batch, map[int64][]pageRead) {
	t.Helper()
	db, ctx := r.env.DB, t.Context()
	d := db.Dialect()
	var log pageLog
	var b delivery.Batch
	err := db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, d, r.caller.IdentityID()); err != nil {
			return err
		}
		log = pageLog{Tx: tx}
		var err error
		b, err = delivery.ReceiveOn(sessionStore(db, 100), ctx, &log, p)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	// Every logged call here builds a new batch. The CASE and IN list
	// must share one of three widths: 1, 10 or 100 pairs plus one session.
	if b.Token != "" && len(log.endBinds) == 0 {
		t.Fatal("no batch channel statement recorded")
	}
	for _, n := range log.endBinds {
		if n != 4 && n != 31 && n != 301 {
			t.Fatalf("batch channel statement used %d binds, want 4, 31 or 301", n)
		}
	}
	if log.pageCalls > 5 {
		t.Fatalf("used %d page statements, want at most five for one group", log.pageCalls)
	}
	reads := map[int64][]pageRead{}
	for _, read := range log.reads {
		width := (len(read.args) - 3) / 3
		if !strings.Contains(read.query, "JOIN LATERAL") || len(read.args) != 3*width+3 ||
			(width != 1 && width != 10 && width != 100 && width != 101 && width != 1000) {
			t.Fatalf("expected a grouped page with padded binds, got %d binds: %s", len(read.args), read.query)
		}
		// One (channel, lower bound) pair per slot, then high, count,
		// session and the channel list.
		n := 2*width + 2
		// LIMIT alone permits a Postgres scan by global seq, filtering
		// unrelated channels. Check both bounds and the sort key.
		if !strings.Contains(read.query, "ORDER BY m.channel_id,m.seq") {
			t.Fatalf("metadata page must follow the channel index order: %s", read.query)
		}
		if d.Engine() == dialect.Postgres && (!strings.Contains(read.query, "(m.channel_id,m.seq)>") ||
			!strings.Contains(read.query, "(m.channel_id,m.seq)<=")) {
			t.Fatalf("metadata page lacks channel and sequence bounds: %s", read.query)
		}
		if d.Engine() == dialect.Oracle && (!strings.Contains(read.query, "m.channel_id=") || !strings.Contains(read.query, "m.seq>") || !strings.Contains(read.query, "m.seq<=")) {
			t.Fatalf("Oracle metadata page lacks channel and sequence bounds: %s", read.query)
		}
		if !strings.Contains(read.query, d.Limit(d.Placeholder(n))) || read.args[n-1] != p.Count || read.rows > p.Count || strings.Contains(strings.ToLower(read.query), "content") {
			t.Fatalf("batch metadata page: %q, %d rows, want limit %d and no content", read.query, read.rows, p.Count)
		}
		reads[read.channel] = append(reads[read.channel], read)
	}
	return b, reads
}

func consecutive(first int64, n int) []int64 {
	out := make([]int64, n)
	for i := range out {
		out[i] = first + int64(i)
	}
	return out
}

func TestRule_delivery_22_BacklogReadInPages(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 2)
		a := r.send(t, 0, nil, "", "a")
		r.send(t, 1, nil, "", "b")
		r.grow(t, a, 2, 1000)
		batch, reads := r.logged(t, r.params(20, ""))
		checkMessages(t, batch, consecutive(a, 20)...)
		for _, sub := range r.subs {
			pages := reads[sub.ChannelID]
			if len(pages) != 1 || pages[0].rows != 20 {
				t.Fatalf("channel %d: want one page of 20 from 500", sub.ChannelID)
			}
		}

		// Refilling the exhausted page must come before a larger seq on another channel.
		own := newReceiver(t, env, 2)
		first := own.send(t, 0, &own.session.View, "", "own")
		own.grow(t, first, 1, 20)
		earlier := own.send(t, 0, nil, "", "eligible after own page")
		later := own.send(t, 1, nil, "", "later")
		got, reads := own.logged(t, own.params(20, ""))
		checkMessages(t, got, earlier, later)
		pages := reads[own.subs[0].ChannelID]
		if len(pages) != 2 || pages[0].rows != 20 || pages[1].rows != 1 || pages[1].args[1] != first+19 {
			t.Fatal("second page did not start at the last passed seq")
		}
		own.receive(t, own.params(20, got.Token))
		own.checkCursor(t, 0, earlier, 0)
		own.checkCursor(t, 1, later, 0)
	})
}

func (r receiver) watchState(t *testing.T) (int64, int64) {
	t.Helper()
	db := r.env.DB
	var generation int64
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT watch_generation FROM sessions WHERE id="+db.Dialect().Placeholder(1), r.session.View.ID()).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	_, counter, err := counters.Read(t.Context(), db.SQL(), db.Dialect())
	if err != nil {
		t.Fatal(err)
	}
	return generation, counter
}

func TestRule_delivery_22_OwnBacklogBounded(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		const count = 4
		r := newReceiver(t, env, 1)
		first := r.send(t, 0, &r.session.View, "", "mine")
		r.grow(t, first, 1, 10*count)
		eligible := r.send(t, 0, nil, "", "deliver me")
		generation, counter := r.watchState(t)
		ack := ""
		var cursor int64
		for round := range 2 {
			batch, reads := r.logged(t, r.params(count, ack))
			pages := reads[r.subs[0].ChannelID]
			if len(pages) != 5 || batch.Token == "" || batch.Token == ack || len(batch.Messages) != 0 {
				t.Fatalf("round %d: %d reads, want five pages and a new empty tokened batch", round, len(pages))
			}
			r.checkCursor(t, 0, cursor, 0)
			after := cursor
			for i, page := range pages {
				if page.rows != count || page.args[1] != after {
					t.Fatalf("round %d page %d: %d rows after %v, want %d after %d", round, i, page.rows, page.args[1], count, after)
				}
				after = first + int64((round*5+i+1)*count) - 1
			}
			repeat := r.receive(t, r.params(count, ""))
			if repeat.Token != batch.Token || len(repeat.Messages) != 0 {
				t.Fatal("empty progress batch lost on re-delivery")
			}
			r.checkCursor(t, 0, cursor, 0)
			if g, c := r.watchState(t); g != generation || c != counter {
				t.Fatal("receive incorrectly replaced a watch")
			}
			cursor, ack = after, batch.Token
		}
		final, reads := r.logged(t, r.params(count, ack))
		checkMessages(t, final, eligible)
		pages := reads[r.subs[0].ChannelID]
		if len(pages) != 1 || pages[0].args[1] != cursor || pages[0].rows != 1 {
			t.Fatal("eligible page rescanned acknowledged messages")
		}
		r.checkCursor(t, 0, cursor, 0)
		r.checkMark(t, 0, cursor)
		if g, c := r.watchState(t); g != generation || c != counter {
			t.Fatal("last receive changed watch state")
		}
	})
}

func TestRule_delivery_22_BatchBounds(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 3)
		a := r.send(t, 2, nil, "", "a")
		r.send(t, 0, nil, "", "b")
		r.send(t, 1, nil, "", "c")
		r.grow(t, a, 3, 121)
		for _, bad := range []int{-1, 101} {
			if _, err := doReceive(t.Context(), env.DB, r.params(bad, "")); err == nil {
				t.Fatalf("accepted count %d", bad)
			}
		}
		first := r.receive(t, r.params(0, ""))
		checkMessages(t, first, consecutive(a, 20)...)
		single := r.receive(t, r.params(1, first.Token))
		checkMessages(t, single, a+20)
		last := r.receive(t, r.params(100, single.Token))
		checkMessages(t, last, consecutive(a+21, 100)...)
		for i, m := range first.Messages {
			if m.ChannelID != r.subs[(i+2)%3].ChannelID {
				t.Fatalf("out of order at %d", i)
			}
		}

		for _, tc := range []struct {
			subject string
			want    int
		}{{"", 16}, {"s", 15}} {
			large := newReceiver(t, env, 1)
			start := large.send(t, 0, nil, tc.subject, strings.Repeat("x", 65536))
			large.grow(t, start, 1, 20)
			batch, pages := large.logged(t, large.params(20, ""))
			checkMessages(t, batch, consecutive(start, tc.want)...)
			if len(pages[large.subs[0].ChannelID]) != 1 {
				t.Fatal("expected one metadata page")
			}
			for _, m := range batch.Messages {
				if len(m.Content) != 65536 || m.Subject != tc.subject || m.SizeBytes != 65536+len(tc.subject) {
					t.Fatal("message truncated or measured incorrectly")
				}
			}
			next := large.receive(t, large.params(20, batch.Token))
			checkMessages(t, next, consecutive(start+int64(tc.want), 20-tc.want)...)
		}

		// The public send bound is below 1 MiB. Exercise the first-item rule
		// with a synthetic stored size, without allocating an oversized CLOB.
		oversized := newReceiver(t, env, 1)
		seq := oversized.send(t, 0, nil, "", "first")
		more := oversized.send(t, 0, nil, "", "second")
		d := env.DB.Dialect()
		//nolint:gosec // Dialect placeholder only. The message id is bound.
		if _, err := env.Owner.ExecContext(t.Context(), "UPDATE messages SET size_bytes=1048577 WHERE seq="+d.Placeholder(1), seq); err != nil {
			t.Fatal(err)
		}
		only := oversized.receive(t, oversized.params(20, ""))
		checkMessages(t, only, seq)
		checkMessages(t, oversized.receive(t, oversized.params(20, only.Token)), more)
	})
}

func TestReceive_SessionState(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		other := newReceiver(t, env, 0)
		p := r.params(20, "")
		p.Caller = other.caller
		before := fixture.ReadSessionLease(t, env.DB, p.SessionID)
		if _, err := doReceive(t.Context(), env.DB, p); !errors.Is(err, ports.ErrSessionNotFound) {
			t.Fatalf("foreign session: %v", err)
		}
		if !before.Equal(fixture.ReadSessionLease(t, env.DB, p.SessionID)) {
			t.Fatal("other caller renewed session")
		}
		p.Caller = r.caller
		fixture.MoveSessionLease(t, env, p.SessionID, 10*time.Minute)
		before = fixture.ReadSessionLease(t, env.DB, p.SessionID)
		r.receive(t, p)
		if !before.Equal(fixture.ReadSessionLease(t, env.DB, p.SessionID)) {
			t.Fatal("receive shortened watch lease")
		}
		for _, tc := range []struct {
			offset time.Duration
			want   error
		}{{-time.Minute, ports.ErrSessionLapsed}, {-2 * time.Hour, ports.ErrSessionNotFound}} {
			fixture.MoveSessionLease(t, env, p.SessionID, tc.offset)
			before = fixture.ReadSessionLease(t, env.DB, p.SessionID)
			if _, err := doReceive(t.Context(), env.DB, p); !errors.Is(err, tc.want) {
				t.Fatalf("receive after %v: %v", tc.offset, err)
			}
			if !before.Equal(fixture.ReadSessionLease(t, env.DB, p.SessionID)) {
				t.Fatal("renewed inactive session")
			}
		}
	})
}

type lockedAction func(context.Context, *store.DB, *sql.Tx, access.IdentityView) error

// Hold the first operation in its transaction until a warmed second pool
// is actually waiting for the same identity. Join both on every exit.
func (r receiver) overlap(t *testing.T, first, second lockedAction) (error, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	other := r.env.SecondPool(t)
	if err := other.SQL().PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	const point = "delivery.test.before_finish"
	reached, release := hook.Pause(t, point)
	var wg sync.WaitGroup
	defer func() { release(); cancel(); wg.Wait() }()
	run := func(db *store.DB, action lockedAction, pause bool) <-chan error {
		done := make(chan error, 1)
		wg.Go(func() {
			done <- db.InTx(ctx, func(tx *sql.Tx) error {
				caller, err := idrow.LockLive(ctx, tx, db.Dialect(), r.caller.IdentityID())
				if err != nil {
					return err
				}
				result := action(ctx, db, tx, caller)
				if pause {
					hook.Reach(ctx, point)
				}
				return result
			})
		})
		return done
	}
	one := run(r.env.DB, first, true)
	select {
	case <-reached:
	case err := <-one:
		t.Fatalf("first operation ended before overlap: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	two := run(other, second, false)
	r.env.WaitForLockWaiter(t, two)
	release()
	return <-one, <-two
}

func TestRule_delivery_24_ConcurrentReceives(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		a := r.send(t, 0, nil, "", "a")
		b := r.send(t, 0, nil, "", "b")
		r.send(t, 0, nil, "", "c")
		first := r.receive(t, r.params(1, ""))
		checkMessages(t, first, a)
		var one, two delivery.Batch
		ack := func(out *delivery.Batch) lockedAction {
			return func(ctx context.Context, db *store.DB, tx *sql.Tx, _ access.IdentityView) error {
				var err error
				*out, err = sessionStore(db, 100).Receive(ctx, tx, r.params(1, first.Token))
				return err
			}
		}
		if x, y := r.overlap(t, ack(&one), ack(&two)); x != nil || y != nil {
			t.Fatalf("concurrent ack: %v, %v", x, y)
		}
		checkMessages(t, one, b)
		checkMessages(t, two, b)
		if one.Token != two.Token || first.Token == one.Token {
			t.Fatal("simultaneous acknowledgements did not share the next batch")
		}
		r.checkCursor(t, 0, a, 0)
		r.checkMark(t, 0, a)
	})
}

func TestRule_delivery_09_ReceiveRacesResume(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		for _, resumeFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("resume_first_%t", resumeFirst), func(t *testing.T) {
				r := newReceiver(t, env, 1)
				seq := r.send(t, 0, nil, "", "deliver")
				fixture.MoveSessionLease(t, env, r.session.View.ID(), -time.Minute)
				var batch delivery.Batch
				var opened delivery.Opened
				receive := func(ctx context.Context, db *store.DB, tx *sql.Tx, _ access.IdentityView) error {
					var err error
					batch, err = sessionStore(db, 100).Receive(ctx, tx, r.params(20, ""))
					return err
				}
				resume := func(ctx context.Context, db *store.DB, tx *sql.Tx, v access.IdentityView) error {
					var err error
					opened, err = sessionStore(db, 100).Open(ctx, tx, delivery.OpenParams{Identity: v, ResumeToken: r.session.ResumeToken})
					return err
				}
				if resumeFirst {
					if x, y := r.overlap(t, resume, receive); x != nil || y != nil {
						t.Fatalf("resume then receive: %v, %v", x, y)
					}
				} else {
					if x, y := r.overlap(t, receive, resume); !errors.Is(x, ports.ErrSessionLapsed) || y != nil {
						t.Fatalf("receive then resume: %v, %v", x, y)
					}
					if batch.Token != "" || len(batch.Messages) != 0 {
						t.Fatal("lapsed receive handed out a batch")
					}
					batch = r.receive(t, r.params(20, ""))
				}
				if !opened.Resumed || opened.View.ID() != r.session.View.ID() {
					t.Fatal("resume did not retain session")
				}
				checkMessages(t, batch, seq)
				replay := r.receive(t, r.params(20, ""))
				checkMessages(t, replay, seq)
				if batch.Token != replay.Token {
					t.Fatal("received the same message with a different token")
				}
			})
		}
	})
}

// Simulate an out-of-band session writer without the identity lock.
// The receive must take the session lock before judging its lease. Hold only
// that row, change the expiry, and force a real lock wait on a second pool.
func TestReceive_QueuedBehindSessionWriter(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		r.send(t, 0, nil, "", "waiting")
		db, other := env.DB, env.SecondPool(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		if err := other.SQL().PingContext(ctx); err != nil {
			t.Fatal(err)
		}
		tx, err := db.SQL().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		defer func() { _ = tx.Rollback(); cancel(); wg.Wait() }()
		d := db.Dialect()
		p := d.Placeholder
		//nolint:gosec // Dialect clock and placeholders only. The offset and id are bound.
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET lease_expires_at="+d.NowPlusMillis(p(1))+" WHERE id="+p(2), (-time.Minute).Milliseconds(), r.session.View.ID()); err != nil {
			t.Fatal(err)
		}
		var before time.Time
		if err := tx.QueryRowContext(ctx, "SELECT lease_expires_at FROM sessions WHERE id="+p(1), r.session.View.ID()).Scan(&before); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		wg.Go(func() {
			_, err := doReceive(ctx, other, r.params(20, ""))
			done <- err
		})
		env.WaitForLockWaiter(t, done)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, ports.ErrSessionLapsed) {
			t.Fatalf("receive after lease changed under lock: %v", err)
		}
		if !before.Equal(fixture.ReadSessionLease(t, db, r.session.View.ID())) {
			t.Fatal("queued receive renewed a lapsed session")
		}
		r.checkCursor(t, 0, 0, 0)
		r.checkMark(t, 0, 0)
	})
}

// Move the locked lease past grace just before the final write. This models
// expiry during batch construction without sleeping or racing the clock.
type expireBeforeSave struct {
	*sql.Tx
	d  dialect.Dialect
	id int64
}

func (x expireBeforeSave) ExecContext(ctx context.Context, stmt string, args ...any) (sql.Result, error) {
	if strings.HasPrefix(stmt, "UPDATE sessions SET") {
		p := x.d.Placeholder
		//nolint:gosec // Dialect clock and placeholders only.
		if _, err := x.Tx.ExecContext(ctx, "UPDATE sessions SET lease_expires_at="+x.d.NowPlusMillis(p(1))+" WHERE id="+p(2), (-time.Minute).Milliseconds(), x.id); err != nil {
			return nil, err
		}
	}
	return x.Tx.ExecContext(ctx, stmt, args...)
}

func TestReceive_LapsedDuringAck(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db, ctx := env.DB, t.Context()
		r := newReceiver(t, env, 1)
		seq := r.send(t, 0, nil, "", "pending")
		first := r.receive(t, r.params(1, ""))
		err := db.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, db.Dialect(), r.caller.IdentityID()); err != nil {
				return err
			}
			x := expireBeforeSave{tx, db.Dialect(), r.session.View.ID()}
			_, err := delivery.ReceiveOn(sessionStore(db, 100), ctx, x, r.params(1, first.Token))
			return err
		})
		if !errors.Is(err, ports.ErrSessionLapsed) {
			t.Fatalf("receive at expiry returned %v, want session lapsed", err)
		}
		again := r.receive(t, r.params(1, ""))
		checkMessages(t, again, seq)
		if again.Token != first.Token {
			t.Fatal("failed acknowledgement changed the pending token")
		}
	})
}

// hideBeforeEnds deletes a channel, in a transaction of its own, after the
// batch's rows were read and just before its channel positions are written.
type hideBeforeEnds struct {
	*sql.Tx
	db      *store.DB
	channel int64
}

func (x hideBeforeEnds) ExecContext(ctx context.Context, stmt string, args ...any) (sql.Result, error) {
	if strings.HasPrefix(stmt, "INSERT INTO batch_channels") {
		s := channels.NewStore(x.db)
		if err := x.db.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := s.LockLive(ctx, tx, x.channel); err != nil {
				return err
			}
			return s.Hide(ctx, tx, x.channel)
		}); err != nil {
			return nil, err
		}
	}
	return x.Tx.ExecContext(ctx, stmt, args...)
}

func TestReceive_ChannelDeletedDuringBatch(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db, ctx := env.DB, t.Context()
		r := newReceiver(t, env, 2)
		r.send(t, 0, nil, "", "deleted")
		kept := r.send(t, 1, nil, "", "kept")
		var first delivery.Batch
		if err := db.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, db.Dialect(), r.caller.IdentityID()); err != nil {
				return err
			}
			var err error
			first, err = delivery.ReceiveOn(sessionStore(db, 100), ctx, hideBeforeEnds{tx, db, r.subs[0].ChannelID}, r.params(10, ""))
			return err
		}); err != nil {
			t.Fatalf("receive beside a channel's deletion: %v", err)
		}
		again := r.receive(t, r.params(10, ""))
		checkMessages(t, again, kept)
		if again.Token != first.Token {
			t.Fatal("the pending batch changed")
		}
		checkMessages(t, r.receive(t, r.params(10, first.Token)))
		r.checkCursor(t, 1, kept, 0)
	})
}

func (r receiver) inbox(t *testing.T) delivery.Subscription {
	t.Helper()
	db, ctx := r.env.DB, t.Context()
	d := db.Dialect()
	who := r.caller.IdentityID()
	var inbox delivery.Subscription
	if err := db.SQL().QueryRowContext(ctx, "SELECT s.id,s.channel_id FROM subscriptions s JOIN channels c ON c.id=s.channel_id WHERE c.kind='inbox' AND s.identity_id="+d.Placeholder(1), who).Scan(&inbox.ID, &inbox.ChannelID); err != nil {
		t.Fatal(err)
	}

	return inbox
}

func TestReceive_InboxSettingsAndDirectGrant(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		db, ctx := env.DB, t.Context()
		who := r.caller.IdentityID()
		d := db.Dialect()
		inbox := r.inbox(t)
		r.subs = append(r.subs, inbox)
		dm := r.send(t, 1, nil, "", "inbox")
		direct := r.send(t, 0, nil, "", "direct permission")
		grant, err := channels.CreationEntry(who, "", []string{"read"})
		if err != nil {
			t.Fatal(err)
		}
		if err := channels.SetACLForTest(ctx, db, r.subs[0].ChannelID, []access.Entry{grant}); err != nil {
			t.Fatal(err)
		}
		off := delivery.NewStore(db, channels.NewStore(db), delivery.Options{Inboxes: false, SessionLease: time.Minute, SessionRetention: time.Hour})
		var first delivery.Batch
		if err := db.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, who); err != nil {
				return err
			}
			var e error
			p := r.params(20, "")
			p.Settings = access.NewSettings(false, false)
			first, e = off.Receive(ctx, tx, p)
			return e
		}); err != nil {
			t.Fatal(err)
		}
		checkMessages(t, first, direct)
		second := r.receive(t, r.params(20, first.Token))
		checkMessages(t, second, dm)
		r.checkCursor(t, 1, 0, 0)
		if second.Messages[0].ChannelID != inbox.ChannelID {
			t.Fatal("inbox message changed channel")
		}
	})
}

// A subscription and an everyone grant cannot bypass the scope gate.
// Seed the stale membership through the store directly, since the handler
// correctly refuses this subscription before it ever calls the store.
func TestReceive_ScopeGate(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		sid := fixture.NewScope(t, env, env.Unique("receive"))
		who := fixture.NewAgent(t, env, fixture.WithScope(sid))
		caller, err := tokens.NewStore(db).Lookup(ctx, credential.Hash(who.Token))
		if err != nil {
			t.Fatal(err)
		}
		r := receiver{env: env, caller: caller}
		outside := newReceiver(t, env, 1)
		outside.send(t, 0, nil, "", "outside")
		for _, ch := range []int64{outside.subs[0].ChannelID, fixture.NewChannel(t, env, who)} {
			sub, ok, err := subscribe(ctx, db, who.ID, ch, true)
			if err != nil || !ok {
				t.Fatalf("create test subscription: %v, %v", ok, err)
			}
			r.subs = append(r.subs, sub)
		}
		r.session = openFor(t, db, sessionStore(db, 100), who.ID, delivery.OpenParams{})
		eligible := r.send(t, 1, nil, "", "inside")
		first := r.receive(t, r.params(20, ""))
		checkMessages(t, first, eligible)
		if next := r.receive(t, r.params(20, first.Token)); next.Token != "" {
			t.Fatal("cross-scope message remained eligible")
		}
		r.checkCursor(t, 0, 0, 0)
		r.checkMark(t, 0, 0)
		r.checkCursor(t, 1, eligible, 0)
	})
}

func TestReceive_RollbackPreservesPending(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		one := r.send(t, 0, nil, "", "one")
		two := r.send(t, 0, nil, "", "two")
		first := r.receive(t, r.params(1, ""))
		checkMessages(t, first, one)
		db, ctx := env.DB, t.Context()
		before := fixture.ReadSessionLease(t, db, r.session.View.ID())
		rollback := errors.New("discard this receive")
		var attempted delivery.Batch
		err := db.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, db.Dialect(), r.caller.IdentityID()); err != nil {
				return err
			}
			var err error
			attempted, err = sessionStore(db, 100).Receive(ctx, tx, r.params(1, first.Token))
			if err != nil {
				return err
			}
			return rollback
		})
		if !errors.Is(err, rollback) {
			t.Fatal(err)
		}
		checkMessages(t, attempted, two)
		if !before.Equal(fixture.ReadSessionLease(t, db, r.session.View.ID())) {
			t.Fatal("rolled back receive renewed lease")
		}
		r.checkCursor(t, 0, 0, 0)
		r.checkMark(t, 0, 0)
		again := r.receive(t, r.params(1, ""))
		checkMessages(t, again, one)
		next := r.receive(t, r.params(1, first.Token))
		checkMessages(t, next, two)
		if first.Token != again.Token || next.Token != attempted.Token || first.Token == next.Token {
			t.Fatal("rollback lost pending batch or consumed a batch number")
		}
	})
}

func TestReceive_GroupedPages(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 10)
		mine := r.send(t, 0, &r.session.View, "", "own")
		r.grow(t, mine, 1, 3)
		next := r.send(t, 0, nil, "", "first eligible")
		for i := 1; i < 10; i++ {
			r.send(t, i, nil, "", "later")
		}
		r.grow(t, next, 10, 40)
		first, reads := r.logged(t, r.params(3, ""))
		checkMessages(t, first, next, next+1, next+2)
		for i, sub := range r.subs {
			pages := reads[sub.ChannelID]
			if len(pages) == 0 || pages[0].rows != 3 {
				t.Fatalf("subscription %d: expected a full first page", i)
			}
			if i == 0 && (len(pages) != 2 || pages[1].args[1] != mine+2) {
				t.Fatal("grouped read failed to refill the exhausted channel first")
			}
			if i != 0 && len(pages) != 1 {
				t.Fatal("unexpected refill")
			}
		}
		checkMessages(t, r.receive(t, r.params(3, first.Token)), next+3, next+4, next+5)
		r.checkCursor(t, 0, next, 0)
		r.checkCursor(t, 1, next+1, 0)
		r.checkCursor(t, 2, next+2, 0)
		r.checkCursor(t, 3, 0, 0)
	})
}

// Two full streams fall out of step. A grouped refill must seek above
// each stream's fetched tail, even while one still has buffered rows.
// Only consumed rows move the cursor at acknowledgement.
func TestReceive_InterleavedRefills(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		const count = 4
		r := newReceiver(t, env, 2)
		first := r.send(t, 0, &r.session.View, "", "own")
		r.send(t, 1, &r.session.View, "", "own")
		r.grow(t, first, 2, 2*count*5)
		a := r.send(t, 0, nil, "", "a")
		b := r.send(t, 1, nil, "", "b")
		batch, reads := r.logged(t, r.params(count, ""))
		if batch.Token == "" || len(batch.Messages) != 0 {
			t.Fatal("expected a progress token before the two deliverable messages")
		}
		for i, sub := range r.subs {
			pages := reads[sub.ChannelID]
			if len(pages) != 5 {
				t.Fatalf("stream %d got %d pages", i, len(pages))
			}
			for j, page := range pages {
				if page.round != j+1 || page.rows != count {
					t.Fatalf("stream %d page %d has %d rows in statement %d", i, j+1, page.rows, page.round)
				}
			}
			r.checkCursor(t, i, 0, 0)
		}
		replay := r.receive(t, r.params(count, ""))
		if replay.Token != batch.Token || len(replay.Messages) != 0 {
			t.Fatal("replay advanced the batch")
		}
		checkMessages(t, r.receive(t, r.params(count, batch.Token)), a, b)
		// The first channel used its final page first. The other has one
		// prefetched message still waiting when the five-page limit cuts.
		r.checkCursor(t, 0, a-2, 0)
		r.checkCursor(t, 1, a-3, 0)
	})
}

func TestReceive_RefillKeepsBufferedItems(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 2)
		own := r.send(t, 0, &r.session.View, "", "own")
		r.grow(t, own, 1, 3)
		first := r.send(t, 0, nil, "", "before the second channel")
		r.send(t, 1, &r.session.View, "", "own")
		a := r.send(t, 1, nil, "", "buffered")
		b := r.send(t, 1, nil, "", "buffered")
		c := r.send(t, 1, nil, "", "prefetched")
		d := r.send(t, 0, nil, "", "later")
		out, reads := r.logged(t, r.params(3, ""))
		checkMessages(t, out, first, a, b)
		for i, sub := range r.subs {
			pages := reads[sub.ChannelID]
			if len(pages) != 2 || pages[1].round != 2 {
				t.Fatalf("stream %d missing from second read", i)
			}
		}
		checkMessages(t, r.receive(t, r.params(3, out.Token)), c, d)
		r.checkCursor(t, 0, first, 0)
		r.checkCursor(t, 1, b, 0)
	})
}

// Each first page has one own row and three deliverable rows. Once
// the first channel runs out, only one slot remains in the batch.
func TestReceive_RefillOnlyWhenNeeded(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 2)
		var first int64
		for i := range r.subs {
			r.send(t, i, &r.session.View, "", "own")
			seq := r.send(t, i, nil, "", "deliverable")
			if i == 0 {
				first = seq
			}
			r.grow(t, seq, 1, 7)
		}
		batch, reads := r.logged(t, r.params(4, ""))
		checkMessages(t, batch, first, first+1, first+2, first+3)
		if len(reads[r.subs[0].ChannelID]) != 2 || len(reads[r.subs[1].ChannelID]) != 1 {
			t.Fatal("refill included a channel with enough buffered messages")
		}
		checkMessages(t, r.receive(t, r.params(4, batch.Token)), first+4, first+5, first+6, first+8)
		r.checkCursor(t, 1, 0, 0)
	})
}

// A byte cut may come before any of the omitted stream's rows. Its own
// messages must still be skipped only on the next batch.
func TestReceive_RefillBeforeByteCut(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 2)
		start := r.send(t, 0, &r.session.View, "", "own")
		r.grow(t, start, 1, 5)
		body := strings.Repeat("x", 65536)
		first := r.send(t, 0, nil, "", body)
		r.grow(t, first, 1, 15)
		big := r.send(t, 0, nil, "s", body)
		r.send(t, 1, &r.session.View, "", "own")
		next := r.send(t, 1, nil, "", "later")
		r.grow(t, next, 1, 19)
		out, reads := r.logged(t, r.params(20, ""))
		checkMessages(t, out, consecutive(first, 15)...)
		if len(reads[r.subs[0].ChannelID]) != 2 || len(reads[r.subs[1].ChannelID]) != 1 {
			t.Fatal("unexpected refill before the byte limit")
		}
		checkMessages(t, r.receive(t, r.params(2, out.Token)), big, next)
		r.checkCursor(t, 0, big-1, 0)
		r.checkCursor(t, 1, 0, 0)
	})
}
