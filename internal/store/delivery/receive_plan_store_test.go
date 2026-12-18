//go:build store

package delivery_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Interleave 500 own messages across all 100 subscriptions and the inbox.
// Ten channels also get 4,500 later messages and start deep in the index.
// The five rounds should never scan the already acknowledged prefix. Seed with one real append and set operations.
const sparseRows = 101*500 + 10*4500

func sparseReceiver(t *testing.T, env *storetest.Env) receiver {
	t.Helper()
	r := newReceiver(t, env, 0)
	fixture.MoveSessionLease(t, env, r.session.View.ID(), time.Hour)
	inbox := r.inbox(t)
	r.subs = []delivery.Subscription{inbox}
	first := r.send(t, 0, &r.session.View, "", "own")
	gatherMessageStats(t, env)
	r.grow(t, first, 1, sparseRows)
	ctx, db := t.Context(), env.DB
	d := db.Dialect()
	p := d.Placeholder
	prefix := "general/" + env.Unique("pages") + "-"
	who := r.caller.IdentityID()
	if err := db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, d, who); err != nil {
			return err
		}
		if err := r.seedSubscriptions(ctx, tx, prefix, first, 100); err != nil {
			return err
		}
		//nolint:gosec // Fixed identifiers and dialect placeholders.
		ins := "INSERT INTO cursors (session_id,subscription_id,seq) SELECT " + p(1) + ",s.id,0 FROM subscriptions s JOIN channels c ON c.id=s.channel_id WHERE s.identity_id=" + p(2) + " AND c.live_name LIKE " + p(3)
		if err := seedRows(ctx, tx, 100, ins, r.session.View.ID(), who, prefix+"%"); err != nil {
			return err
		}
		// Leave every 101st row in the inbox.
		//nolint:gosec // All values bound. Only placeholder text varies.
		move := "UPDATE messages m SET channel_id=(SELECT c.id FROM channels c WHERE c.live_name=" + p(1) + "||CAST(MOD(m.seq-" + p(2) + "," + p(3) + ") AS VARCHAR(20))) WHERE m.seq BETWEEN " + p(4) + " AND " + p(5)
		end := first + 101*500
		if err := seedRows(ctx, tx, 50000, move+" AND MOD(m.seq-"+p(6)+",101)<>100", prefix, first, 101, first, end-1, first); err != nil {
			return err
		}
		if err := seedRows(ctx, tx, 45000, move, prefix, end, 10, end, first+sparseRows-1); err != nil {
			return err
		}
		// Leave 500 messages on each channel. For channels 0 to 9
		// the cursor skips their first 500 and 4,000 later messages.
		//nolint:gosec // Fixed identifiers and dialect placeholders.
		deep := "UPDATE cursors SET seq=" + p(1) + " WHERE session_id=" + p(2) + " AND subscription_id IN (SELECT s.id FROM subscriptions s JOIN channels c ON c.id=s.channel_id WHERE c.live_name LIKE " + p(3) + " AND LENGTH(c.live_name)=" + p(4) + ")"
		return seedRows(ctx, tx, 10, deep, end+10*4000-1, r.session.View.ID(), prefix+"%", len(prefix)+1)
	}); err != nil {
		t.Fatal(db.Describe("seed grouped pages", err))
	}
	// Sort the generated names by their numeric suffix so the first ten
	// channels have 5,000 rows each, regardless of insertion order.
	//nolint:gosec // Fixed SQL and dialect placeholders.
	stmt := "SELECT s.id,c.id FROM subscriptions s JOIN channels c ON c.id=s.channel_id WHERE s.identity_id=" + p(1) + " AND c.live_name LIKE " + p(2) + " ORDER BY LENGTH(c.live_name),c.live_name"
	rows, err := db.SQL().QueryContext(ctx, stmt, who, prefix+"%")
	if err != nil {
		t.Fatal(db.Describe("read seeded subscriptions", err))
	}
	defer func() { _ = rows.Close() }()
	r.subs = nil
	for rows.Next() {
		var sub delivery.Subscription
		if err := rows.Scan(&sub.ID, &sub.ChannelID); err != nil {
			t.Fatal(err)
		}
		r.subs = append(r.subs, sub)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(r.subs) != 100 {
		t.Fatalf("got %d ordinary subscriptions", len(r.subs))
	}
	r.subs = append(r.subs, inbox)
	return r
}

