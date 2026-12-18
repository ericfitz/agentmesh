//go:build store

package messages_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

// The commit_order counter is server-wide: no test here runs in parallel.

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// view reads the sender's stored row: access views are built by stores only.
func view(t *testing.T, env *storetest.Env, a fixture.Agent) access.IdentityView {
	t.Helper()
	v, err := idrow.View(t.Context(), env.DB.SQL(), env.DB.Dialect(), a.ID)
	check(t, err)
	return v
}

// appendOn appends m in one transaction on db, holding the sender's row lock
// first (the caller's duty, Append's contract). pause runs after the append
// and before the commit.
func appendOn(ctx context.Context, db *store.DB, m messages.NewMessage, pause func()) (messages.Appended, error) {
	var out messages.Appended
	err := db.InTx(ctx, func(tx *sql.Tx) error {
		if m.Sender.ID() > 0 && !m.Sender.Retired() { // Append refuses the others itself
			if _, err := idrow.LockLive(ctx, tx, db.Dialect(), m.Sender.ID()); err != nil {
				return err
			}
		}
		var err error
		out, err = messages.NewStore(db).Append(ctx, tx, m)
		if err == nil && pause != nil {
			pause()
		}
		return err
	})
	return out, err
}

// maxLockRetries bounds appendRetrying. A lock timeout rolls the attempt back
// and consumes no seq, so a retried append is exactly one append.
const maxLockRetries = 3

// maxTotalRetries bounds the retries of all of TestRule_message_01_CommitOrder's
// appends together, so a run that starves its writers still fails.
const maxTotalRetries = 10

// appendRetrying is appendOn as a client of the API sees it: an append refused
// with a lock timeout (the retryable 503 of the contract) is sent again, at most
// maxLockRetries times. It returns how many retries it took (#105: on the ADB
// an append holds the channel for about 0.7 s and Oracle's WAIT 5 can give up
// after 4 s, so four writers on one channel can starve one of them).
func appendRetrying(ctx context.Context, db *store.DB, m messages.NewMessage, pause func()) (messages.Appended, int, error) {
	for retries := 0; ; retries++ {
		out, err := appendOn(ctx, db, m, pause)
		if err == nil || db.Class(err) != dialect.LockTimeout || retries == maxLockRetries {
			return out, retries, err
		}
	}
}

func send(t *testing.T, env *storetest.Env, ch int64, a fixture.Agent, content string) messages.Appended {
	t.Helper()
	out, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: content, SenderMayRead: true}, nil)
	check(t, err)
	return out
}

func reply(t *testing.T, env *storetest.Env, ch int64, a fixture.Agent, to int64, content string) messages.Appended {
	t.Helper()
	out, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: content, ReplyTo: &to, SenderMayRead: true}, nil)
	check(t, err)
	return out
}

func history(t *testing.T, env *storetest.Env, q messages.HistoryQuery) messages.HistoryPage {
	t.Helper()
	if q.Limit == 0 {
		q.Limit = messages.MaxLimit
	}
	p, err := messages.NewStore(env.DB).History(t.Context(), env.DB.SQL(), q)
	check(t, err)
	return p
}

func seqs(items []messages.Message) []int64 {
	out := make([]int64, 0, len(items))
	for _, m := range items {
		out = append(out, m.Seq)
	}
	return out
}

func want(t *testing.T, what string, got []int64, w ...int64) {
	t.Helper()
	if !slices.Equal(got, w) {
		t.Fatalf("%s = %v, want %v", what, got, w)
	}
}

func p64(v int64) *int64 { return &v }

func all(int64) bool { return true }

func commitOrder(t *testing.T, env *storetest.Env) int64 {
	t.Helper()
	c, _, err := counters.Read(t.Context(), env.DB.SQL(), env.DB.Dialect())
	check(t, err)
	return c
}

func hide(t *testing.T, env *storetest.Env, id int64) {
	t.Helper()
	s := channels.NewStore(env.DB)
	ctx := t.Context()
	check(t, env.DB.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := s.LockLive(ctx, tx, id); err != nil {
			return err
		}
		return s.Hide(ctx, tx, id)
	}))
}

func ownerExec(t *testing.T, env *storetest.Env, stmt string, args ...any) {
	t.Helper()
	if _, err := env.Owner.ExecContext(context.WithoutCancel(t.Context()), stmt, args...); err != nil {
		t.Fatal(env.DB.Describe("test setup", err))
	}
}

func ownerInt(t *testing.T, env *storetest.Env, stmt string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := env.Owner.QueryRowContext(t.Context(), stmt, args...).Scan(&n); err != nil {
		t.Fatal(env.DB.Describe("test read", err))
	}
	return n
}

// visibleSeqs lists the channel's seqs in one statement: one snapshot.
func visibleSeqs(ctx context.Context, env *storetest.Env, ch int64) ([]int64, error) {
	rows, err := env.DB.SQL().QueryContext(ctx, "SELECT seq FROM messages WHERE channel_id = "+env.DB.Dialect().Placeholder(1)+" ORDER BY seq", ch)
	if err != nil {
		return nil, env.DB.Describe("reader", err)
	}
	defer func() { _ = rows.Close() }()
	var r []int64
	for rows.Next() {
		var s int64
		if err := rows.Scan(&s); err != nil {
			return nil, env.DB.Describe("reader scan", err)
		}
		r = append(r, s)
	}
	if err := rows.Err(); err != nil {
		return nil, env.DB.Describe("reader", err)
	}
	return r, nil
}

// TestRule_message_01_CommitOrder: four writers on two pools append 50
// messages each, pausing a random while before the commit, while a reader
// lists the visible seqs every few milliseconds. The visible set only grows
// (rows are never removed), so a read that shows a seq N while a seq M below
// N is missing, and a later read shows M, breaks message-01; it is enough to
// compare each read with the one before it.
func TestRule_message_01_CommitOrder(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		creator := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, creator)
		pools := []*store.DB{env.DB, env.SecondPool(t)}
		var senders [4]access.IdentityView
		for i := range senders {
			senders[i] = view(t, env, fixture.NewAgent(t, env))
		}
		// The appends are serialized by the counter whatever the pools: 200 of
		// them took 110 s on the ADB (about 0.55 s each) before the channel lock
		// added its round trips. Allow 1.5 s each, 300 s.
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Second)
		defer cancel()

		var reads [][]int64
		stop := make(chan struct{})
		readerDone := make(chan error, 1)
		go func() {
			for {
				r, err := visibleSeqs(ctx, env, ch)
				if err != nil {
					readerDone <- err
					return
				}
				reads = append(reads, r)
				select {
				case <-stop:
					// One more read: every commit is done, so it shows every seq.
					r, err := visibleSeqs(ctx, env, ch)
					if err == nil {
						reads = append(reads, r)
					}
					readerDone <- err
					return
				case <-time.After(3 * time.Millisecond):
				}
			}
		}()

		var wg sync.WaitGroup
		errs := make(chan error, len(senders))
		var timing appendTiming
		for i, sender := range senders {
			wg.Go(func() {
				for n := range 50 {
					start := time.Now()
					_, retries, err := appendRetrying(ctx, pools[i%2], messages.NewMessage{ChannelID: ch, Sender: sender, Content: fmt.Sprintf("w%d m%d", i, n), SenderMayRead: true},
						func() { time.Sleep(time.Duration(rand.IntN(6)) * time.Millisecond) }) //nolint:gosec // test jitter
					timing.record(i, start, time.Now(), retries, err)
					if err != nil {
						errs <- err
						return
					}
				}
			})
		}
		wg.Wait()
		close(stop)
		check(t, <-readerDone)
		close(errs)
		for err := range errs {
			t.Error(env.DB.Describe("writer", err))
		}
		// #105: always report the longest append and the longest gap between
		// commits, so a passing run shows how close it came to the lock wait.
		// On a failure the report also says whether commits kept flowing
		// while the failed append waited (starvation) or stopped (a stalled
		// holder).
		for _, line := range timing.report() {
			t.Log(line)
		}
		// The retry stands in for a client retrying the 503; it must not hide
		// starvation. More than a few retries in 200 appends fails the run.
		if timing.retries > maxTotalRetries {
			t.Errorf("%d lock-timeout retries in 200 appends, want at most %d (#105)", timing.retries, maxTotalRetries)
		}
		last := reads[len(reads)-1]
		if len(last) != 200 {
			t.Fatalf("final read has %d seqs, want 200", len(last))
		}
		for j := 1; j < len(reads); j++ {
			prev, cur := reads[j-1], reads[j]
			if len(cur) < len(prev) {
				t.Fatalf("read %d shows %d seqs after a read of %d", j, len(cur), len(prev))
			}
			in := make(map[int64]bool, len(prev))
			for _, s := range prev {
				in[s] = true
			}
			top := int64(0)
			if len(prev) > 0 {
				top = prev[len(prev)-1]
			}
			for _, s := range cur {
				if !in[s] && s < top {
					t.Fatalf("read %d shows seq %d, which read %d (up to seq %d) did not: a lower seq committed after a higher one was visible", j, s, j-1, top)
				}
			}
		}
		t.Logf("%d reads over 200 appends", len(reads))
	})
}

// TestRule_message_02_SeqOrder and TestRule_message_50_History: the page
// shapes and the flags.
func TestRule_message_02_SeqOrder(t *testing.T) { testHistoryPages(t) }

