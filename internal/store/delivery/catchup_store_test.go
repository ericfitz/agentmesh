//go:build store

package delivery_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// The sequence numbers are global, so use the values returned by real appends.
// Count and age expectations below are positions in this channel alone.
type window struct {
	env *storetest.Env
	who int64
	sub delivery.Subscription
	seq []int64
}

func newWindow(t *testing.T, env *storetest.Env, n int) window {
	t.Helper()
	return newWindowFor(t, env, fixture.NewAgent(t, env), n)
}

func newWindowFor(t *testing.T, env *storetest.Env, a fixture.Agent, n int) window {
	t.Helper()
	ch := fixture.NewChannel(t, env, a)
	ctx, db := t.Context(), env.DB
	sub, _, err := subscribe(ctx, db, a.ID, ch, true)
	if err != nil {
		t.Fatal(err)
	}
	w := window{env: env, who: a.ID, sub: sub}
	m := messages.NewStore(db)
	for range n {
		var result messages.Appended
		if err := db.InTx(ctx, func(tx *sql.Tx) error {
			sender, e := idrow.LockLive(ctx, tx, db.Dialect(), a.ID)
			if e != nil {
				return e
			}
			result, e = m.Append(ctx, tx, messages.NewMessage{Sender: sender, ChannelID: ch, Content: "message"})
			return e
		}); err != nil {
			t.Fatal(err)
		}
		w.seq = append(w.seq, result.Seq)
	}
	return w
}

func (w window) age(t *testing.T, through int64) {
	t.Helper()
	d := w.env.DB.Dialect()
	p := d.Placeholder
	//nolint:gosec // Only dialect expressions are composed. The offset and IDs are bound.
	if _, err := w.env.Owner.ExecContext(t.Context(), "UPDATE messages SET created_at="+d.NowPlusMillis(p(1))+" WHERE channel_id="+p(2)+" AND seq<="+p(3), (-2 * time.Hour).Milliseconds(), w.sub.ChannelID, through); err != nil {
		t.Fatal(err)
	}
}

func (w window) ack(t *testing.T, seq int64) {
	t.Helper()
	db := w.env.DB
	p := db.Dialect().Placeholder
	if _, err := db.SQL().ExecContext(t.Context(), "UPDATE subscriptions SET acked_seq="+p(1)+" WHERE id="+p(2), seq, w.sub.ID); err != nil {
		t.Fatal(err)
	}
}

func (w window) check(t *testing.T, id, sub, seq, gap int64) {
	t.Helper()
	db := w.env.DB
	p := db.Dialect().Placeholder
	var got int64
	var from sql.NullInt64
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT seq,gap_from_seq FROM cursors WHERE session_id="+p(1)+" AND subscription_id="+p(2), id, sub).Scan(&got, &from); err != nil {
		t.Fatal(err)
	}
	if got != seq || from != (sql.NullInt64{Int64: gap, Valid: gap != 0}) {
		t.Fatalf("cursor %d gap %v, want %d gap %d", got, from, seq, gap)
	}
}

func (w window) open(t *testing.T, backlog string, bound, requested int, seq, gap int64) delivery.Opened {
	t.Helper()
	db := w.env.DB
	v := openFor(t, db, sessionStore(db, bound), w.who, delivery.OpenParams{Backlog: backlog, CatchupMessages: requested})
	w.check(t, v.View.ID(), w.sub.ID, seq, gap)
	return v
}

func TestRule_delivery_21_AckedMarkStart(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		w := newWindow(t, env, 3)
		w.open(t, "all", 10, 0, 0, 0)
		w.ack(t, w.seq[1])
		w.open(t, "all", 10, 0, w.seq[1], 0)
		ch := fixture.NewChannel(t, env, fixture.NewAgent(t, env))
		sub, _, err := subscribe(t.Context(), env.DB, w.who, ch, false)
		if err != nil || sub.StartSeq <= 0 {
			t.Fatalf("subscribe: %v", err)
		}
		v := w.open(t, "recent", 10, 0, w.seq[1], 0)
		w.check(t, v.View.ID(), sub.ID, sub.StartSeq, 0)
	})
}

func TestRule_delivery_37_ResumeIgnoresBacklog(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		w := newWindow(t, env, 4)
		old := w.open(t, "recent", 2, 0, w.seq[2]-1, w.seq[0])
		w.ack(t, w.seq[3])
		got := openFor(t, env.DB, sessionStore(env.DB, 2), w.who, delivery.OpenParams{Backlog: "none", CatchupMessages: 1, ResumeToken: old.ResumeToken})
		if got.View.ID() != old.View.ID() || !got.Resumed {
			t.Fatal("session was not resumed")
		}
		w.check(t, got.View.ID(), w.sub.ID, w.seq[2]-1, w.seq[0])
	})
}

