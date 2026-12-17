//go:build store

package delivery_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Interleave 5,000 rows of a second channel so a walk by global seq does
// extra work. Both engines must put the cursor at the same sparse boundary.
func TestCatchup_SparseTail(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db, ctx := env.DB, t.Context()
		a := fixture.NewAgent(t, env)
		w, noise := newWindowFor(t, env, a, 1), newWindowFor(t, env, a, 1)
		first := w.seq[0]
		const n = 5000
		gatherMessageStats(t, env)
		growBacklog(t, env, a.ID, []delivery.Subscription{w.sub, noise.sub}, first, 2, 2*n)
		if ok, err := unsubscribe(ctx, db, a.ID, noise.sub.ChannelID); err != nil || !ok {
			t.Fatalf("unsubscribe extra channel: removed=%t err=%v", ok, err)
		}
		check := func(t *testing.T) {
			for _, count := range []int{10, 100} {
				// The sequence immediately before the retained tail is in the other channel.
				session := w.open(t, "recent", count, 0, first+2*int64(n-count)-1, first)
				if env.Engine != dialect.Oracle {
					continue
				}
				s, id := sessionStore(db, count), session.View.ID()
				measureOraclePage(t, env, count, func(ctx context.Context, tx *sql.Tx) error {
					who, err := idrow.LockLive(ctx, tx, db.Dialect(), a.ID)
					if err != nil {
						return err
					}
					if _, err = tx.ExecContext(ctx, "DELETE FROM cursors WHERE session_id=:1", id); err != nil {
						return err
					}
					return delivery.SeedCursors(s, ctx, tx, id, delivery.OpenParams{Identity: who, Backlog: "recent"})
				})
			}
		}
		if env.Engine == dialect.Oracle {
			t.Run("stale", func(t *testing.T) {
				checkMessageStats(t, env, 2*n-2)
				check(t)
			})
			gatherMessageStats(t, env)
			checkMessageStats(t, env, 0)
		}
		check(t)
	})
}

// Verify that the optimizer's statistics really predate the growth, then
// verify the refresh. The schema can already hold rows from earlier tests.
func checkMessageStats(t *testing.T, env *storetest.Env, added int64) {
	t.Helper()
	var table, index, actual int64
	err := env.Owner.QueryRowContext(t.Context(), `SELECT
 (SELECT num_rows FROM user_tables WHERE table_name='MESSAGES'),
 (SELECT num_rows FROM user_indexes WHERE index_name='MSG_CHANNEL_SEQ_IX'),
 (SELECT COUNT(*) FROM messages) FROM dual`).Scan(&table, &index, &actual)
	if err != nil {
		t.Fatal(env.DB.Describe("check message statistics", err))
	}
	t.Logf("messages: table statistics %d, index statistics %d, actual %d", table, index, actual)
	if actual-table != added || actual-index != added {
		t.Fatalf("expected %d messages added since gathering statistics", added)
	}
}

func gatherMessageStats(t *testing.T, env *storetest.Env) {
	t.Helper()
	if env.Engine != dialect.Oracle {
		return
	}
	if _, err := env.Owner.ExecContext(t.Context(), "BEGIN DBMS_STATS.GATHER_TABLE_STATS(ownname=>USER, tabname=>'MESSAGES', cascade=>TRUE); END;"); err != nil {
		t.Fatal(env.DB.Describe("gather message statistics", err))
	}
}

func measureOraclePage(t *testing.T, env *storetest.Env, count int, run func(context.Context, *sql.Tx) error) {
	t.Helper()
	plan, err := env.RowSourceStats(t.Context(), env.DB.SQL(), func(ctx context.Context, tx *sql.Tx) error {
		if err := run(ctx, tx); err != nil {
			return env.DB.Describe("measure Oracle page", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range plan {
		t.Logf("limit=%d id=%d parent=%d %s %s %s starts=%d rows=%d buffers=%d", count, l.ID, l.ParentID, l.Operation, l.Options, l.ObjectName, l.LastStarts, l.LastOutputRows, l.LastCRBufferGets)
	}
	if err := oraclePageBound(plan, count); err != nil {
		t.Fatal(err)
	}
}

// The grouped query sorts its final, bounded result. Check only the path
// from the message index to the first join. A sort there reads the entire
// range before the limit, even with a top-N buffer. One extra row for the populated channel
// covers the stop-key lookahead.
func oraclePageBound(plan []storetest.PlanLine, count int) error {
	byID := make(map[int]storetest.PlanLine, len(plan))
	for _, l := range plan {
		byID[l.ID] = l
	}
	var index, table int64
	for _, l := range plan {
		if l.LastStarts == 0 {
			continue
		}
		switch l.ObjectName {
		case "MSG_PK":
			return errors.New("global message index")
		case "MESSAGES":
			if l.Operation != "TABLE ACCESS" || l.Options != "BY INDEX ROWID" {
				return fmt.Errorf("messages access %s %s", l.Operation, l.Options)
			}
			table += l.LastOutputRows
		case "MSG_CHANNEL_SEQ_IX":
			if strings.Contains(l.Options, "MIN/MAX") {
				continue
			} // first message above the mark
			if l.Operation != "INDEX" || !strings.HasPrefix(l.Options, "RANGE SCAN") {
				return fmt.Errorf("unexpected channel index access %s", l.Options)
			}
			stop := false
			for p, ok := byID[l.ParentID]; ok; p, ok = byID[p.ParentID] {
				if p.Operation == "NESTED LOOPS" {
					break
				}
				switch p.Operation + " " + p.Options {
				case "COUNT STOPKEY", "WINDOW NOSORT STOPKEY":
					stop = true
				default:
					if strings.HasPrefix(p.Options, "ORDER BY") || p.Operation == "WINDOW" || strings.Contains(p.Operation, "JOIN") {
						return fmt.Errorf("unbounded path through %s %s", p.Operation, p.Options)
					}
				}
			}
			if !stop {
				return errors.New("no stop key over the channel index")
			}
			if l.LastStarts != 2 {
				return fmt.Errorf("channel index started %d times, want 2 (one live channel and one empty inbox)", l.LastStarts)
			}
			index += l.LastOutputRows
		default:
			continue
		}
	}
	// Only the live channel can return rows. Averaging over both starts
	// would let it scan twice its limit. Allow just one lookahead row.
	if index < int64(count) || index > int64(count+1) || table < int64(count) || table > int64(count+1) {
		return fmt.Errorf("index rows %d, table rows %d, want %d to %d for one nonempty channel", index, table, count, count+1)
	}
	return nil
}
