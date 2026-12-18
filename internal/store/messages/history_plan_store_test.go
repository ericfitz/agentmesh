//go:build store

package messages_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Intercept the Phase 1 metadata read and lowest-sequence read made by History.
type historyTrace struct {
	dialect.Queryer
	page, low historyRead
}
type historyRead struct {
	stmt string
	args []any
}

func (r *historyTrace) QueryContext(ctx context.Context, s string, args ...any) (*sql.Rows, error) {
	if r.page.stmt == "" {
		r.page = historyRead{s, args}
	}
	return r.Queryer.QueryContext(ctx, s, args...)
}
func (r *historyTrace) QueryRowContext(ctx context.Context, s string, args ...any) *sql.Row {
	r.low = historyRead{s, args}
	return r.Queryer.QueryRowContext(ctx, s, args...)
}

type pgRead struct {
	Kind      string  `json:"Node Type"`
	Relation  string  `json:"Relation Name"`
	Index     string  `json:"Index Name"`
	Rows      float64 `json:"Actual Rows"`
	Loops     float64 `json:"Actual Loops"`
	Removed   float64 `json:"Rows Removed by Filter"`
	Rechecked float64 `json:"Rows Removed by Index Recheck"`
	Plans     []pgRead
}

type pgPlanStats struct {
	messages      float64
	bitmapKeys    float64
	hasSort       bool
	hasBitmapHeap bool
	badIndexes    []string
}

// pgTempIndex maps the real schema index name to the auto-generated name used
// by CREATE TEMP TABLE messages (LIKE messages INCLUDING INDEXES).
func pgTempIndex(realName string) string {
	switch realName {
	case "msg_channel_seq_ix":
		return "messages_channel_id_seq_idx"
	case "msg_channel_thread_seq_ix":
		return "messages_channel_id_thread_root_seq_idx"
	default:
		return realName
	}
}

// Inspect every node in the plan: no Sort, no Bitmap Heap Scan, and no
// scan on msg_pk / messages_pkey or msg_sender_id_ix / messages_sender_id_idx.
func (p pgRead) inspect(wantIndex string, st *pgPlanStats) {
	if p.Kind == "Sort" {
		st.hasSort = true
	}
	if p.Kind == "Bitmap Heap Scan" {
		st.hasBitmapHeap = true
	}
	if p.Relation == "messages" {
		st.messages += (p.Rows + p.Removed + p.Rechecked) * p.Loops
	}
	if p.Kind == "Bitmap Index Scan" {
		st.bitmapKeys += p.Rows * p.Loops
	}
	tempWant := pgTempIndex(wantIndex)
	if p.Index != "" && (p.Index == "msg_pk" || p.Index == "messages_pkey" ||
		p.Index == "msg_sender_id_ix" || p.Index == "messages_sender_id_idx" ||
		(wantIndex != "" && p.Relation == "messages" && p.Index != wantIndex && p.Index != tempWant)) {
		st.badIndexes = append(st.badIndexes, p.Index)
	}
	for _, c := range p.Plans {
		c.inspect(wantIndex, st)
	}
}

