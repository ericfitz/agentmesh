//go:build store

package delivery_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func watchOf(r receiver) delivery.WatchQuery {
	return delivery.WatchQuery{IdentityID: r.caller.IdentityID(), SessionID: r.session.View.ID()}
}

func TestWatch_ArmAndReplace(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db, ctx := env.DB, t.Context()
		r := newReceiver(t, env, 1)
		w := watchOf(r)
		s := sessionStore(db, 100)
		gen, counter := r.watchState(t)
		before, err := db.Now(ctx)
		if err != nil {
			t.Fatal(err)
		}
		one, err := s.ArmWatch(ctx, w.IdentityID, w.SessionID, 30*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if g, c := r.watchState(t); g != one || one != gen+1 || c != counter+1 {
			t.Fatalf("arm: generation=%d returned=%d counter=%d; expected %d/%d", g, one, c, gen+1, counter+1)
		}
		after, err := db.Now(ctx)
		if err != nil {
			t.Fatal(err)
		}
		lease := fixture.ReadSessionLease(t, db, w.SessionID)
		if lease.Before(before.Add(89*time.Second)) || lease.After(after.Add(91*time.Second)) {
			t.Fatal("wrong armed lease")
		}
		if touched, err := s.Touch(ctx, w.IdentityID, w.SessionID); err != nil || !touched.Equal(lease) {
			t.Fatalf("touch shortened armed lease: %v", err)
		}
		two, err := s.ArmWatch(ctx, w.IdentityID, w.SessionID, 45*time.Second)
		if err != nil || two != one+1 {
			t.Fatalf("replacement: generation=%d err=%v", two, err)
		}
		later := fixture.ReadSessionLease(t, db, w.SessionID)
		if !later.After(lease) {
			t.Fatal("longer replacement did not extend lease")
		}
		three, err := s.ArmWatch(ctx, w.IdentityID, w.SessionID, time.Second)
		if err != nil || three != two+1 || !fixture.ReadSessionLease(t, db, w.SessionID).Equal(later) {
			t.Fatalf("short replacement did not preserve armed lease: %v", err)
		}
		if g, c := r.watchState(t); g != three || c != counter+3 {
			t.Fatal("wrong generation or counter after rearming")
		}
		if !closeFor(t, db, s, w.IdentityID, w.SessionID) {
			t.Fatal("expected open session")
		}
		if _, err := s.ArmWatch(ctx, w.IdentityID, w.SessionID, time.Second); !errors.Is(err, ports.ErrSessionNotFound) {
			t.Fatalf("closed arm: %v", err)
		}
	})
}

// Only the successful rotation of this session invalidates the watch. A
// foreign or already spent token follows the normal open policy.
func TestWatch_ResumeInvalidatesOnce(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 0)
		db, ctx := env.DB, t.Context()
		who, id := r.caller.IdentityID(), r.session.View.ID()
		s := sessionStoreWithLimit(db, 100, 1)
		if _, err := s.ArmWatch(ctx, who, id, 30*time.Second); err != nil {
			t.Fatal(err)
		}
		gen, counter := r.watchState(t)
		lease := fixture.ReadSessionLease(t, db, id)
		check := func(delta int64) {
			t.Helper()
			if g, c := r.watchState(t); g != gen+delta || c != counter+delta || !fixture.ReadSessionLease(t, db, id).Equal(lease) {
				t.Fatalf("expected generation and counter to change by %d with the armed lease intact, got %d and %d", delta, g-gen, c-counter)
			}
		}
		params := delivery.OpenParams{ResumeToken: r.session.ResumeToken}
		other := fixture.NewAgent(t, env)
		fresh := openFor(t, db, s, other.ID, params)
		if fresh.Resumed || fresh.View.ID() == id {
			t.Fatal("foreign token resumed")
		}
		if _, err := doOpen(ctx, db, s, who, delivery.OpenParams{ResumeToken: fresh.ResumeToken}); !errors.Is(err, delivery.ErrSessionLimit) {
			t.Fatalf("foreign token at capacity: %v", err)
		}
		check(0)
		rotated := openFor(t, db, s, who, params)
		if !rotated.Resumed || rotated.View.ID() != id {
			t.Fatal("valid rotation did not resume in place")
		}
		check(1)
		if _, err := doOpen(ctx, db, s, who, params); !errors.Is(err, delivery.ErrSessionLimit) {
			t.Fatalf("spent token at capacity: %v", err)
		}
		check(1)
		// A valid-looking token outside retention opens a fresh session.
		// Expiry cleanup must not invalidate another session's current hold.
		roomy := sessionStoreWithLimit(db, 100, 2)
		expired := openFor(t, db, roomy, who, delivery.OpenParams{})
		fixture.MoveSessionLease(t, env, expired.View.ID(), -2*time.Hour)
		replacement := openFor(t, db, roomy, who, delivery.OpenParams{ResumeToken: expired.ResumeToken})
		if replacement.Resumed || replacement.View.ID() == expired.View.ID() {
			t.Fatal("expired token resumed")
		}
		check(1)
	})
}