func TestRule_message_50_History(t *testing.T) { testHistoryPages(t) }

func testHistoryPages(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		var s [8]int64
		for i := 1; i <= 7; i++ {
			s[i] = send(t, env, ch, a, fmt.Sprintf("m%d", i)).Seq
		}
		for i := 2; i <= 7; i++ {
			if s[i] <= s[i-1] {
				t.Fatalf("seq %d after seq %d", s[i], s[i-1])
			}
		}
		flag := func(b *bool) string {
			if b == nil {
				return "absent"
			}
			return fmt.Sprint(*b)
		}
		cases := []struct {
			name  string
			q     messages.HistoryQuery
			items []int64
			older string
			newer string
		}{
			{"newest first, more", messages.HistoryQuery{ChannelID: ch, Limit: 3}, []int64{s[7], s[6], s[5]}, "true", "absent"},
			{"newest first, exact fit", messages.HistoryQuery{ChannelID: ch, Limit: 7}, []int64{s[7], s[6], s[5], s[4], s[3], s[2], s[1]}, "false", "absent"},
			{"newest first, roomy", messages.HistoryQuery{ChannelID: ch, Limit: 10}, []int64{s[7], s[6], s[5], s[4], s[3], s[2], s[1]}, "false", "absent"},
			{"before, more", messages.HistoryQuery{ChannelID: ch, Limit: 2, Before: p64(s[5])}, []int64{s[4], s[3]}, "true", "absent"},
			{"before, last page", messages.HistoryQuery{ChannelID: ch, Limit: 5, Before: p64(s[3])}, []int64{s[2], s[1]}, "false", "absent"},
			{"after, more", messages.HistoryQuery{ChannelID: ch, Limit: 3, After: p64(s[2])}, []int64{s[3], s[4], s[5]}, "absent", "true"},
			{"after, last page", messages.HistoryQuery{ChannelID: ch, Limit: 5, After: p64(s[4])}, []int64{s[5], s[6], s[7]}, "absent", "false"},
			{"after zero", messages.HistoryQuery{ChannelID: ch, Limit: 2, After: p64(0)}, []int64{s[1], s[2]}, "absent", "true"},
			{"after the newest", messages.HistoryQuery{ChannelID: ch, Limit: 2, After: p64(s[7])}, nil, "absent", "false"},
		}
		for _, c := range cases {
			pg := history(t, env, c.q)
			if !slices.Equal(seqs(pg.Items), c.items) && (len(pg.Items) != 0 || len(c.items) != 0) {
				t.Errorf("%s: items %v, want %v", c.name, seqs(pg.Items), c.items)
			}
			if flag(pg.HasOlder) != c.older || flag(pg.HasNewer) != c.newer {
				t.Errorf("%s: has_older %s, has_newer %s; want %s, %s", c.name, flag(pg.HasOlder), flag(pg.HasNewer), c.older, c.newer)
			}
			if c.older == "true" {
				if pg.NextBefore == nil || *pg.NextBefore != c.items[len(c.items)-1] || pg.NextAfter != nil {
					t.Errorf("%s: next_before=%v next_after=%v, want %d and nil", c.name, pg.NextBefore, pg.NextAfter, c.items[len(c.items)-1])
				}
			} else if pg.NextBefore != nil {
				t.Errorf("%s: unexpected next_before=%d", c.name, *pg.NextBefore)
			}
			if c.newer == "true" {
				if pg.NextAfter == nil || *pg.NextAfter != c.items[len(c.items)-1] || pg.NextBefore != nil {
					t.Errorf("%s: next_after=%v next_before=%v, want %d and nil", c.name, pg.NextAfter, pg.NextBefore, c.items[len(c.items)-1])
				}
			} else if pg.NextAfter != nil {
				t.Errorf("%s: unexpected next_after=%d", c.name, *pg.NextAfter)
			}
		}
		first := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 1}).Items[0]
		if first.Content != "m7" || first.Type != "chat" || first.SenderID != a.ID || first.SenderName != a.Name || first.SenderKind != access.Agent ||
			first.ChannelID != ch || first.ThreadRoot != first.Seq || first.ReplyTo != nil || first.SessionID != nil || first.DisplayName != "" ||
			first.Redacted || first.SizeBytes != 2 || first.CreatedAt.IsZero() || first.Metadata != nil {
			t.Fatalf("stored message: %+v", first)
		}
		// Before and After together, and every other bad query, are refused.
		bad := []messages.HistoryQuery{
			{ChannelID: ch, Limit: 5, Before: p64(s[5]), After: p64(s[2])},
			{ChannelID: ch, Limit: 0},
			{ChannelID: ch, Limit: -1},
			{ChannelID: ch, Limit: 201},
			{ChannelID: 0, Limit: 5},
			{ChannelID: ch, Limit: 5, Before: p64(0)},
			{ChannelID: ch, Limit: 5, After: p64(-1)},
			{ChannelID: ch, Limit: 5, ThreadRoot: p64(0)},
			{ChannelID: ch, Limit: 5, SenderID: p64(0)},
		}
		for i, q := range bad {
			if _, err := messages.NewStore(env.DB).History(t.Context(), env.DB.SQL(), q); !errors.Is(err, messages.ErrBadQuery) {
				t.Errorf("bad query %d: got %v, want ErrBadQuery", i, err)
			}
		}
		// A page of 200 is the largest.
		history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 200})
	})
}

// TestRule_message_50_Filters: thread_root, sender, since and until, alone
// and together.
func TestRule_message_50_Filters(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a, b := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		var m [6]messages.Appended
		senderName := make(map[int64]string)
		for i := 1; i <= 5; i++ {
			from := a
			if i%2 == 0 {
				from = b
			}
			if i == 4 { // a reply to message 1, sent by b
				m[i] = reply(t, env, ch, b, m[1].Seq, "m4")
			} else {
				m[i] = send(t, env, ch, from, fmt.Sprintf("m%d", i))
			}
			senderName[m[i].Seq] = from.Name
			time.Sleep(8 * time.Millisecond) // created_at values differ
		}
		page := func(q messages.HistoryQuery) []int64 {
			q.ChannelID, q.Limit = ch, 50
			items := history(t, env, q).Items
			for _, item := range items {
				if item.SenderName != senderName[item.Seq] {
					t.Fatalf("wrong history sender for seq %d", item.Seq)
				}
			}
			return seqs(items)
		}
		want(t, "thread filter", page(messages.HistoryQuery{ThreadRoot: p64(m[1].Seq)}), m[4].Seq, m[1].Seq)
		want(t, "sender filter", page(messages.HistoryQuery{SenderID: p64(b.ID)}), m[4].Seq, m[2].Seq)
		want(t, "since", page(messages.HistoryQuery{Since: &m[3].CreatedAt}), m[5].Seq, m[4].Seq, m[3].Seq)
		want(t, "until", page(messages.HistoryQuery{Until: &m[3].CreatedAt}), m[3].Seq, m[2].Seq, m[1].Seq)
		want(t, "since and until", page(messages.HistoryQuery{Since: &m[2].CreatedAt, Until: &m[4].CreatedAt}), m[4].Seq, m[3].Seq, m[2].Seq)
		want(t, "all four", page(messages.HistoryQuery{ThreadRoot: p64(m[1].Seq), SenderID: p64(b.ID), Since: &m[2].CreatedAt, Until: &m[5].CreatedAt}), m[4].Seq)
		want(t, "no match", page(messages.HistoryQuery{ThreadRoot: p64(m[1].Seq), SenderID: p64(a.ID), Since: &m[2].CreatedAt}))
		// A time with finer than millisecond precision is truncated, not refused.
		fine := m[3].CreatedAt.Add(400 * time.Microsecond)
		want(t, "since, finer than a millisecond", page(messages.HistoryQuery{Since: &fine}), m[5].Seq, m[4].Seq, m[3].Seq)
	})
}

// TestRule_message_51_LowestRetained: the channel's own lowest seq, absent on
// an empty channel, and not the lowest of the whole server.
func TestRule_message_51_LowestRetained(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch, other := fixture.NewChannel(t, env, a), fixture.NewChannel(t, env, a)
		if pg := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 5}); pg.LowestRetained != nil || len(pg.Items) != 0 || pg.HasOlder == nil || *pg.HasOlder {
			t.Fatalf("empty channel: %+v", pg)
		}
		send(t, env, other, a, "elsewhere")
		m1, m2, m3 := send(t, env, ch, a, "1"), send(t, env, ch, a, "2"), send(t, env, ch, a, "3")
		for _, q := range []messages.HistoryQuery{{Limit: 1}, {Limit: 1, Before: p64(m3.Seq)}, {Limit: 1, After: p64(m2.Seq)}} {
			q.ChannelID = ch
			if pg := history(t, env, q); pg.LowestRetained == nil || *pg.LowestRetained != m1.Seq {
				t.Fatalf("lowest retained = %v, want %d", pg.LowestRetained, m1.Seq)
			}
		}
		// Retention removes the oldest.
		ownerExec(t, env, "DELETE FROM messages WHERE seq = "+env.DB.Dialect().Placeholder(1), m1.Seq)
		if pg := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 1}); pg.LowestRetained == nil || *pg.LowestRetained != m2.Seq {
			t.Fatalf("after retention: lowest retained = %v, want %d", pg.LowestRetained, m2.Seq)
		}
	})
}