// A named PREPARE makes force_generic_plan meaningful even if the driver
// does not cache statements. EXECUTE accepts only this fixture's numbers and booleans.
func (r historyRead) check(t *testing.T, tx *sql.Tx, limit int, wantIndex, label string) {
	t.Helper()
	ctx := t.Context()
	params := make([]string, len(r.args))
	for i, arg := range r.args {
		switch arg.(type) {
		case bool, int, int64:
			params[i] = fmt.Sprint(arg)
		default:
			t.Fatalf("unexpected history argument %T", arg)
		}
	}
	//nolint:gosec // Only the SELECT emitted by History.
	_, err := tx.ExecContext(ctx, "PREPARE history_read AS "+r.stmt)
	check(t, err)
	var raw []byte
	//nolint:gosec // Integers and booleans only.
	check(t, tx.QueryRowContext(ctx, "EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) EXECUTE history_read("+strings.Join(params, ",")+")").Scan(&raw))
	_, err = tx.ExecContext(ctx, "DEALLOCATE history_read")
	check(t, err)
	var plan []struct{ Plan pgRead }
	check(t, json.Unmarshal(raw, &plan))
	if len(plan) != 1 {
		t.Fatal("missing history plan")
	}
	var st pgPlanStats
	plan[0].Plan.inspect(wantIndex, &st)
	if st.hasSort {
		t.Errorf("%s used a Sort node", label)
	}
	if st.hasBitmapHeap {
		t.Errorf("%s used a Bitmap Heap Scan node", label)
	}
	if len(st.badIndexes) > 0 {
		t.Errorf("%s scanned disallowed index(es) %v (want %s)", label, st.badIndexes, wantIndex)
	}
	if st.messages != float64(limit) || st.bitmapKeys > 0 {
		t.Errorf("%s visited %.0f messages and %.0f bitmap keys, want %d messages and 0 bitmap keys", label, st.messages, st.bitmapKeys, limit)
	}
}

// sparseSeq maps a 0-based target-channel ordinal k (0..49999) to its global
// sequence offset in the 100,000-row fixture:
//   - 1..10000: noise (10,000 rows, sender = a.ID)
//   - 10001..90000: 5 target rows + 3 noise rows per 8-row block (50,000 target + 30,000 noise)
//   - 90001..100000: noise (10,000 rows, sender = a.ID)
func sparseSeq(delta, k int64) int64 {
	return delta + 10001 + (k/5)*8 + (k % 5)
}

// The target's 50,000 messages are interleaved in the middle 80,000 of 100,000,
// while noiseSender owns all 50,000 noise messages and 0 in target.
// Walking msg_pk visits unrelated messages; walking msg_sender_id_ix visits
// 50,000 noise rows (#148); sorting the channel visits 50,000 (#134/#147).
func TestHistory_SparseReads(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch, noise := fixture.NewChannel(t, env, a), fixture.NewChannel(t, env, a)
		if env.Engine == dialect.Oracle {
			oracleSparseHistory(t, env, a, ch, noise)
			return
		}
		ctx := t.Context()
		tx, err := env.Owner.BeginTx(ctx, nil)
		check(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, "CREATE TEMP TABLE messages (LIKE messages INCLUDING INDEXES) ON COMMIT DROP")
		check(t, err)
		// Cycle 256 senders through target (50,000 rows -> sender 1 owns 196 rows).
		// Agent a owns all 50,000 noise rows and 0 in target.
		prefix := env.Unique("sparse")
		_, err = tx.ExecContext(ctx, `INSERT INTO identities (name,kind,admin,created_at)
 SELECT $1::text||'-'||n,'agent',false,CURRENT_TIMESTAMP FROM generate_series(1,256) AS n`, prefix)
		check(t, err)
		// Analyze a small stale sample (first 10% = ~5,000 target rows, ~10,000 total)
		// before loading the remaining 90,000 rows without re-analyzing.
		const insert = `INSERT INTO pg_temp.messages (seq,channel_id,sender_id,sender_kind,created_at,msg_type,content,thread_root,redacted,size_bytes)
 SELECT n,
        CASE WHEN n BETWEEN 10001 AND 90000 AND (n-10001)%8 < 5 THEN $1::bigint ELSE $2::bigint END,
        CASE WHEN n BETWEEN 10001 AND 90000 AND (n-10001)%8 < 5
             THEN (SELECT id FROM identities WHERE name=$5::text||'-'||(1 + (5*((n-10001)/8) + (n-10001)%8)%256))
             ELSE $3 END,
        'agent',CURRENT_TIMESTAMP,'chat','x',
        CASE WHEN n BETWEEN 10001 AND 90000 AND (n-10001)%8 < 5
             THEN 10001 + (((5*((n-10001)/8) + (n-10001)%8)%10)/5)*8 + (((5*((n-10001)/8) + (n-10001)%8)%10)%5)
             ELSE n END,
        false,1
 FROM generate_series(1,100000) AS n WHERE (n <= 12000) = $4`
		_, err = tx.ExecContext(ctx, insert, ch, noise, a.ID, true, prefix)
		check(t, err)
		_, err = tx.ExecContext(ctx, "ANALYZE pg_temp.messages")
		check(t, err)
		_, err = tx.ExecContext(ctx, insert, ch, noise, a.ID, false, prefix)
		check(t, err)
		for _, phase := range []string{"stale", "fresh"} {
			if phase == "fresh" {
				_, err = tx.ExecContext(ctx, "ANALYZE pg_temp.messages")
				check(t, err)
			}
			for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
				_, err = tx.ExecContext(ctx, "SET LOCAL plan_cache_mode = "+mode) //nolint:gosec // fixed modes
				check(t, err)
				sparseHistory(t, env, tx, ch, a.ID, 0, func(r historyRead, want int, index, name string) {
					r.check(t, tx, want, index, phase+" "+mode+" "+name)
				})
			}
		}
	})
}