func TestWatch_NoRevival(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db, ctx := env.DB, t.Context()
		r := newReceiver(t, env, 0)
		w := watchOf(r)
		s := sessionStore(db, 100)
		_, err := s.ArmWatch(ctx, w.IdentityID, w.SessionID, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		fixture.MoveSessionLease(t, env, w.SessionID, -time.Minute)
		lapsed := fixture.ReadSessionLease(t, db, w.SessionID)
		g, c := r.watchState(t)
		if _, err := s.ArmWatch(ctx, w.IdentityID, w.SessionID, time.Second); !errors.Is(err, ports.ErrSessionLapsed) {
			t.Fatalf("lapsed arm: %v", err)
		}
		other := fixture.NewAgent(t, env)
		if _, err := s.ArmWatch(ctx, other.ID, w.SessionID, time.Second); !errors.Is(err, ports.ErrSessionNotFound) {
			t.Fatalf("other identity learned lapse: %v", err)
		}
		if g2, c2 := r.watchState(t); g2 != g || c2 != c || !fixture.ReadSessionLease(t, db, w.SessionID).Equal(lapsed) {
			t.Fatal("a failed arm revived a lapsed session")
		}
	})
}

type watchLog struct {
	dialect.Queryer
	widths     []int
	statements []string
	args       [][]any
}

func (l *watchLog) QueryContext(ctx context.Context, stmt string, args ...any) (*sql.Rows, error) {
	l.widths = append(l.widths, len(args))
	l.statements = append(l.statements, stmt)
	l.args = append(l.args, slices.Clone(args))
	return l.Queryer.QueryContext(ctx, stmt, args...)
}

func TestWatch_Generations(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db, ctx := env.DB, t.Context()
		s := sessionStore(db, 100)
		r := newReceiver(t, env, 0)
		w := watchOf(r)
		gen, err := s.ArmWatch(ctx, w.IdentityID, w.SessionID, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct{ n, width int }{{1, 10}, {10, 10}, {11, 100}, {101, 1000}, {1000, 1000}} {
			ids := make([]int64, tc.n)
			for i := range ids {
				ids[i] = w.SessionID + int64(i)
			}
			log := &watchLog{Queryer: db.SQL()}
			got, err := s.Generations(ctx, log, ids)
			if err != nil || len(got) != 1 || got[w.SessionID] != gen || len(log.widths) != 1 || log.widths[0] < tc.width || log.widths[0] > tc.width+1 {
				t.Fatalf("n=%d widths=%v results=%v err=%v", tc.n, log.widths, got, err)
			}
		}
		if _, err := s.Generations(ctx, db.SQL(), make([]int64, 1001)); err == nil {
			t.Fatal("oversized generation query")
		}
		if !closeFor(t, db, s, w.IdentityID, w.SessionID) {
			t.Fatal("expected open session")
		}
		if got, err := s.Generations(ctx, db.SQL(), []int64{w.SessionID}); err != nil || len(got) != 0 {
			t.Fatalf("closed generation: %v %v", got, err)
		}
	})
}

func checkWake(t *testing.T, db *store.DB, w delivery.WatchQuery, high int64, count int, channels ...int64) {
	t.Helper()
	s := sessionStore(db, 100)
	hits, err := s.HasDeliverable(t.Context(), db.SQL(), []delivery.WatchQuery{w}, nil)
	if err != nil || hits[w.SessionID] != (count > 0) {
		t.Fatalf("detection %v, want count %d, err %v", hits, count, err)
	}
	got, err := s.Deliverable(t.Context(), db.SQL(), []delivery.WatchQuery{w})
	if err != nil {
		t.Fatal(err)
	}
	wake, ok := got[w.SessionID]
	if ok != (count > 0) || wake.Highest != high || wake.Count != count || wake.Capped != (count >= 100) || !slices.Equal(wake.Channels, channels) {
		t.Fatalf("got %+v, want seq %d count %d channels %v", got, high, count, channels)
	}
}