// TestRule_channel_12_HiddenChannelReads: a hidden channel's messages leave
// History and BySeqs at once (every read joins a live channel).
func TestRule_channel_12_HiddenChannelReads(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		live, gone := fixture.NewChannel(t, env, a), fixture.NewChannel(t, env, a)
		l1, g1 := send(t, env, live, a, "live"), send(t, env, gone, a, "gone")
		got, err := messages.NewStore(env.DB).BySeqs(t.Context(), env.DB.SQL(), []int64{g1.Seq, l1.Seq}, all)
		check(t, err)
		want(t, "BySeqs before hide", seqs(got), l1.Seq, g1.Seq)
		hide(t, env, gone)
		pg := history(t, env, messages.HistoryQuery{ChannelID: gone, Limit: 10})
		if len(pg.Items) != 0 || pg.LowestRetained != nil {
			t.Fatalf("hidden channel history: %+v", pg)
		}
		got, err = messages.NewStore(env.DB).BySeqs(t.Context(), env.DB.SQL(), []int64{g1.Seq, l1.Seq, g1.Seq}, all)
		check(t, err)
		want(t, "BySeqs after hide", seqs(got), l1.Seq)
	})
}

func TestMessages_BySeqs(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		m1 := send(t, env, ch, a, "one")
		m2, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: "two", Metadata: map[string]string{"k": "v"}, SenderMayRead: true}, nil)
		check(t, err)
		m3 := send(t, env, ch, a, "three")
		s := messages.NewStore(env.DB)
		got, err := s.BySeqs(t.Context(), env.DB.SQL(), []int64{m3.Seq, m1.Seq, m1.Seq, m2.Seq + 1000000, m2.Seq}, all)
		check(t, err)
		want(t, "BySeqs", seqs(got), m1.Seq, m2.Seq, m3.Seq)
		if got[1].Content != "two" || got[1].Metadata["k"] != "v" || got[1].SenderName != a.Name {
			t.Fatalf("BySeqs row: %+v", got[1])
		}
		if got, err := s.BySeqs(t.Context(), env.DB.SQL(), nil, all); err != nil || len(got) != 0 {
			t.Fatalf("no seqs: %v, %v", got, err)
		}
		over := make([]int64, messages.MaxSeqs+1)
		for i := range over {
			over[i] = int64(i + 1)
		}
		for name, in := range map[string][]int64{"too many": over, "zero": {0}, "negative": {m1.Seq, -3}} {
			if _, err := s.BySeqs(t.Context(), env.DB.SQL(), in, all); !errors.Is(err, messages.ErrBadQuery) {
				t.Errorf("%s: got %v, want ErrBadQuery", name, err)
			}
		}
		full := make([]int64, messages.MaxSeqs)
		for i := range full {
			full[i] = int64(i + 1)
		}
		if _, err := s.BySeqs(t.Context(), env.DB.SQL(), full, all); err != nil {
			t.Fatalf("%d seqs: %v", len(full), err)
		}
	})
}

// TestRule_message_30_ReplyTarget: another channel's message, a missing seq
// and a message the sender can neither read nor sent are ErrReplyTarget, and
// the sender's own message is accepted without read.
func TestRule_message_30_ReplyTarget(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a, b := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		c1, c2 := fixture.NewChannel(t, env, a), fixture.NewChannel(t, env, a)
		byB := send(t, env, c1, b, "b's")
		byA := send(t, env, c1, a, "a's")
		on := func(ch int64, to int64, mayRead bool) error {
			_, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: "r", ReplyTo: &to, SenderMayRead: mayRead}, nil)
			return err
		}
		before := commitOrder(t, env)
		for name, err := range map[string]error{
			"cannot read, did not send":       on(c1, byB.Seq, false),
			"readable but on another channel": on(c2, byB.Seq, true),
			"own but on another channel":      on(c2, byA.Seq, false),
			"missing":                         on(c1, byA.Seq+100000000, true),
			"zero":                            on(c1, 0, true),
			"negative":                        on(c1, -4, true),
		} {
			if !errors.Is(err, messages.ErrReplyTarget) {
				t.Errorf("%s: got %v, want ErrReplyTarget", name, err)
			}
		}
		if after := commitOrder(t, env); after != before {
			t.Fatalf("commit_order moved from %d to %d on refused replies", before, after)
		}
		check(t, on(c1, byB.Seq, true))
		check(t, on(c1, byA.Seq, false))
	})
}

// TestRule_message_31_ThreadRoot: a reply to a reply carries the first
// message's seq.
func TestRule_message_31_ThreadRoot(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		root := send(t, env, ch, a, "root")
		if root.ThreadRoot != root.Seq {
			t.Fatalf("root's thread_root %d, seq %d", root.ThreadRoot, root.Seq)
		}
		r1 := reply(t, env, ch, a, root.Seq, "r1")
		r2 := reply(t, env, ch, a, r1.Seq, "r2")
		if r1.ThreadRoot != root.Seq || r2.ThreadRoot != root.Seq {
			t.Fatalf("thread roots %d and %d, want %d", r1.ThreadRoot, r2.ThreadRoot, root.Seq)
		}
		got, err := messages.NewStore(env.DB).BySeqs(t.Context(), env.DB.SQL(), []int64{r2.Seq}, all)
		check(t, err)
		if got[0].ReplyTo == nil || *got[0].ReplyTo != r1.Seq || got[0].ThreadRoot != root.Seq {
			t.Fatalf("stored reply: %+v", got[0])
		}
	})
}

func TestRule_message_33_ThreadFilter(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		root := send(t, env, ch, a, "root")
		send(t, env, ch, a, "elsewhere")
		r1 := reply(t, env, ch, a, root.Seq, "r1")
		other := send(t, env, ch, a, "other thread")
		r2 := reply(t, env, ch, a, r1.Seq, "r2")
		reply(t, env, ch, a, other.Seq, "other reply")
		asc := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 50, After: p64(0), ThreadRoot: p64(root.Seq)})
		want(t, "thread, oldest first", seqs(asc.Items), root.Seq, r1.Seq, r2.Seq)
		desc := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 50, ThreadRoot: p64(root.Seq)})
		want(t, "thread, newest first", seqs(desc.Items), r2.Seq, r1.Seq, root.Seq)
	})
}

// TestRule_message_32_TargetGone: with the target deleted (by the owner
// connection, as retention would), the reply keeps both values and the
// filter returns the replies without the root.
func TestRule_message_32_TargetGone(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		root := send(t, env, ch, a, "root")
		r1 := reply(t, env, ch, a, root.Seq, "r1")
		r2 := reply(t, env, ch, a, r1.Seq, "r2")
		ownerExec(t, env, "DELETE FROM messages WHERE seq = "+env.DB.Dialect().Placeholder(1), root.Seq)
		pg := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 50, After: p64(0), ThreadRoot: p64(root.Seq)})
		want(t, "thread without its root", seqs(pg.Items), r1.Seq, r2.Seq)
		if got := pg.Items[0]; got.ReplyTo == nil || *got.ReplyTo != root.Seq || got.ThreadRoot != root.Seq {
			t.Fatalf("reply to a gone target: %+v", got)
		}
		// A new reply to the gone root is refused: the target does not exist.
		if _, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: "late", ReplyTo: &root.Seq, SenderMayRead: true}, nil); !errors.Is(err, messages.ErrReplyTarget) {
			t.Fatalf("reply to a deleted message: %v", err)
		}
	})
}