// delta is the offset of row one in the real message sequence.
// noiseSender owns 50,000 messages in the noise channel and 0 in ch.
func sparseHistory(t *testing.T, env *storetest.Env, qr dialect.Queryer, ch, noiseSender, delta int64, measure func(historyRead, int, string, string)) {
	t.Helper()
	s := messages.NewStore(env.DB)
	lowestWant := sparseSeq(delta, 0)

	// 1. First parse of limit-2 unfiltered (#147 regression, independent of 1001).
	q2First := &historyTrace{Queryer: qr}
	p2First, err := s.History(t.Context(), q2First, messages.HistoryQuery{ChannelID: ch, Limit: 2})
	check(t, err)
	if len(p2First.Items) != 2 || p2First.Items[0].Seq != sparseSeq(delta, 49999) || p2First.Items[1].Seq != sparseSeq(delta, 49998) {
		t.Fatalf("latest-2-first: unexpected items")
	}
	measure(q2First.page, 3, "msg_channel_seq_ix", "latest-2-first")

	// 2. Hard-parse the filtered 1001 variant BEFORE a subsequent limit-2 page
	// (DBA Blocking 2 cursor-isolation check + #148 50k other-channel sender +
	// security #7821 50k target channel non-matching filter).
	qNone := &historyTrace{Queryer: qr}
	pNone, err := s.History(t.Context(), qNone, messages.HistoryQuery{ChannelID: ch, Limit: 50, SenderID: &noiseSender})
	check(t, err)
	if len(pNone.Items) != 0 || pNone.HasOlder == nil || !*pNone.HasOlder || pNone.NextBefore == nil || *pNone.NextBefore != sparseSeq(delta, 49000) {
		t.Fatalf("sender-none-1001: len=%d has_older=%v next_before=%v want %d", len(pNone.Items), pNone.HasOlder, pNone.NextBefore, sparseSeq(delta, 49000))
	}
	measure(qNone.page, messages.MaxScan+1, "msg_channel_seq_ix", "sender-none-1001")

	// 3. Limit-2 unfiltered AFTER the 1001 filtered statement has been parsed.
	q2After := &historyTrace{Queryer: qr}
	p2After, err := s.History(t.Context(), q2After, messages.HistoryQuery{ChannelID: ch, Limit: 2})
	check(t, err)
	if len(p2After.Items) != 2 || p2After.Items[0].Seq != sparseSeq(delta, 49999) {
		t.Fatalf("latest-2-after-1001: unexpected items")
	}
	measure(q2After.page, 3, "msg_channel_seq_ix", "latest-2-after-1001")

	// 4. All original #134/#147 unfiltered pagination shapes + lowest.
	var sender int64
	for _, tc := range []struct {
		name          string
		before, after *int64
		startK        int64
		count         int
	}{
		{"latest", nil, nil, 49999, 1},
		{"latest-full", nil, nil, 49999, 200},
		{"after", nil, p64(0), 0, 50},
		{"before", p64(sparseSeq(delta, 25000)), nil, 24999, 1},
		{"middle", nil, p64(sparseSeq(delta, 25000)), 25001, 1},
	} {
		q := &historyTrace{Queryer: qr}
		page, err := s.History(t.Context(), q, messages.HistoryQuery{ChannelID: ch, Limit: tc.count, Before: tc.before, After: tc.after})
		check(t, err)
		if len(page.Items) != tc.count || page.LowestRetained == nil || *page.LowestRetained != lowestWant {
			t.Fatalf("incorrect %s history page: len=%d lowest=%v want %d", tc.name, len(page.Items), page.LowestRetained, lowestWant)
		}
		if tc.name == "after" {
			sender = page.Items[0].SenderID
		}
		step := int64(-1)
		if tc.after != nil {
			step = 1
		}
		for i, got := range page.Items {
			wantSeq := sparseSeq(delta, tc.startK+int64(i)*step)
			if got.ChannelID != ch || got.Seq != wantSeq {
				t.Fatalf("incorrect %s history row %d: got %d want %d", tc.name, i, got.Seq, wantSeq)
			}
		}
		measure(q.page, tc.count+1, "msg_channel_seq_ix", tc.name)
		if tc.name == "latest" {
			measure(q.low, 1, "msg_channel_seq_ix", "lowest")
		}
	}

	// 5. Filtered sender with sparse matches inside ch: bounded to 1001 rows on msg_channel_seq_ix.
	qSender := &historyTrace{Queryer: qr}
	pSender, err := s.History(t.Context(), qSender, messages.HistoryQuery{ChannelID: ch, Limit: 50, SenderID: &sender})
	check(t, err)
	// Sender 1 owns k % 256 == 0. In newest 1000 rows (k = 49000..49999):
	// k = 49920, 49664, 49408, 49152 (4 matches).
	if len(pSender.Items) != 4 || pSender.HasOlder == nil || !*pSender.HasOlder || pSender.NextBefore == nil || *pSender.NextBefore != sparseSeq(delta, 49000) {
		t.Fatalf("sender-matches-1001: len=%d has_older=%v next_before=%v", len(pSender.Items), pSender.HasOlder, pSender.NextBefore)
	}
	for i, wantK := range []int64{49920, 49664, 49408, 49152} {
		if pSender.Items[i].SenderID != sender || pSender.Items[i].Seq != sparseSeq(delta, wantK) {
			t.Fatalf("sender-matches row %d: got seq %d want %d", i, pSender.Items[i].Seq, sparseSeq(delta, wantK))
		}
	}
	measure(qSender.page, messages.MaxScan+1, "msg_channel_seq_ix", "sender-matches-1001")

	// 6. Selective since filter matching nothing on 50k channel: bounded to 1001 rows.
	future := time.Now().UTC().Add(time.Hour)
	qSince := &historyTrace{Queryer: qr}
	pSince, err := s.History(t.Context(), qSince, messages.HistoryQuery{ChannelID: ch, Limit: 50, Since: &future})
	check(t, err)
	if len(pSince.Items) != 0 || pSince.HasOlder == nil || !*pSince.HasOlder || pSince.NextBefore == nil || *pSince.NextBefore != sparseSeq(delta, 49000) {
		t.Fatalf("since-none-1001: len=%d has_older=%v next_before=%v", len(pSince.Items), pSince.HasOlder, pSince.NextBefore)
	}
	measure(qSince.page, messages.MaxScan+1, "msg_channel_seq_ix", "since-none-1001")

	// 7. Thread index (5,000 rows in thread 0): unfiltered 50+1 and filtered 1001.
	root := sparseSeq(delta, 0)
	qThread := &historyTrace{Queryer: qr}
	pThread, err := s.History(t.Context(), qThread, messages.HistoryQuery{ChannelID: ch, Limit: 50, ThreadRoot: &root})
	check(t, err)
	if len(pThread.Items) != 50 {
		t.Fatalf("thread page has %d rows, want 50", len(pThread.Items))
	}
	for i, m := range pThread.Items {
		wantK := int64(49990 - 10*i)
		if m.ThreadRoot != root || m.ChannelID != ch || m.Seq != sparseSeq(delta, wantK) {
			t.Fatalf("incorrect thread row %d: got %d want %d", i, m.Seq, sparseSeq(delta, wantK))
		}
	}
	measure(qThread.page, 51, "msg_channel_thread_seq_ix", "thread")

	qThreadFiltered := &historyTrace{Queryer: qr}
	pTF, err := s.History(t.Context(), qThreadFiltered, messages.HistoryQuery{ChannelID: ch, Limit: 50, ThreadRoot: &root, SenderID: &noiseSender})
	check(t, err)
	if len(pTF.Items) != 0 || pTF.HasOlder == nil || !*pTF.HasOlder || pTF.NextBefore == nil || *pTF.NextBefore != sparseSeq(delta, 40000) {
		t.Fatalf("thread-filtered-1001: len=%d has_older=%v next_before=%v want %d", len(pTF.Items), pTF.HasOlder, pTF.NextBefore, sparseSeq(delta, 40000))
	}
	measure(qThreadFiltered.page, messages.MaxScan+1, "msg_channel_thread_seq_ix", "thread-filtered-1001")
}