func TestWatch_WakesBehindOwnBacklog(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		const count = 20
		r := newReceiver(t, env, 1)
		w := watchOf(r)
		first := r.send(t, 0, &r.session.View, "", "mine")
		r.grow(t, first, 1, 10*count)
		checkWake(t, env.DB, w, 0, 0)
		seq := r.send(t, 0, nil, "", "sessionless")
		batch := r.receive(t, r.params(count, ""))
		if len(batch.Messages) != 0 || batch.Token == "" {
			t.Fatal("wanted token-only progress")
		}
		if _, err := sessionStore(env.DB, 100).ArmWatch(t.Context(), w.IdentityID, w.SessionID, time.Second); err != nil {
			t.Fatal(err)
		}
		checkWake(t, env.DB, w, seq, 1, r.subs[0].ChannelID)
	})
}

func TestWatch_Deliverable(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db, ctx := env.DB, t.Context()
		s := sessionStore(db, 100)
		r := newReceiver(t, env, 2)
		w := watchOf(r)
		another := r
		another.session = openFor(t, db, s, w.IdentityID, delivery.OpenParams{})
		other := watchOf(another)
		a, b := r.subs[0].ChannelID, r.subs[1].ChannelID
		r.send(t, 0, &r.session.View, "", "mine")
		seq := r.send(t, 0, nil, "", "first")
		pending := r.receive(t, r.params(1, ""))
		checkMessages(t, pending, seq)
		checkWake(t, db, w, 0, 0)
		checkWake(t, db, other, seq, 2, a)
		second := r.send(t, 1, &another.session.View, "", "other")
		last := r.send(t, 0, nil, "", "more")
		checkWake(t, db, w, last, 2, a, b)
		checkWake(t, db, other, last, 3, a)
		f := w
		f.Filter = []int64{b}
		checkWake(t, db, f, second, 1, b)
		f.Filter = []int64{}
		checkWake(t, db, f, 0, 0)
		f.Filter = nil
		f.After = &second
		checkWake(t, db, f, last, 1, a)
		f.After = &last
		checkWake(t, db, f, 0, 0)
		zero := int64(0)
		f.After = &zero
		checkWake(t, db, f, last, 2, a, b) // pending seq is still excluded
		// A single statement must not mix after values, filters or owners.
		other.After = &seq
		log := &watchLog{Queryer: db.SQL()}
		got, err := s.Deliverable(ctx, log, []delivery.WatchQuery{f, other})
		if err != nil || len(got) != 2 || got[w.SessionID].Count != 2 || got[other.SessionID].Count != 1 || len(log.widths) != 1 {
			t.Fatalf("combined wake: %+v %v queries=%d", got, err, len(log.widths))
		}
		foreign := w
		foreign.IdentityID = fixture.NewAgent(t, env).ID
		checkWake(t, db, foreign, 0, 0)
		if err := channels.SetACLForTest(ctx, db, a, nil); err != nil {
			t.Fatal(err)
		}
		checkWake(t, db, w, second, 1, b)
		grant, err := channels.CreationEntry(w.IdentityID, "", []string{"read"})
		if err != nil {
			t.Fatal(err)
		}
		if err := channels.SetACLForTest(ctx, db, a, []access.Entry{grant}); err != nil {
			t.Fatal(err)
		}
		checkWake(t, db, w, last, 2, a, b)
		if !closeFor(t, db, s, w.IdentityID, w.SessionID) {
			t.Fatal("expected open session")
		}
		checkWake(t, db, w, 0, 0)
		if _, err := s.Deliverable(ctx, db.SQL(), make([]delivery.WatchQuery, 1001)); err == nil {
			t.Fatal("oversized watch query")
		}
	})
}

