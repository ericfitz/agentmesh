//go:build store

package messages_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Intercept the page and lowest-sequence reads made by History itself.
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
	Rows      float64 `json:"Actual Rows"`
	Loops     float64 `json:"Actual Loops"`
	Removed   float64 `json:"Rows Removed by Filter"`
	Rechecked float64 `json:"Rows Removed by Index Recheck"`
	Plans     []pgRead
}

// A BitmapAnd can read an entire channel index even if the heap
// fetches just a handful of messages for one sender.
func (p pgRead) reads() (messages, bitmapKeys float64) {
	if p.Relation == "messages" {
		messages = (p.Rows + p.Removed + p.Rechecked) * p.Loops
	}
	if p.Kind == "Bitmap Index Scan" {
		bitmapKeys = p.Rows * p.Loops
	}
	for _, c := range p.Plans {
		m, b := c.reads()
		messages += m
		bitmapKeys += b
	}
	return messages, bitmapKeys
}

// A named PREPARE makes force_generic_plan meaningful even if the driver
// does not cache statements. EXECUTE accepts only this fixture's numbers and booleans.
func (r historyRead) check(t *testing.T, tx *sql.Tx, limit int, label string) {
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
	n, keys := plan[0].Plan.reads()
	if n != float64(limit) || keys > float64(limit) {
		t.Errorf("%s visited %.0f messages and %.0f bitmap keys, want %d messages and at most that many keys", label, n, keys, limit)
	}
}

// The target's 10,000 messages are interleaved in the middle 20,000
// of 100,000. Walking the global seq index visits unrelated messages.
// Sorting the whole channel visits 10,000 even for a two-row page.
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
		// Cycle 256 senders through the target. The first owns just 40
		// messages and none in the other channel.
		prefix := env.Unique("sparse")
		_, err = tx.ExecContext(ctx, `INSERT INTO identities (name,kind,admin,created_at)
 SELECT $1::text||'-'||n,'agent',false,CURRENT_TIMESTAMP FROM generate_series(1,256) AS n`, prefix)
		check(t, err)
		// Analyze a representative tenth before loading the remainder.
		const insert = `INSERT INTO pg_temp.messages (seq,channel_id,sender_id,sender_kind,created_at,msg_type,content,thread_root,redacted,size_bytes)
 SELECT n,CASE WHEN n BETWEEN 40001 AND 60000 AND n%2=1 THEN $1::bigint ELSE $2::bigint END,
 CASE WHEN n BETWEEN 40001 AND 60000 AND n%2=1
      THEN (SELECT id FROM identities WHERE name=$5::text||'-'||(1+((n-40001)/2)%256))
      ELSE $3 END,'agent',CURRENT_TIMESTAMP,'chat','x',n,false,1
 FROM generate_series(1,100000) AS n WHERE (n%100 < 10) = $4`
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
				sparseHistory(t, env, tx, ch, 0, func(r historyRead, want int, name string) {
					r.check(t, tx, want, phase+" "+mode+" "+name)
				})
			}
		}
	})
}

// delta is the offset of row one in the real message sequence.
func sparseHistory(t *testing.T, env *storetest.Env, qr dialect.Queryer, ch, delta int64, measure func(historyRead, int, string)) {
	t.Helper()
	s := messages.NewStore(env.DB)
	var sender int64
	for _, tc := range []struct {
		name          string
		before, after *int64
		first         int64
		count         int
	}{
		{"latest", nil, nil, 59999, 1},
		{"latest-full", nil, nil, 59999, 200},
		{"after", nil, p64(0), 40001, 50},
		{"before", p64(delta + 50001), nil, 49999, 1},
		{"middle", nil, p64(delta + 50001), 50003, 1},
	} {
		q := &historyTrace{Queryer: qr}
		page, err := s.History(t.Context(), q, messages.HistoryQuery{ChannelID: ch, Limit: tc.count, Before: tc.before, After: tc.after})
		check(t, err)
		if len(page.Items) != tc.count || page.LowestRetained == nil || *page.LowestRetained != delta+40001 {
			t.Fatalf("incorrect %s history page", tc.name)
		}
		if tc.name == "after" {
			sender = page.Items[0].SenderID
		}
		step := int64(-2)
		if tc.after != nil {
			step = 2
		}
		for i, got := range page.Items {
			if got.ChannelID != ch || got.Seq != delta+tc.first+int64(i)*step {
				t.Fatalf("incorrect %s history row %d", tc.name, i)
			}
		}
		measure(q.page, tc.count+1, tc.name)
		if tc.name == "latest" {
			measure(q.low, 1, "lowest")
		}
	}

	// These 40 matches guard one distribution. Sender filters can still
	// scan the whole channel or the sender's messages across channels.
	q := &historyTrace{Queryer: qr}
	page, err := s.History(t.Context(), q, messages.HistoryQuery{ChannelID: ch, Limit: 50, SenderID: &sender})
	check(t, err)
	if len(page.Items) != 40 {
		t.Fatalf("sender page has %d rows, want 40", len(page.Items))
	}
	for i, m := range page.Items {
		if m.SenderID != sender || m.Seq != delta+40001+int64(39-i)*512 {
			t.Fatalf("incorrect sender row %d", i)
		}
	}
	measure(q.page, 40, "sender")
}