// TestHistory_MeasureFilteredBudget measures the worst filtered history pages
// (1,001 examined / 0 matched, and 1,001 examined + 1 MiB Phase 2) with
// exchange counts and Decision 53 RTT-adjusted timings on both engines
// (security #7821 item 1, DBA Note 1).
func TestHistory_MeasureFilteredBudget(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		other, target := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		chEmpty := fixture.NewChannel(t, env, other)
		seedBudgetChannel(t, env, chEmpty, other, target, messages.MaxScan+50)

		// Channel with 16 x 64 KiB matching messages at the tail of a 1,000-row
		// window (preceded by 984 non-matching rows in descending order) so a
		// filtered page examines 1,001 rows AND fetches a full 1 MiB in Phase 2.
		chFull := fixture.NewChannel(t, env, other)
		body64k := strings.Repeat("b", store.MaxTextBytes)
		vTarget := view(t, env, target)
		// Send 18 matching 64 KiB messages first (oldest), then 984 non-matching messages.
		for range 18 {
			_, err := appendOn(ctx, env.DB, messages.NewMessage{ChannelID: chFull, Sender: vTarget, Content: body64k}, nil)
			check(t, err)
		}
		seedBudgetChannel(t, env, chFull, other, target, 984)

		rtt := env.RoundTrip(t)
		cfg := env.Config
		cfg.MaxOpenConns, cfg.MaxIdleConns = 1, 1
		var counter storetest.ExchangeCounter
		db, err := store.OpenForTest(ctx, cfg, counter.Wrap)
		check(t, err)
		t.Cleanup(func() { _ = db.Close() })
		check(t, db.SQL().PingContext(ctx))

		ms := messages.NewStore(db)
		measure := func(label string, q messages.HistoryQuery, wantItems int, wantMore bool) {
			t.Helper()
			before := counter.Count()
			start := time.Now()
			pg, err := ms.History(ctx, db.SQL(), q)
			elapsed := time.Since(start)
			exchanges := int(counter.Count() - before)
			check(t, err)
			if len(pg.Items) != wantItems || pg.HasOlder == nil || *pg.HasOlder != wantMore {
				t.Fatalf("%s: got items=%d has_older=%v, want %d and %v", label, len(pg.Items), pg.HasOlder, wantItems, wantMore)
			}
			adjusted := max(elapsed-time.Duration(exchanges)*rtt, 0)
			t.Logf("history_measure engine=%s case=%s exchanges=%d rtt=%s raw=%s adjusted=%s", env.Engine, label, exchanges, rtt, elapsed, adjusted)
		}
		measure("1001_examined_0_matched", messages.HistoryQuery{ChannelID: chEmpty, Limit: 50, SenderID: &target.ID}, 0, true)
		measure("1001_examined_1MiB_phase2", messages.HistoryQuery{ChannelID: chFull, Limit: 200, SenderID: &target.ID}, 16, true)
	})
}