func TestReceive_SparsePages(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := sparseReceiver(t, env)
		check := func(t *testing.T) {
			for _, width := range []int{1, 10, 100, 101} {
				for _, count := range []int{10, 100} {
					if width > 10 && count != 100 {
						continue
					}
					p := r.params(count, "")
					if width < 101 {
						for _, sub := range r.subs[:width] {
							p.Filter = append(p.Filter, sub.ChannelID)
						}
					}
					// Roll the batch back so each shape has the same input and floor.
					batch, reads := r.logBatch(t, p, true)
					if batch.Token == "" || len(batch.Messages) != 0 || len(reads) != width {
						t.Fatalf("expected a progress token and %d channels, got %d messages from %d channels", width, len(batch.Messages), len(reads))
					}
					for _, sub := range r.subs[:width] {
						pages := reads[sub.ChannelID]
						if len(pages) != 5 {
							t.Fatalf("channel %d: expected five reads, got %d", sub.ChannelID, len(pages))
						}
						for i, page := range pages {
							if page.round != i+1 || page.rows != count || page.query != pages[0].query {
								t.Fatalf("channel %d: want identical statement, round %d and %d rows, got round %d and %d rows", sub.ChannelID, i+1, count, page.round, page.rows)
							}
							if got, want := len(page.args), 3*width+3; got != want {
								t.Fatalf("%d channels used %d binds, want %d", width, got, want)
							}
						}
					}
					pages := reads[r.subs[0].ChannelID]
					for _, page := range pages {
						if env.Engine == dialect.Oracle {
							r.measureRefill(t, page, width, count)
						} else {
							r.measurePostgresPage(t, page, width, count)
						}
					}
				}
			}
		}
		if env.Engine == dialect.Oracle {
			t.Run("stale", func(t *testing.T) {
				checkMessageStats(t, env, sparseRows-1)
				check(t)
			})
			gatherMessageStats(t, env)
			checkMessageStats(t, env, 0)
		} else if _, err := env.Owner.ExecContext(t.Context(), "ANALYZE messages"); err != nil {
			t.Fatal(env.DB.Describe("analyze grouped pages", err))
		}
		check(t)
	})
}

// Replay each grouped statement once, with its actual binds and the
// identity lock on this stable fixture. Each measured batch was rolled back.
func (r receiver) measureRefill(t *testing.T, page pageRead, n, count int) {
	t.Helper()
	want := pageBounds{starts: n, minRows: n * count, maxRows: n * count}
	t.Logf("channels=%d limit=%d round=%d", n, count, page.round)
	measureOraclePage(t, r.env, want, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, r.env.DB.Dialect(), r.caller.IdentityID()); err != nil {
			return err
		}
		log := pageLog{Tx: tx}
		counts, err := log.pageSizes(ctx, page.query, page.args...)
		if err != nil {
			return err
		}
		for _, sub := range r.subs[:n] {
			if got := counts[sub.ChannelID]; got != count {
				return fmt.Errorf("channel %d returned %d rows, want %d", sub.ChannelID, got, count)
			}
		}
		return nil
	})
}

// PostgreSQL reports per-loop averages. All selected channels have the
// same full page, so loops × rows measures the visits for this fixture.
type pgPage struct {
	Relation  string  `json:"Relation Name"`
	Index     string  `json:"Index Name"`
	Rows      float64 `json:"Actual Rows"`
	Loops     float64 `json:"Actual Loops"`
	Removed   float64 `json:"Rows Removed by Filter"`
	Rechecked float64 `json:"Rows Removed by Index Recheck"`
	Plans     []pgPage
}

func (p pgPage) visits() (starts, rows float64) {
	if p.Relation == "messages" {
		rows = (p.Rows + p.Removed + p.Rechecked) * p.Loops
		if p.Index == "msg_channel_seq_ix" {
			starts = p.Loops
		}
	}
	for _, child := range p.Plans {
		n, m := child.visits()
		starts += n
		rows += m
	}
	return starts, rows
}

// Name the prepared statement so the generic-plan check also exercises
// drivers that execute unnamed statements. The only parameters are integers.
func (r receiver) measurePostgresPage(t *testing.T, page pageRead, width, count int) {
	t.Helper()
	ctx, db := t.Context(), r.env.DB
	params := make([]string, len(page.args))
	for i, v := range page.args {
		switch v.(type) {
		case int, int64:
			params[i] = fmt.Sprint(v)
		default:
			t.Fatalf("unexpected page bind %T", v)
		}
	}
	tx, err := db.SQL().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := idrow.LockLive(ctx, tx, db.Dialect(), r.caller.IdentityID()); err != nil {
		t.Fatal(err)
	}
	//nolint:gosec // SQL emitted by the store. All values are still placeholders.
	if _, err := tx.ExecContext(ctx, "PREPARE receive_page AS "+page.query); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := tx.ExecContext(ctx, "DEALLOCATE receive_page"); err != nil {
			t.Error(err)
		}
	}()
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		//nolint:gosec // Two fixed modes.
		if _, err := tx.ExecContext(ctx, "SET LOCAL plan_cache_mode = "+mode); err != nil {
			t.Fatal(err)
		}
		var raw []byte
		//nolint:gosec // Only decimal integers from the typed parameters above.
		if err := tx.QueryRowContext(ctx, "EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) EXECUTE receive_page("+strings.Join(params, ",")+")").Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var plans []struct{ Plan pgPage }
		if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
			t.Fatalf("expected one execution plan, err=%v", err)
		}
		starts, rows := plans[0].Plan.visits()
		t.Logf("%s channels=%d limit=%d round=%d starts=%.0f rows=%.0f", mode, width, count, page.round, starts, rows)
		if starts != float64(width) || rows != float64(width*count) {
			t.Errorf("wanted %d bounded index starts and %d visits", width, width*count)
		}
	}
}