// Counts cap across channels. A later channel still contributes its
// exact name and high seq after an earlier one has exceeded the limit.
func TestRule_delivery_31_CountCapped(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db := env.DB
		r := newReceiver(t, env, 2)
		w := watchOf(r)
		a, b := r.subs[0].ChannelID, r.subs[1].ChannelID
		sender := newReceiver(t, env, 0)
		sender.subs = r.subs
		first := sender.send(t, 0, nil, "", "other")
		sender.grow(t, first, 1, 50000)
		// The 50,000 rows take long enough to lapse the lease. Keep the watcher live.
		fixture.MoveSessionLease(t, env, w.SessionID, time.Hour)
		last := first + 49999
		for _, n := range []int{99, 100, 150, 50000} {
			floor := last - int64(n)
			w.After = &floor
			checkWake(t, db, w, last, min(n, 100), a)
		}
		// All 50,000 rows are eligible and sessionless. In general the probe
		// also passes over the watcher's own messages (TestWatch_WakesBehindOwnBacklog)
		// and at most 100 pending items across its one unacked receive batch.
		s := sessionStore(db, 100)
		probe := &watchLog{Queryer: db.SQL()}
		hits, err := s.HasDeliverable(t.Context(), probe, []delivery.WatchQuery{w}, nil)
		if err != nil || len(probe.statements) != 1 || !hits[w.SessionID] {
			t.Fatalf("bounded detection: %d queries, hit=%t, %v", len(probe.statements), hits[w.SessionID], err)
		}
		log := &watchLog{Queryer: db.SQL()}
		a50, err := s.Deliverable(t.Context(), log, []delivery.WatchQuery{w})
		if err != nil || len(log.statements) != 1 || a50[w.SessionID].Count != delivery.MaxWakeCount || !a50[w.SessionID].Capped {
			t.Fatalf("bounded group read: %d queries, %v", len(log.statements), err)
		}
		other := sender.send(t, 1, nil, "", "other")
		sender.grow(t, other, 1, 60)
		floor := last - 60
		w.After = &floor
		checkWake(t, db, w, other+59, 100, a, b)
		w.After = nil
		checkWake(t, db, w, other+59, 100, a, b)
		w.Filter = []int64{b}
		checkWake(t, db, w, other+59, 60, b)
	})
}

// The latest 150 messages cannot contribute to any of the four
// response fields once the watcher loses read access.
func TestRule_delivery_31_CountCappedAfterReadLoss(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 2)
		sender := newReceiver(t, env, 0)
		sender.subs = r.subs
		w := watchOf(r)
		a, b := r.subs[0].ChannelID, r.subs[1].ChannelID
		var last int64
		for range 3 {
			last = sender.send(t, 0, nil, "", "readable")
		}
		first := sender.send(t, 1, nil, "", "temporarily readable")
		sender.grow(t, first, 1, 150)
		checkWake(t, env.DB, w, first+149, 100, a, b)
		if err := channels.SetACLForTest(t.Context(), env.DB, b, nil); err != nil {
			t.Fatal(err)
		}
		checkWake(t, env.DB, w, last, 3, a)
	})
}

func TestWatch_GroupedRanges(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		s := sessionStore(db, 100)
		a := newReceiver(t, env, 2)
		b, c := a, a
		b.session = openFor(t, db, s, a.caller.IdentityID(), delivery.OpenParams{})
		c.session = openFor(t, db, s, a.caller.IdentityID(), delivery.OpenParams{})
		first := a.send(t, 0, &a.session.View, "", "one")
		second := a.send(t, 0, &b.session.View, "", "two")
		third := a.send(t, 0, nil, "", "three")
		a.send(t, 0, &a.session.View, "", "four")
		fifth := a.send(t, 0, &b.session.View, "", "five")
		last := a.send(t, 1, nil, "", "six")
		checkMessages(t, a.receive(t, a.params(2, "")), second, third)
		checkMessages(t, b.receive(t, b.params(1, "")), first)

		// Three overlapping intervals, two pending batches, two origins and
		// sessionless messages. No recipient can borrow another's exclusions.
		wa, wb, wc := watchOf(a), watchOf(b), watchOf(c)
		zero := int64(0)
		wa.After = &zero
		wb.After = &first
		wc.After = &second
		wc.Filter = []int64{a.subs[0].ChannelID}
		group := []delivery.WatchQuery{wc, wb, wa}
		log := &watchLog{Queryer: db.SQL()}
		hits, err := s.HasDeliverable(ctx, log, group, nil)
		if err != nil || len(hits) != 3 || !hits[wa.SessionID] || !hits[wb.SessionID] || !hits[wc.SessionID] {
			t.Fatalf("detection %v %v", hits, err)
		}
		got, err := s.Deliverable(ctx, log, group)
		if err != nil || len(got) != 3 {
			t.Fatalf("summary %+v %v", got, err)
		}
		for _, tc := range []struct {
			id, high int64
			count    int
			channels []int64
		}{
			{wa.SessionID, last, 2, []int64{a.subs[0].ChannelID, a.subs[1].ChannelID}},
			{wb.SessionID, last, 3, []int64{a.subs[0].ChannelID, a.subs[1].ChannelID}},
			{wc.SessionID, fifth, 3, wc.Filter},
		} {
			ans := got[tc.id]
			if ans.Highest != tc.high || ans.Count != tc.count || !slices.Equal(ans.Channels, tc.channels) {
				t.Fatalf("session %d: got %+v want %+v", tc.id, ans, tc)
			}
		}
		if len(log.statements) != 2 || !strings.Contains(log.statements[0], " FETCH FIRST 1 ROWS ONLY") || !strings.Contains(log.statements[1], " FETCH FIRST 100 ROWS ONLY") {
			t.Fatal("expected distinct SQL texts for detection and closing")
		}
		// Optional afters and group size within one padding bucket do not
		// change the statement text seen by the database.
		plain := []delivery.WatchQuery{watchOf(a)}
		if _, err := s.HasDeliverable(ctx, log, plain, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Deliverable(ctx, log, plain); err != nil {
			t.Fatal(err)
		}
		if len(log.statements) != 4 || log.statements[0] != log.statements[2] || log.statements[1] != log.statements[3] {
			t.Fatal("unexpected watch SQL shape")
		}
		// Channel 1 changed. C's filter names channel 0 only, so it cannot
		// match the event even though it has other waiting messages.
		changed := []int64{a.subs[1].ChannelID}
		hits, err = s.HasDeliverable(ctx, log, group, changed)
		if err != nil || len(hits) != 2 || !hits[wa.SessionID] || !hits[wb.SessionID] || hits[wc.SessionID] {
			t.Fatalf("event filter %v, err=%v", hits, err)
		}
		if len(log.statements) != 5 || !strings.Contains(log.statements[4], "sub.channel_id IN ") {
			t.Fatal("event did not narrow the cursor read")
		}
		if hits, err = s.HasDeliverable(ctx, log, group, []int64{}); err != nil || len(hits) != 0 || len(log.statements) != 5 {
			t.Fatal("empty change interval ran a full probe")
		}
	})
}