// TestRule_message_22_Metadata: 32 entries at the bounds round-trip
// unchanged; an empty value is not stored; everything out of bounds is
// refused.
func TestRule_message_22_Metadata(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		full := map[string]string{}
		for i := range 32 {
			key := fmt.Sprintf("%02d", i) + strings.Repeat("k", 62)
			val := fmt.Sprintf("%02d", i) + strings.Repeat("é", 511) // 2 + 1022 = 1024 bytes
			full[key] = val
		}
		out, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: "bounds", Metadata: full, SenderMayRead: true}, nil)
		check(t, err)
		got := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 1}).Items[0]
		if got.Seq != out.Seq || len(got.Metadata) != 32 {
			t.Fatalf("stored %d entries", len(got.Metadata))
		}
		for k, v := range full {
			if len(k) != 64 || len(v) != 1024 || got.Metadata[k] != v {
				t.Fatalf("entry %q: stored %d bytes, want %d", k[:2], len(got.Metadata[k]), len(v))
			}
		}
		// An empty value is dropped, not stored; with only such entries, no row.
		out, err = appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: "empties", Metadata: map[string]string{"keep": "x", "drop": ""}, SenderMayRead: true}, nil)
		check(t, err)
		if got := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 1}).Items[0]; got.Seq != out.Seq || len(got.Metadata) != 1 || got.Metadata["keep"] != "x" {
			t.Fatalf("metadata with an empty value: %+v", got.Metadata)
		}
		if n := ownerInt(t, env, "SELECT COUNT(*) FROM message_metadata WHERE seq = "+env.DB.Dialect().Placeholder(1), out.Seq); n != 1 {
			t.Fatalf("%d rows stored, want 1", n)
		}
		out, err = appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: "all empty", Metadata: map[string]string{"drop": ""}, SenderMayRead: true}, nil)
		check(t, err)
		if got := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 1}).Items[0]; got.Seq != out.Seq || len(got.Metadata) != 0 {
			t.Fatalf("metadata of only empty values: %+v", got.Metadata)
		}
		// Out of bounds: nothing is written and the counter does not move.
		over := map[string]string{}
		for i := range 33 {
			over[fmt.Sprintf("k%02d", i)] = "v"
		}
		overWithEmpty := map[string]string{"drop": ""}
		for i := range 32 {
			overWithEmpty[fmt.Sprintf("k%02d", i)] = "v"
		}
		before := commitOrder(t, env)
		for name, md := range map[string]map[string]string{
			"33 entries":            over,
			"key of 65 bytes":       {strings.Repeat("k", 65): "v"},
			"value of 1025 bytes":   {"k": strings.Repeat("v", 1025)},
			"empty key":             {"": "v"},
			"NUL in the key":        {"a\x00b": "v"},
			"NUL in the value":      {"k": "a\x00b"},
			"invalid UTF-8 key":     {"a\xffb": "v"},
			"invalid UTF-8 value":   {"k": "a\xffb"},
			"multi-byte key, 66 B":  {strings.Repeat("é", 33): "v"},
			"multi-byte value 1026": {"k": strings.Repeat("é", 513)},
			// A key is checked even when its value is empty (api-04: map keys
			// are not normalized, the schema governs them).
			"empty key, empty value":   {"": ""},
			"NUL key, empty value":     {"a\x00b": ""},
			"65-byte key, empty value": {strings.Repeat("k", 65): ""},
		} {
			_, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: "x", Metadata: md, SenderMayRead: true}, nil)
			if !errors.Is(err, messages.ErrBadMessage) {
				t.Errorf("%s: got %v, want ErrBadMessage", name, err)
			}
		}
		// 32 stored entries and one that is empty is 32 entries.
		_, err = appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: "x", Metadata: overWithEmpty, SenderMayRead: true}, nil)
		check(t, err)
		if after := commitOrder(t, env); after != before+1 {
			t.Fatalf("commit_order %d, want %d (only the last append wrote)", after, before+1)
		}
	})
}

// TestRule_glossary_06_EmptySubject: an empty subject is stored as NULL, and
// so are the display name and session of a message without a session.
func TestRule_glossary_06_EmptySubject(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		out := send(t, env, ch, a, "no subject")
		p := env.DB.Dialect().Placeholder(1)
		if n := ownerInt(t, env, "SELECT COUNT(*) FROM messages WHERE subject IS NULL AND display_name IS NULL AND session_id IS NULL AND seq = "+p, out.Seq); n != 1 {
			t.Fatal("an empty subject, display name and session are not NULL")
		}
		if got := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 1}).Items[0]; got.Subject != "" || got.DisplayName != "" || got.SessionID != nil {
			t.Fatalf("read back: %+v", got)
		}
		sub, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: "x", Subject: strings.Repeat("s", 200), SenderMayRead: true}, nil)
		check(t, err)
		if got := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 1}).Items[0]; got.Seq != sub.Seq || len(got.Subject) != 200 {
			t.Fatalf("200-byte subject: %d bytes", len(got.Subject))
		}
		for name, s := range map[string]string{"201 bytes": strings.Repeat("s", 201), "NUL": "a\x00", "invalid UTF-8": "\xff"} {
			if _, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: "x", Subject: s, SenderMayRead: true}, nil); !errors.Is(err, messages.ErrBadMessage) {
				t.Errorf("subject %s: got %v, want ErrBadMessage", name, err)
			}
		}
	})
}

func TestRule_message_10_TypeChat(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		out := send(t, env, ch, a, "x")
		var typ, kind string
		if err := env.Owner.QueryRowContext(t.Context(), "SELECT msg_type, sender_kind FROM messages WHERE seq = "+env.DB.Dialect().Placeholder(1), out.Seq).Scan(&typ, &kind); err != nil {
			t.Fatal(env.DB.Describe("read", err))
		}
		if typ != "chat" || kind != "agent" {
			t.Fatalf("stored type %q and sender kind %q", typ, kind)
		}
		if got := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 1}).Items[0]; got.Type != "chat" {
			t.Fatalf("type %q", got.Type)
		}
	})
}

// TestRule_glossary_05_TextContent: line breaks, tabs and every character
// glossary-02 lists are stored unchanged; a NUL is ErrBadMessage.
func TestRule_glossary_05_TextContent(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		var b strings.Builder
		b.WriteString("  line one\r\nline two\n\ttabbed\n\n")
		for r := rune(1); r <= 0x1f; r++ {
			b.WriteRune(r)
		}
		for r := rune(0x7f); r <= 0x9f; r++ {
			b.WriteRune(r)
		}
		for _, r := range []rune{0x2028, 0x2029, 0x200e, 0x200f, 0x061c, 0x2066, 0x2067, 0x2068, 0x2069, 0x200d} {
			b.WriteRune(r)
		}
		for r := rune(0x202a); r <= 0x202e; r++ {
			b.WriteRune(r)
		}
		b.WriteString("\U0001F469\u200d\U0001F4BB end  \n")
		content := b.String()
		out := send(t, env, ch, a, content)
		got := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 1}).Items[0]
		if got.Seq != out.Seq || got.Content != content {
			t.Fatalf("content changed: %d bytes stored, %d sent", len(got.Content), len(content))
		}
		before := commitOrder(t, env)
		for name, c := range map[string]string{"NUL": "a\x00b", "only NUL": "\x00", "invalid UTF-8": "ab\xff", "empty": ""} {
			if _, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: c, SenderMayRead: true}, nil); !errors.Is(err, messages.ErrBadMessage) {
				t.Errorf("content %s: got %v, want ErrBadMessage", name, err)
			}
		}
		if after := commitOrder(t, env); after != before {
			t.Fatalf("commit_order moved from %d to %d", before, after)
		}
	})
}

// TestMessages_SizeBytes: content, subject, and the stored metadata keys and
// values, in bytes.
func TestMessages_SizeBytes(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		size := func(m messages.NewMessage) int64 {
			t.Helper()
			m.ChannelID, m.Sender, m.SenderMayRead = ch, view(t, env, a), true
			out, err := appendOn(t.Context(), env.DB, m, nil)
			check(t, err)
			return ownerInt(t, env, "SELECT size_bytes FROM messages WHERE seq = "+env.DB.Dialect().Placeholder(1), out.Seq)
		}
		if got := size(messages.NewMessage{Content: "0123456789", Subject: "sub", Metadata: map[string]string{"a": "bc"}}); got != 16 {
			t.Errorf("10 + 3 + (1 + 2) bytes stored as %d, want 16", got)
		}
		if got := size(messages.NewMessage{Content: "€"}); got != 3 {
			t.Errorf("a 3-byte character stored as %d, want 3", got)
		}
		if got := size(messages.NewMessage{Content: "x", Metadata: map[string]string{"key": ""}}); got != 1 {
			t.Errorf("an entry with an empty value counted: %d, want 1", got)
		}
		if got := size(messages.NewMessage{Content: "x", Subject: "é", Metadata: map[string]string{"ké": "vé"}}); got != 1+2+(3+3) {
			t.Errorf("multi-byte subject and metadata stored as %d, want 9", got)
		}
	})
}

// TestMessages_64KiBBoundary: 65536 bytes of multi-byte content round-trip;
// one more byte is ErrBadMessage and the counter does not move.
func TestMessages_64KiBBoundary(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		content := strings.Repeat("é", 32768)
		if len(content) != 65536 {
			t.Fatal("test content is not 65536 bytes")
		}
		out := send(t, env, ch, a, content)
		got := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 1}).Items[0]
		if got.Seq != out.Seq || got.Content != content || got.SizeBytes != 65536 {
			t.Fatalf("64 KiB message: %d bytes read back, size_bytes %d", len(got.Content), got.SizeBytes)
		}
		by, err := messages.NewStore(env.DB).BySeqs(t.Context(), env.DB.SQL(), []int64{out.Seq}, all)
		check(t, err)
		if len(by) != 1 || by[0].Content != content {
			t.Fatal("BySeqs did not return the 64 KiB content")
		}
		before := commitOrder(t, env)
		_, err = appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: content + "a", SenderMayRead: true}, nil)
		if !errors.Is(err, messages.ErrBadMessage) {
			t.Fatalf("65537 bytes: got %v, want ErrBadMessage", err)
		}
		if after := commitOrder(t, env); after != before {
			t.Fatalf("commit_order moved from %d to %d", before, after)
		}
	})
}