func TestRule_delivery_38_RecentWindow(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		w := newWindow(t, env, 5)
		w.age(t, w.seq[1])
		w.open(t, "", 4, 0, w.seq[2]-1, w.seq[0])
		w.open(t, "recent", 2, 0, w.seq[3]-1, w.seq[0])
		w.ack(t, w.seq[3])
		w.open(t, "recent", 2, 0, w.seq[3], 0)
	})
}

func TestRule_delivery_38_NoAgeEligible(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		w := newWindow(t, env, 3)
		w.age(t, w.seq[2])
		advanceCommitOrder(t, env.DB) // a later commit unrelated to this channel
		w.open(t, "recent", 5, 0, w.seq[2], w.seq[0])
	})
}

func TestRule_delivery_39_NoneAndAll(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		w := newWindow(t, env, 5)
		w.age(t, w.seq[4])
		high := advanceCommitOrder(t, env.DB)
		v := w.open(t, "none", 10, 0, high, w.seq[0])
		// The other subscription is the agent's empty inbox: none starts at the
		// same global commit boundary but must not manufacture a skipped message.
		db := env.DB
		p := db.Dialect().Placeholder
		var inbox int64
		if err := db.SQL().QueryRowContext(t.Context(), "SELECT id FROM subscriptions WHERE identity_id="+p(1)+" AND id<>"+p(2), w.who, w.sub.ID).Scan(&inbox); err != nil {
			t.Fatal(err)
		}
		w.check(t, v.View.ID(), inbox, high, 0)
		all := w.open(t, "all", 10, 0, 0, 0)
		w.check(t, all.View.ID(), inbox, 0, 0)
		w.open(t, "all", 2, 0, w.seq[3]-1, w.seq[0])
		w.ack(t, w.seq[2])
		w.open(t, "none", 10, 0, high, w.seq[3])
	})
}

func TestRule_delivery_40_GapRecorded(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		w := newWindow(t, env, 5)
		w.ack(t, w.seq[0])
		w.open(t, "recent", 2, 0, w.seq[3]-1, w.seq[1])
		var ack int64
		db := env.DB
		if err := db.SQL().QueryRowContext(t.Context(), "SELECT acked_seq FROM subscriptions WHERE id="+db.Dialect().Placeholder(1), w.sub.ID).Scan(&ack); err != nil || ack != w.seq[0] {
			t.Fatalf("mark moved to %d: %v", ack, err)
		}
	})
}

func TestRule_delivery_41_ServerBound(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		w := newWindow(t, env, 3)
		w.open(t, "all", 1, 10000, w.seq[2]-1, w.seq[0])
	})
}

func TestRule_delivery_43_LowerOfTheTwo(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		w := newWindow(t, env, 4)
		w.open(t, "recent", 3, 2, w.seq[2]-1, w.seq[0])
		w.open(t, "recent", 3, 4, w.seq[1]-1, w.seq[0])
		w.open(t, "all", 4, 1, w.seq[3]-1, w.seq[0])
	})
}

// TestRule_delivery_41_ChannelBound: the channel's own bound applies when it is
// the lowest, to that channel alone.
func TestRule_delivery_41_ChannelBound(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		w := newWindow(t, env, 4)
		bound := func(n *int64) {
			t.Helper()
			if err := env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
				return channels.NewStore(env.DB).SetCatchup(t.Context(), tx, w.sub.ChannelID, n)
			}); err != nil {
				t.Fatal(err)
			}
		}
		two, many := int64(2), int64(10000)
		bound(&two)
		w.open(t, "recent", 3, 0, w.seq[2]-1, w.seq[0])
		w.open(t, "all", 3, 1, w.seq[3]-1, w.seq[0])
		bound(&many)
		w.open(t, "all", 3, 0, w.seq[1]-1, w.seq[0])
		bound(nil)
		w.open(t, "recent", 3, 0, w.seq[1]-1, w.seq[0])
	})
}

func TestRule_delivery_44_MostRecentKept(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		w := newWindow(t, env, 3)
		// Unrelated sequence numbers cannot consume this channel's limit.
		high, _, err := counters.Read(t.Context(), env.DB.SQL(), env.DB.Dialect())
		if err != nil || high < w.seq[2] {
			t.Fatalf("counter %d: %v", high, err)
		}
		for range 3 {
			advanceCommitOrder(t, env.DB)
		}
		w.open(t, "recent", 2, 0, w.seq[1]-1, w.seq[0])
	})
}