// A wider interval must keep every candidate, never truncate a wake.
func TestWatch_ChangedChannels(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db, ctx := env.DB, t.Context()
		s := sessionStore(db, 100)
		a, b := newReceiver(t, env, 1), newReceiver(t, env, 1)
		first := a.send(t, 0, nil, "", "before")
		next := b.send(t, 0, nil, "", "changed")
		last := b.send(t, 0, nil, "", "also changed")
		a.send(t, 0, nil, "", "after")
		changed, err := s.ChangedChannels(ctx, first, last)
		if err != nil || !slices.Equal(changed, []int64{b.subs[0].ChannelID}) {
			t.Fatalf("range %d..%d: %v %v", next, last, changed, err)
		}
		both := []int64{a.caller.IdentityID(), b.caller.IdentityID()}
		got, err := s.SubscribedIdentities(ctx, both, changed)
		if err != nil || len(got) != 1 || !got[both[1]] {
			t.Fatalf("subscribed: %v %v", got, err)
		}
		if empty, err := s.ChangedChannels(ctx, next, next); err != nil || len(empty) != 0 || empty == nil {
			t.Fatal("empty interval must have no candidates")
		}
		if _, err := s.SubscribedIdentities(ctx, make([]int64, 1001), changed); err == nil {
			t.Fatal("oversized candidate group")
		}
		if _, err := s.SubscribedIdentities(ctx, both, make([]int64, 1001)); err == nil {
			t.Fatal("oversized channel list")
		}
	})
}

func TestWatch_LapsedDuringArm(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db, ctx := env.DB, t.Context()
		r := newReceiver(t, env, 1)
		w := watchOf(r)
		gen, counter := r.watchState(t)
		lease := fixture.ReadSessionLease(t, db, w.SessionID)
		err := db.InTx(ctx, func(tx *sql.Tx) error {
			x := expireBeforeSave{tx, db.Dialect(), w.SessionID}
			return delivery.ArmSessionOn(sessionStore(db, 100), ctx, x, w.IdentityID, w.SessionID, time.Second)
		})
		if !errors.Is(err, ports.ErrSessionLapsed) {
			t.Fatalf("arm at expiry returned %v, want session lapsed", err)
		}
		if g, c := r.watchState(t); g != gen || c != counter {
			t.Fatalf("lapsed arm changed generation %d->%d or counter %d->%d", gen, g, counter, c)
		}
		if !lease.Equal(fixture.ReadSessionLease(t, db, w.SessionID)) {
			t.Fatal("lapsed arm renewed the session")
		}
	})
}