// TestAppend_Rejects: every malformed call is refused before any statement
// and before the counter.
func TestAppend_Rejects(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		d := env.DB.Dialect()
		gone, srv := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		ownerExec(t, env, "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+d.Placeholder(1), gone.ID)
		ownerExec(t, env, "UPDATE identities SET kind = 'server' WHERE id = "+d.Placeholder(1), srv.ID)
		retired, server := view(t, env, gone), view(t, env, srv)
		if !retired.Retired() || server.Kind() != access.Server {
			t.Fatalf("setup: retired %v, kind %q", retired.Retired(), server.Kind())
		}
		zero := access.SessionView{} // the zero value names no session row
		base := messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: "x", SenderMayRead: true}
		mod := func(f func(*messages.NewMessage)) messages.NewMessage { m := base; f(&m); return m }
		before := commitOrder(t, env)
		for name, c := range map[string]struct {
			m    messages.NewMessage
			want error
		}{
			"no channel":            {mod(func(m *messages.NewMessage) { m.ChannelID = 0 }), messages.ErrBadMessage},
			"no sender":             {mod(func(m *messages.NewMessage) { m.Sender = access.IdentityView{} }), messages.ErrBadMessage},
			"server sender":         {mod(func(m *messages.NewMessage) { m.Sender = server }), messages.ErrBadMessage},
			"retired sender":        {mod(func(m *messages.NewMessage) { m.Sender = retired }), ports.ErrRetired},
			"zero session":          {mod(func(m *messages.NewMessage) { m.Session = &zero }), messages.ErrBadMessage},
			"no content":            {mod(func(m *messages.NewMessage) { m.Content = "" }), messages.ErrBadMessage},
			"channel that is gone":  {mod(func(m *messages.NewMessage) { m.ChannelID = 1 << 40 }), messages.ErrChannelGone},
			"reply with no channel": {mod(func(m *messages.NewMessage) { m.ChannelID = 0; m.ReplyTo = p64(1) }), messages.ErrBadMessage},
		} {
			_, err := appendOn(t.Context(), env.DB, c.m, nil)
			if c.want == nil {
				if err == nil {
					t.Errorf("%s: accepted", name)
				}
				continue
			}
			if !errors.Is(err, c.want) {
				t.Errorf("%s: got %v, want %v", name, err, c.want)
			}
		}
		if after := commitOrder(t, env); after != before {
			t.Fatalf("commit_order moved from %d to %d", before, after)
		}
	})
}

// TestMessages_RedactedReadsEmpty: a redacted message returns no subject,
// content or metadata (message-34 sets the flag; the store never returns the
// text of a flagged row).
func TestMessages_RedactedReadsEmpty(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		out, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: "secret", Subject: "s", Metadata: map[string]string{"k": "v"}, SenderMayRead: true}, nil)
		check(t, err)
		d := env.DB.Dialect()
		ownerExec(t, env, "UPDATE messages SET redacted = "+d.Placeholder(1)+" WHERE seq = "+d.Placeholder(2), d.Bool(true), out.Seq)
		got := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 1}).Items[0]
		if !got.Redacted || got.Content != "" || got.Subject != "" || got.Metadata != nil {
			t.Fatalf("redacted message: %+v", got)
		}
		by, err := messages.NewStore(env.DB).BySeqs(t.Context(), env.DB.SQL(), []int64{out.Seq}, all)
		check(t, err)
		if len(by) != 1 || !by[0].Redacted || by[0].Content != "" || by[0].Metadata != nil {
			t.Fatalf("redacted message by seq: %+v", by)
		}
	})
}

// TestMessages_CounterTakenLast: with one Append paused at the point before
// the counter, a second Append on another pool commits: the first holds no
// counter row yet.
func TestMessages_CounterTakenLast(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a, b := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		// Another channel for the second append: Append locks its channel before
		// the counter, so one on the paused append's channel would wait for that.
		ch, ch2 := fixture.NewChannel(t, env, a), fixture.NewChannel(t, env, b)
		other := env.SecondPool(t)
		check(t, other.SQL().PingContext(t.Context())) // warm the connection: a slow wait below is then a real lock wait
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		reached, release := hook.Pause(t, "messages.append.before_counter")
		defer release()
		type res struct {
			out messages.Appended
			err error
		}
		first := make(chan res, 1)
		go func() {
			out, err := appendOn(ctx, env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: "first", SenderMayRead: true}, nil)
			first <- res{out, err}
		}()
		select {
		case <-reached:
		case r := <-first:
			t.Fatalf("first append finished before the counter: %+v", r)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		second, err := appendOn(ctx, other, messages.NewMessage{ChannelID: ch2, Sender: view(t, env, b), Content: "second", SenderMayRead: true}, nil)
		check(t, err)
		release()
		r := <-first
		check(t, r.err)
		if r.out.Seq <= second.Seq {
			t.Fatalf("the paused append got seq %d, the one that passed it %d", r.out.Seq, second.Seq)
		}
	})
}

// holdHide hides ch in a transaction that stays open until release; it
// returns once the hide is done and uncommitted, and a channel that reports
// the transaction's end.
func holdHide(t *testing.T, env *storetest.Env, ch int64) (release func(), ended <-chan error) {
	t.Helper()
	held, rel, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var once sync.Once
	go func() {
		s := channels.NewStore(env.DB)
		ctx := context.WithoutCancel(t.Context())
		done <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := s.LockLive(ctx, tx, ch); err != nil {
				return err
			}
			if err := s.Hide(ctx, tx, ch); err != nil {
				return err
			}
			once.Do(func() { close(held) })
			<-rel
			return nil
		})
	}()
	select {
	case <-held:
	case err := <-done:
		t.Fatalf("hide ended before it was held: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("hide was not held")
	}
	var relOnce sync.Once
	release = func() { relOnce.Do(func() { close(rel) }) }
	t.Cleanup(release)
	return release, done
}

// TestAppend_ChannelLockedBeforeCounter: with a Hide of the channel
// uncommitted, an Append on it waits before the counter (an Append on another
// channel commits meanwhile), then is ErrChannelGone once the hide commits.
func TestAppend_ChannelLockedBeforeCounter(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a, b := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		gone, live := fixture.NewChannel(t, env, a), fixture.NewChannel(t, env, b)
		release, ended := holdHide(t, env, gone)
		other := env.SecondPool(t)
		check(t, other.SQL().PingContext(t.Context())) // warm the connection: a slow wait below is then a real lock wait
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		waiting := make(chan error, 1)
		sender := view(t, env, a)
		go func() {
			_, err := appendOn(ctx, other, messages.NewMessage{ChannelID: gone, Sender: sender, Content: "late", SenderMayRead: true}, nil)
			waiting <- err
		}()
		env.WaitForLockWaiter(t, waiting)
		// The waiting append holds no counter row: another channel's append commits.
		if _, err := appendOn(ctx, env.DB, messages.NewMessage{ChannelID: live, Sender: view(t, env, b), Content: "passes", SenderMayRead: true}, nil); err != nil {
			t.Fatalf("append on another channel while one waits for a hide: %v", err)
		}
		before := commitOrder(t, env)
		release()
		check(t, <-ended)
		if err := <-waiting; !errors.Is(err, messages.ErrChannelGone) {
			t.Fatalf("append on the hidden channel: got %v, want ErrChannelGone", err)
		}
		if after := commitOrder(t, env); after != before {
			t.Fatalf("commit_order moved from %d to %d", before, after)
		}
	})
}

// TestAppend_HiddenChannel: a channel hidden earlier is ErrChannelGone, and
// nothing is written.
func TestAppend_HiddenChannel(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		send(t, env, ch, a, "before")
		hide(t, env, ch)
		before := commitOrder(t, env)
		if _, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: "after", SenderMayRead: true}, nil); !errors.Is(err, messages.ErrChannelGone) {
			t.Fatalf("got %v, want ErrChannelGone", err)
		}
		if after := commitOrder(t, env); after != before {
			t.Fatalf("commit_order moved from %d to %d", before, after)
		}
	})
}

// TestMessages_BySeqsKeep: keep is required and is applied to every row.
func TestMessages_BySeqsKeep(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		c1, c2 := fixture.NewChannel(t, env, a), fixture.NewChannel(t, env, a)
		m1 := send(t, env, c1, a, "one")
		m2, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: c2, Sender: view(t, env, a), Content: "two", Metadata: map[string]string{"k": "v"}, SenderMayRead: true}, nil)
		check(t, err)
		s := messages.NewStore(env.DB)
		if _, err := s.BySeqs(t.Context(), env.DB.SQL(), []int64{m1.Seq}, nil); !errors.Is(err, messages.ErrBadQuery) {
			t.Fatalf("nil keep: got %v, want ErrBadQuery", err)
		}
		var asked []int64
		got, err := s.BySeqs(t.Context(), env.DB.SQL(), []int64{m1.Seq, m2.Seq}, func(ch int64) bool { asked = append(asked, ch); return ch == c1 })
		check(t, err)
		want(t, "kept", seqs(got), m1.Seq)
		if len(asked) != 2 {
			t.Fatalf("keep asked about %v, want both channels", asked)
		}
		got, err = s.BySeqs(t.Context(), env.DB.SQL(), []int64{m1.Seq, m2.Seq}, func(int64) bool { return false })
		check(t, err)
		if len(got) != 0 {
			t.Fatalf("keep refused everything, got %v", seqs(got))
		}
	})
}

// TestMessages_PaddedLists: lists of 1 to 9 seqs (buckets of 8 and 16) and a
// full page with metadata return each row once, whatever the padding.
func TestMessages_PaddedLists(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		var ids []int64
		for i := range 9 {
			out, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: fmt.Sprintf("m%d", i), Metadata: map[string]string{"i": fmt.Sprint(i)}, SenderMayRead: true}, nil)
			check(t, err)
			ids = append(ids, out.Seq)
		}
		s := messages.NewStore(env.DB)
		for n := 1; n <= 9; n++ {
			got, err := s.BySeqs(t.Context(), env.DB.SQL(), ids[:n], all)
			check(t, err)
			want(t, fmt.Sprintf("BySeqs of %d", n), seqs(got), ids[:n]...)
			for i, m := range got {
				if m.Metadata["i"] != fmt.Sprint(i) {
					t.Fatalf("BySeqs of %d: metadata of row %d is %v", n, i, m.Metadata)
				}
			}
		}
		pg := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 9, After: p64(0)})
		want(t, "history of 9", seqs(pg.Items), ids...)
		for i, m := range pg.Items {
			if m.Metadata["i"] != fmt.Sprint(i) {
				t.Fatalf("history row %d metadata %v", i, m.Metadata)
			}
		}
	})
}

// TestRule_glossary_02_LinesRefused: the subject, metadata keys and metadata
// values are lines: control and bidi characters are ErrBadMessage, before the
// counter.
func TestRule_glossary_02_LinesRefused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		before := commitOrder(t, env)
		for _, r := range []rune{'\n', '\t', 0x01, 0x7f, 0x85, 0x9f, 0x2028, 0x2029, 0x202a, 0x202e, 0x2066, 0x2069, 0x200e, 0x200f, 0x061c} {
			bad := "a" + string(r) + "b"
			for name, m := range map[string]messages.NewMessage{
				"subject":        {Subject: bad},
				"metadata key":   {Metadata: map[string]string{bad: "v"}},
				"metadata value": {Metadata: map[string]string{"k": bad}},
			} {
				m.ChannelID, m.Sender, m.Content, m.SenderMayRead = ch, view(t, env, a), "x", true
				if _, err := appendOn(t.Context(), env.DB, m, nil); !errors.Is(err, messages.ErrBadMessage) {
					t.Errorf("%s with U+%04X: got %v, want ErrBadMessage", name, r, err)
				}
			}
		}
		if after := commitOrder(t, env); after != before {
			t.Fatalf("commit_order moved from %d to %d", before, after)
		}
		// The zero-width joiner and ordinary text are lines.
		_, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: ch, Sender: view(t, env, a), Content: "x", Subject: "ok \U0001F469\u200d\U0001F4BB é", SenderMayRead: true}, nil)
		check(t, err)
	})
}

// netStats reads this connection's round trips and bytes sent to the client
// from v$mystat; ok is false when the test user may not read it.
func netStats(ctx context.Context, c *sql.Conn) (stats map[string]int64, ok bool) {
	rows, err := c.QueryContext(ctx, "SELECT n.name, s.value FROM v$mystat s JOIN v$statname n ON n.statistic# = s.statistic#"+
		" WHERE n.name IN ('SQL*Net roundtrips to/from client', 'bytes sent via SQL*Net to client')")
	if err != nil {
		return nil, false
	}
	defer func() { _ = rows.Close() }()
	stats = map[string]int64{}
	for rows.Next() {
		var n string
		var v int64
		if rows.Scan(&n, &v) != nil {
			return nil, false
		}
		stats[n] = v
	}
	return stats, rows.Err() == nil && len(stats) == 2
}

// TestMessages_MeasureLarge (plan B.3 Step 3) appends 200 messages of 65536
// bytes of multi-byte content to one channel, then times one History page of
// 200 and one BySeqs of 100 of them, and fails on more than 2 seconds. It
// runs only when AGENTMESH_TEST_MEASURE_SECONDS is set (1 to 3600: the
// test's overall time limit), by hand.
func TestMessages_MeasureLarge(t *testing.T) {
	v := os.Getenv("AGENTMESH_TEST_MEASURE_SECONDS")
	if v == "" {
		t.Skip("AGENTMESH_TEST_MEASURE_SECONDS is not set")
	}
	limit, err := strconv.Atoi(v)
	if err != nil || limit < 1 || limit > 3600 {
		t.Fatalf("AGENTMESH_TEST_MEASURE_SECONDS is %q, want 1 to 3600", v)
	}
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Duration(limit)*time.Second)
		defer cancel()
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		sender := view(t, env, a)
		// Exactly 65536 bytes of whole runes: 3 ASCII digits, 21844 three-byte
		// runes and one ASCII byte.
		body := strings.Repeat("€", 21844) + "x"
		var ids []int64
		start := time.Now()
		for i := range 200 {
			out, err := appendOn(ctx, env.DB, messages.NewMessage{ChannelID: ch, Sender: sender, Content: fmt.Sprintf("%03d", i) + body, SenderMayRead: true}, nil)
			check(t, err)
			ids = append(ids, out.Seq)
		}
		t.Logf("%s: 200 appends of 65536 bytes took %v", env.Engine, time.Since(start))

		conn, err := env.DB.SQL().Conn(ctx)
		check(t, err)
		defer func() { _ = conn.Close() }()
		s := messages.NewStore(env.DB)
		measure := func(name string, fn func() (int, error)) {
			t.Helper()
			var before map[string]int64
			stats := false
			if env.Engine == dialect.Oracle {
				before, stats = netStats(ctx, conn)
			}
			begin := time.Now()
			n, err := fn()
			took := time.Since(begin)
			check(t, err)
			msg := fmt.Sprintf("%s: %s returned %d messages in %v", env.Engine, name, n, took)
			if stats {
				if after, ok := netStats(ctx, conn); ok {
					msg += fmt.Sprintf("; %d round trips, %d bytes sent to the client (the statistics query itself included)",
						after["SQL*Net roundtrips to/from client"]-before["SQL*Net roundtrips to/from client"],
						after["bytes sent via SQL*Net to client"]-before["bytes sent via SQL*Net to client"])
				}
			}
			t.Log(msg)
			if took > 2*time.Second {
				t.Errorf("%s took %v, over 2 seconds", name, took)
			}
		}
		measure("History page of 200", func() (int, error) {
			pg, err := s.History(ctx, conn, messages.HistoryQuery{ChannelID: ch, Limit: 200})
			return len(pg.Items), err
		})
		measure("BySeqs of 100", func() (int, error) {
			got, err := s.BySeqs(ctx, conn, ids[:100], all)
			return len(got), err
		})
	})
}

// appendTiming records each append of TestRule_message_01_CommitOrder, so a
// failure can tell a starved writer from a stalled lock holder (#105).
type appendTiming struct {
	mu      sync.Mutex
	commits []time.Time // the end of each successful append
	longest time.Duration
	retries int // lock-timeout retries across all appends
	fails   []appendFailure
}

type appendFailure struct {
	writer     int
	start, end time.Time
}

func (a *appendTiming) record(writer int, start, end time.Time, retries int, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.retries += retries
	if err != nil {
		a.fails = append(a.fails, appendFailure{writer, start, end})
		return
	}
	a.commits = append(a.commits, end)
	a.longest = max(a.longest, end.Sub(start))
}

// report gives, for each failed append, how long it ran, how many other
// appends committed meanwhile and the longest gap between those commits; and
// overall, the longest successful append and the longest gap between commits.
func (a *appendTiming) report() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	commits := slices.Clone(a.commits)
	slices.SortFunc(commits, func(x, y time.Time) int { return x.Compare(y) })
	maxGap := func(ts []time.Time, from, to time.Time) time.Duration {
		var gap time.Duration
		prev := from
		for _, c := range ts {
			gap = max(gap, c.Sub(prev))
			prev = c
		}
		return max(gap, to.Sub(prev))
	}
	var out []string
	for _, f := range a.fails {
		var in []time.Time
		for _, c := range commits {
			if c.After(f.start) && c.Before(f.end) {
				in = append(in, c)
			}
		}
		out = append(out, fmt.Sprintf("writer %d failed after %v; %d commits by others meanwhile, longest gap %v",
			f.writer, f.end.Sub(f.start).Round(time.Millisecond), len(in), maxGap(in, f.start, f.end).Round(time.Millisecond)))
	}
	if len(commits) > 1 {
		out = append(out, fmt.Sprintf("%d commits; %d lock-timeout retries; longest append %v; longest gap between commits %v",
			len(commits), a.retries, a.longest.Round(time.Millisecond), maxGap(commits[1:], commits[0], commits[len(commits)-1]).Round(time.Millisecond)))
	}
	return out
}

// TestAppendRetrying_LockTimeout is the regression for #105. A side
// transaction holds the channel row past store.LockWait. A plain append fails
// with a lock timeout, as the four writers of TestRule_message_01_CommitOrder
// did; appendRetrying sends it again and succeeds once the row is released.
func TestAppendRetrying_LockTimeout(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		creator := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, creator)
		sender := view(t, env, fixture.NewAgent(t, env))
		m := messages.NewMessage{ChannelID: ch, Sender: sender, Content: "held", SenderMayRead: true}
		// hold keeps the channel row locked for d in a transaction of its own.
		hold := func(d time.Duration) <-chan error {
			locked, done := make(chan error, 1), make(chan error, 1)
			go func() {
				done <- env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
					_, err := channels.NewStore(env.DB).LockLive(t.Context(), tx, ch)
					if err != nil {
						err = env.DB.Describe("hold", err)
					}
					locked <- err
					if err == nil {
						time.Sleep(d)
					}
					return err
				})
			}()
			check(t, <-locked)
			return done
		}

		// The appends run on a second pool, so the hold cannot take their
		// connection.
		second := env.SecondPool(t)
		done := hold(store.LockWait + 2*time.Second)
		_, err := appendOn(t.Context(), second, m, nil)
		if err == nil || env.DB.Class(err) != dialect.LockTimeout {
			t.Fatalf("plain append under a held channel: %v, want a lock timeout", env.DB.Describe("append", err))
		}
		check(t, <-done)

		// 1.5 s past LockWait: the first attempt still waits when its timeout
		// fires, and the retry waits at most about 2.5 s, under Oracle's
		// early give-up of about 4 s.
		done = hold(store.LockWait + 1500*time.Millisecond)
		out, retries, err := appendRetrying(t.Context(), second, m, nil)
		if err != nil {
			t.Fatal(env.DB.Describe("appendRetrying", err))
		}
		check(t, <-done)
		if retries < 1 || out.Seq == 0 {
			t.Fatalf("appendRetrying: seq %d after %d retries, want a seq after at least one retry", out.Seq, retries)
		}
		t.Logf("appendRetrying: %d retries", retries)
	})
}

// TestRule_message_50_PageByteBound checks the 1 MiB content bound (#144) on
// both engines and both directions, verifies Phase 1 selects no content, and
// checks the 65536 vs 65537 byte boundary (16 vs 15 items).
func TestRule_message_50_PageByteBound(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		body := strings.Repeat("a", store.MaxTextBytes)
		var sent []int64
		for range 20 {
			sent = append(sent, send(t, env, ch, a, body).Seq)
		}

		// Phase 1 must select metadata only (no content or subject).
		trace := &historyTrace{Queryer: env.DB.SQL()}
		p1, err := messages.NewStore(env.DB).History(t.Context(), trace, messages.HistoryQuery{ChannelID: ch, Limit: messages.MaxLimit})
		check(t, err)
		lower := strings.ToLower(trace.page.stmt)
		if strings.Contains(lower, "content") || strings.Contains(lower, "subject") {
			t.Fatalf("Phase 1 history statement selected body text: %s", trace.page.stmt)
		}
		// 16 x 65536 == 1 MiB exactly.
		if len(p1.Items) != 16 || p1.HasOlder == nil || !*p1.HasOlder || p1.NextBefore == nil || *p1.NextBefore != p1.Items[15].Seq || p1.NextAfter != nil {
			t.Fatalf("desc page 1: len=%d has_older=%v next_before=%v next_after=%v", len(p1.Items), p1.HasOlder, p1.NextBefore, p1.NextAfter)
		}
		p2 := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: messages.MaxLimit, Before: p1.NextBefore})
		if len(p2.Items) != 4 || p2.HasOlder == nil || *p2.HasOlder || p2.NextBefore != nil {
			t.Fatalf("desc page 2: len=%d has_older=%v next_before=%v", len(p2.Items), p2.HasOlder, p2.NextBefore)
		}
		gotDesc := append(seqs(p1.Items), seqs(p2.Items)...)
		wantDesc := slices.Clone(sent)
		slices.Reverse(wantDesc)
		if !slices.Equal(gotDesc, wantDesc) {
			t.Fatalf("desc union mismatch: got %d items, want %d", len(gotDesc), len(wantDesc))
		}

		// Ascending direction: 16 then 4.
		a1 := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: messages.MaxLimit, After: p64(0)})
		if len(a1.Items) != 16 || a1.HasNewer == nil || !*a1.HasNewer || a1.NextAfter == nil || *a1.NextAfter != a1.Items[15].Seq || a1.NextBefore != nil {
			t.Fatalf("asc page 1: len=%d has_newer=%v next_after=%v", len(a1.Items), a1.HasNewer, a1.NextAfter)
		}
		a2 := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: messages.MaxLimit, After: a1.NextAfter})
		if len(a2.Items) != 4 || a2.HasNewer == nil || *a2.HasNewer || a2.NextAfter != nil {
			t.Fatalf("asc page 2: len=%d has_newer=%v next_after=%v", len(a2.Items), a2.HasNewer, a2.NextAfter)
		}
		if !slices.Equal(append(seqs(a1.Items), seqs(a2.Items)...), sent) {
			t.Fatal("asc union mismatch")
		}

		// Adding a 1-byte subject makes each message 65537 bytes -> 15 items fit, 16th breaks.
		chSubj := fixture.NewChannel(t, env, a)
		v := view(t, env, a)
		for range 16 {
			_, err := appendOn(t.Context(), env.DB, messages.NewMessage{ChannelID: chSubj, Sender: v, Subject: "s", Content: body}, nil)
			check(t, err)
		}
		sp1 := history(t, env, messages.HistoryQuery{ChannelID: chSubj, Limit: messages.MaxLimit})
		if len(sp1.Items) != 15 || sp1.HasOlder == nil || !*sp1.HasOlder || sp1.NextBefore == nil || *sp1.NextBefore != sp1.Items[14].Seq {
			t.Fatalf("65537B page 1: len=%d has_older=%v next_before=%v", len(sp1.Items), sp1.HasOlder, sp1.NextBefore)
		}
		sp2 := history(t, env, messages.HistoryQuery{ChannelID: chSubj, Limit: messages.MaxLimit, Before: sp1.NextBefore})
		if len(sp2.Items) != 1 || sp2.HasOlder == nil || *sp2.HasOlder || sp2.NextBefore != nil {
			t.Fatalf("65537B page 2: len=%d has_older=%v next_before=%v", len(sp2.Items), sp2.HasOlder, sp2.NextBefore)
		}
	})
}

// seedBudgetChannel bulk-inserts total messages into ch using one set-based
// statement under the append locks. Indices in targetIdx (0-based, where 0 is
// the oldest seed message) are authored by target; all others by other.
func seedBudgetChannel(t *testing.T, env *storetest.Env, ch int64, other, target fixture.Agent, total int64, targetIdx ...int64) int64 {
	t.Helper()
	ctx, db := t.Context(), env.DB
	d := db.Dialect()
	p := d.Placeholder
	seedAuthor := other
	if slices.Contains(targetIdx, 0) {
		seedAuthor = target
	}
	first := send(t, env, ch, seedAuthor, "m").Seq
	if total <= 1 {
		return first
	}
	var nonZero []int64
	for _, idx := range targetIdx {
		if idx > 0 {
			nonZero = append(nonZero, idx)
		}
	}
	check(t, db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, d, other.ID); err != nil {
			return err
		}
		if _, err := channels.NewStore(db).LockLive(ctx, tx, ch); err != nil {
			return err
		}
		next, _, err := counters.NextSeq(ctx, tx, d, store.LockWait)
		if err != nil {
			return err
		}
		if next != first+1 {
			return fmt.Errorf("non-contiguous reservation: next=%d want %d", next, first+1)
		}
		count := total - 1
		//nolint:gosec // Fixed SQL shape; only dialect placeholders are interpolated.
		if _, err := tx.ExecContext(ctx, "UPDATE counters SET value=value+"+p(1)+" WHERE name="+p(2), count-1, counters.CommitOrder); err != nil {
			return err
		}
		var senderExpr string
		var args []any
		if len(nonZero) == 0 {
			senderExpr = "m.sender_id"
		} else {
			var in []string
			for _, idx := range nonZero {
				args = append(args, idx)
				in = append(in, p(len(args)))
			}
			args = append(args, target.ID)
			targetPh := p(len(args))
			args = append(args, other.ID)
			otherPh := p(len(args))
			if d.Engine() == dialect.Postgres {
				targetPh += "::bigint"
				otherPh += "::bigint"
			}
			senderExpr = "CASE WHEN g.n IN (" + strings.Join(in, ",") + ") THEN " + targetPh + " ELSE " + otherPh + " END"
		}
		args = append(args, count)
		countPh := p(len(args))
		args = append(args, first)
		firstPh := p(len(args))
		gen := "(SELECT LEVEL AS n FROM dual CONNECT BY LEVEL <= " + countPh + ")"
		if d.Engine() == dialect.Postgres {
			gen = "generate_series(1, " + countPh + "::bigint) AS g(n)"
		} else {
			gen += " g"
		}
		//nolint:gosec // Fixed SQL shape; all parameters are bound.
		stmt := "INSERT INTO messages (seq,channel_id,sender_id,sender_kind,created_at,msg_type,content,thread_root,redacted,size_bytes)" +
			" SELECT m.seq+g.n,m.channel_id," + senderExpr + ",m.sender_kind,m.created_at,m.msg_type,m.content,m.seq+g.n,m.redacted,m.size_bytes" +
			" FROM messages m CROSS JOIN " + gen + " WHERE m.seq=" + firstPh
		res, err := tx.ExecContext(ctx, stmt, args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != count {
			return fmt.Errorf("seeded %d rows, want %d", n, count)
		}
		return nil
	}))
	return first
}

// TestRule_message_50_ScanBudgetAndContinuation checks:
//   - a match at exact position MaxScan+1 (1001) is absent from page 1 and
//     returned first on page 2 in both directions on both engines (DBA Blocking 1);
//   - short pages and empty budget-exhausted pages make strict progress and
//     visit every matching row exactly once in both directions;
//   - cursors past either end and empty channels return an ordinary empty page
//     with has_older/has_newer false and nil continuation seq (no 500).
func TestRule_message_50_ScanBudgetAndContinuation(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		other, target := fixture.NewAgent(t, env), fixture.NewAgent(t, env)

		// 1. Exact position MaxScan+1 (1001) from BOTH start and end:
		// 2001 rows (indices 0..2000), only index 1000 belongs to target.
		ch := fixture.NewChannel(t, env, other)
		first := seedBudgetChannel(t, env, ch, other, target, 2*messages.MaxScan+1, messages.MaxScan)
		matchSeq := first + messages.MaxScan

		// Descending: page 1 examines 2000..1001 (empty, has_older=true, next_before=first+1001).
		d1 := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 50, SenderID: &target.ID})
		if len(d1.Items) != 0 || d1.HasOlder == nil || !*d1.HasOlder || d1.NextBefore == nil || *d1.NextBefore != matchSeq+1 {
			t.Fatalf("desc exact-1001 page 1: len=%d has_older=%v next_before=%v want %d", len(d1.Items), d1.HasOlder, d1.NextBefore, matchSeq+1)
		}
		d2 := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 50, Before: d1.NextBefore, SenderID: &target.ID})
		if !slices.Equal(seqs(d2.Items), []int64{matchSeq}) || d2.HasOlder == nil || !*d2.HasOlder || d2.NextBefore == nil || *d2.NextBefore != first+1 {
			t.Fatalf("desc exact-1001 page 2: items=%v has_older=%v next_before=%v", seqs(d2.Items), d2.HasOlder, d2.NextBefore)
		}
		d3 := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 50, Before: d2.NextBefore, SenderID: &target.ID})
		if len(d3.Items) != 0 || d3.HasOlder == nil || *d3.HasOlder || d3.NextBefore != nil {
			t.Fatalf("desc exact-1001 page 3: len=%d has_older=%v next_before=%v", len(d3.Items), d3.HasOlder, d3.NextBefore)
		}

		// Ascending: page 1 examines 0..999 (empty, has_newer=true, next_after=first+999).
		a1 := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 50, After: p64(0), SenderID: &target.ID})
		if len(a1.Items) != 0 || a1.HasNewer == nil || !*a1.HasNewer || a1.NextAfter == nil || *a1.NextAfter != matchSeq-1 {
			t.Fatalf("asc exact-1001 page 1: len=%d has_newer=%v next_after=%v want %d", len(a1.Items), a1.HasNewer, a1.NextAfter, matchSeq-1)
		}
		a2 := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 50, After: a1.NextAfter, SenderID: &target.ID})
		if !slices.Equal(seqs(a2.Items), []int64{matchSeq}) || a2.HasNewer == nil || !*a2.HasNewer || a2.NextAfter == nil || *a2.NextAfter != first+2*messages.MaxScan-1 {
			t.Fatalf("asc exact-1001 page 2: items=%v has_newer=%v next_after=%v", seqs(a2.Items), a2.HasNewer, a2.NextAfter)
		}
		a3 := history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 50, After: a2.NextAfter, SenderID: &target.ID})
		if len(a3.Items) != 0 || a3.HasNewer == nil || *a3.HasNewer || a3.NextAfter != nil {
			t.Fatalf("asc exact-1001 page 3: len=%d has_newer=%v next_after=%v", len(a3.Items), a3.HasNewer, a3.NextAfter)
		}

		// 2. Short page + full walk visiting every match exactly once in both directions.
		chWalk := fixture.NewChannel(t, env, other)
		matchOffsets := []int64{0, 2, 1005, 2500, 2504}
		base := seedBudgetChannel(t, env, chWalk, other, target, 2505, matchOffsets...)
		wantAsc := make([]int64, len(matchOffsets))
		for i, off := range matchOffsets {
			wantAsc[i] = base + off
		}
		wantDesc := slices.Clone(wantAsc)
		slices.Reverse(wantDesc)

		var gotDesc []int64
		var before *int64
		for steps := 0; ; steps++ {
			if steps > 10 {
				t.Fatal("descending continuation failed to terminate")
			}
			pg := history(t, env, messages.HistoryQuery{ChannelID: chWalk, Limit: 50, Before: before, SenderID: &target.ID})
			gotDesc = append(gotDesc, seqs(pg.Items)...)
			if pg.HasOlder == nil {
				t.Fatal("missing has_older")
			}
			if !*pg.HasOlder {
				if pg.NextBefore != nil {
					t.Fatalf("final desc page carried next_before=%d", *pg.NextBefore)
				}
				break
			}
			if pg.NextBefore == nil || (before != nil && *pg.NextBefore >= *before) {
				t.Fatalf("desc step %d made no strict progress: prev=%v next=%v", steps, before, pg.NextBefore)
			}
			before = pg.NextBefore
		}
		if !slices.Equal(gotDesc, wantDesc) {
			t.Fatalf("desc walk = %v, want %v", gotDesc, wantDesc)
		}

		var gotAsc []int64
		after := p64(0)
		for steps := 0; ; steps++ {
			if steps > 10 {
				t.Fatal("ascending continuation failed to terminate")
			}
			pg := history(t, env, messages.HistoryQuery{ChannelID: chWalk, Limit: 50, After: after, SenderID: &target.ID})
			gotAsc = append(gotAsc, seqs(pg.Items)...)
			if pg.HasNewer == nil {
				t.Fatal("missing has_newer")
			}
			if !*pg.HasNewer {
				if pg.NextAfter != nil {
					t.Fatalf("final asc page carried next_after=%d", *pg.NextAfter)
				}
				break
			}
			if pg.NextAfter == nil || *pg.NextAfter <= *after {
				t.Fatalf("asc step %d made no strict progress: prev=%d next=%v", steps, *after, pg.NextAfter)
			}
			after = pg.NextAfter
		}
		if !slices.Equal(gotAsc, wantAsc) {
			t.Fatalf("asc walk = %v, want %v", gotAsc, wantAsc)
		}

		// 3. Cursors past either end and empty channels are ordinary empty pages (never 500).
		emptyCh := fixture.NewChannel(t, env, other)
		for _, q := range []messages.HistoryQuery{
			{ChannelID: emptyCh, Limit: 50, SenderID: &target.ID},
			{ChannelID: ch, Limit: 50, Before: p64(first), SenderID: &target.ID},
			{ChannelID: ch, Limit: 50, After: p64(first + 2*messages.MaxScan), SenderID: &target.ID},
		} {
			pg := history(t, env, q)
			if len(pg.Items) != 0 || pg.NextBefore != nil || pg.NextAfter != nil {
				t.Fatalf("out-of-range page not cleanly empty: %+v", pg)
			}
			if q.After == nil && (pg.HasOlder == nil || *pg.HasOlder) {
				t.Fatalf("expected has_older=false, got %+v", pg.HasOlder)
			}
			if q.After != nil && (pg.HasNewer == nil || *pg.HasNewer) {
				t.Fatalf("expected has_newer=false, got %+v", pg.HasNewer)
			}
		}
	})
}

// TestRule_message_50_SinceUntilMillisecond checks inclusive millisecond
// boundaries for since and until on both engines after moving them to Go.
func TestRule_message_50_SinceUntilMillisecond(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		m1 := send(t, env, ch, a, "one")
		time.Sleep(10 * time.Millisecond)
		m2 := send(t, env, ch, a, "two")
		time.Sleep(10 * time.Millisecond)
		m3 := send(t, env, ch, a, "three")

		exact := m2.CreatedAt.UTC().Truncate(time.Millisecond)
		plus1 := exact.Add(time.Millisecond)
		minus1 := exact.Add(-time.Millisecond)

		want(t, "since == m2", seqs(history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 10, Since: &exact}).Items), m3.Seq, m2.Seq)
		want(t, "since == m2+1ms", seqs(history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 10, Since: &plus1}).Items), m3.Seq)
		want(t, "until == m2", seqs(history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 10, Until: &exact}).Items), m2.Seq, m1.Seq)
		want(t, "until == m2-1ms", seqs(history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 10, Until: &minus1}).Items), m1.Seq)
		want(t, "since == until == m2", seqs(history(t, env, messages.HistoryQuery{ChannelID: ch, Limit: 10, Since: &exact, Until: &exact}).Items), m2.Seq)
	})
}

type hideAfterPhase1 struct {
	dialect.Queryer
	t      *testing.T
	env    *storetest.Env
	ch     int64
	hidden bool
}

func (h *hideAfterPhase1) QueryContext(ctx context.Context, stmt string, args ...any) (*sql.Rows, error) {
	rows, err := h.Queryer.QueryContext(ctx, stmt, args...)
	if err == nil && !h.hidden {
		h.hidden = true
		hide(h.t, h.env, h.ch)
	}
	return rows, err
}

// TestHistory_DeletedBetweenPhases proves that if a channel is hidden between
// Phase 1 and Phase 2, BySeqs withholds its messages and Phase 1's cursor does
// not crash or leak rows.
func TestHistory_DeletedBetweenPhases(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		m1 := send(t, env, ch, a, "first")
		m2 := send(t, env, ch, a, "second")
		w := &hideAfterPhase1{Queryer: env.DB.SQL(), t: t, env: env, ch: ch}
		pg, err := messages.NewStore(env.DB).History(t.Context(), w, messages.HistoryQuery{ChannelID: ch, Limit: 1})
		check(t, err)
		if len(pg.Items) != 0 {
			t.Fatalf("expected 0 items after concurrent hide, got %d", len(pg.Items))
		}
		if pg.HasOlder == nil || !*pg.HasOlder || pg.NextBefore == nil || *pg.NextBefore != m2.Seq {
			t.Fatalf("expected Phase 1 cursor %d, got has_older=%v next_before=%v (m1=%d)", m2.Seq, pg.HasOlder, pg.NextBefore, m1.Seq)
		}
	})
}
