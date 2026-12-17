//go:build store

package messages_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// RowSourceStats uses a new session, so commit the fixture under the
// same locks as an append. Reserve the remaining seqs and copy the seed
// in two contiguous batches. The package shares its commit counter.
func oracleSparseHistory(t *testing.T, env *storetest.Env, a fixture.Agent, ch, noise int64) {
	t.Helper()
	ctx, db := t.Context(), env.DB
	d := db.Dialect()
	prefix := env.Unique("sparse")
	first := send(t, env, noise, a, "x").Seq
	const gather = "BEGIN DBMS_STATS.GATHER_TABLE_STATS(ownname=>USER,tabname=>'MESSAGES',cascade=>TRUE,estimate_percent=>100); END;"
	// Gather once the channel has 1,000 messages and all senders
	// are represented. Then grow it tenfold without refreshing.
	const sample, total = 42000, 100000
	var loaded int64 = 1
	for _, end := range []int64{sample, total} {
		count := end - loaded
		err := db.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, d, a.ID); err != nil {
				return err
			}
			for _, id := range []int64{min(ch, noise), max(ch, noise)} {
				if _, err := channels.NewStore(db).LockLive(ctx, tx, id); err != nil {
					return err
				}
			}
			next, _, err := counters.NextSeq(ctx, tx, d, store.LockWait)
			if err != nil {
				return err
			}
			if next != first+loaded {
				return fmt.Errorf("sparse history reservation was not contiguous")
			}
			if _, err := tx.ExecContext(ctx, "UPDATE counters SET value=value+:1 WHERE name=:2", count-1, counters.CommitOrder); err != nil {
				return err
			}
			if loaded == 1 {
				if _, err := tx.ExecContext(ctx, `INSERT INTO identities (name,kind,admin,created_at)
 SELECT :1||'-'||TO_CHAR(LEVEL),'agent',0,SYS_EXTRACT_UTC(SYSTIMESTAMP)
 FROM dual CONNECT BY LEVEL<=256`, prefix); err != nil {
					return err
				}
			}
			// Divide the selected channel into ten interleaved threads.
			// Their roots are the first ten messages in that channel.
			const copyRows = `INSERT INTO messages (seq,channel_id,sender_id,sender_kind,created_at,msg_type,content,reply_to,thread_root,redacted,size_bytes)
 SELECT m.seq+g.n-1,CASE WHEN g.n BETWEEN 40001 AND 60000 AND MOD(g.n,2)=1 THEN :1 ELSE m.channel_id END,
        CASE WHEN g.n BETWEEN 40001 AND 60000 AND MOD(g.n,2)=1
             THEN (SELECT id FROM identities WHERE name=:2||'-'||TO_CHAR(1+MOD(TRUNC((g.n-40001)/2),256)))
             ELSE m.sender_id END,
        m.sender_kind,m.created_at,m.msg_type,m.content,
        CASE WHEN g.n BETWEEN 40021 AND 60000 AND MOD(g.n,2)=1 THEN m.seq+40000+MOD(g.n-40001,20) END,
        CASE WHEN g.n BETWEEN 40001 AND 60000 AND MOD(g.n,2)=1 THEN m.seq+40000+MOD(g.n-40001,20) ELSE m.seq+g.n-1 END,
        m.redacted,m.size_bytes
 FROM messages m CROSS JOIN (SELECT LEVEL+:3 AS n FROM dual CONNECT BY LEVEL<=:4) g WHERE m.seq=:5`
			res, err := tx.ExecContext(ctx, copyRows, ch, prefix, loaded, count, first)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != count {
				return fmt.Errorf("inserted %d sparse history rows, want %d", n, count)
			}
			return nil
		})
		if err != nil {
			t.Fatal(db.Describe("load sparse history", err))
		}
		if loaded == 1 {
			// Store tests share one schema, including across -count runs. Keep
			// this fixture out of the next run's statistics and leave the commit
			// counter alone. Both channels and the generated sender names are private.
			t.Cleanup(func() {
				ownerExec(t, env, "DELETE FROM messages WHERE channel_id IN (:1,:2)", ch, noise)
				ownerExec(t, env, `DELETE FROM identities WHERE name IN
 (SELECT :1||'-'||TO_CHAR(LEVEL) FROM dual CONNECT BY LEVEL<=256)`, prefix)
				ownerExec(t, env, gather)
			})

			ownerExec(t, env, gather)
		}
		loaded = end
	}
	for _, phase := range []string{"stale", "fresh"} {
		if phase == "fresh" {
			ownerExec(t, env, gather)
		}
		var tab, channel, sender, thread, actual int64
		err := env.Owner.QueryRowContext(ctx, `SELECT
   (SELECT num_rows FROM user_tables WHERE table_name='MESSAGES'),
   (SELECT num_rows FROM user_indexes WHERE index_name='MSG_CHANNEL_SEQ_IX'),
   (SELECT num_rows FROM user_indexes WHERE index_name='MSG_SENDER_ID_IX'),
   (SELECT num_rows FROM user_indexes WHERE index_name='MSG_CHANNEL_THREAD_SEQ_IX'),
   (SELECT COUNT(*) FROM messages) FROM dual`).Scan(&tab, &channel, &sender, &thread, &actual)
		if err != nil {
			t.Fatal(db.Describe("read message statistics", err))
		}
		wantStats := actual
		if phase == "stale" {
			wantStats -= total - sample
		}
		if tab != wantStats || channel != wantStats || sender != wantStats || thread != wantStats {
			t.Fatalf("%s statistics table=%d channel=%d sender=%d thread=%d want=%d actual=%d", phase, tab, channel, sender, thread, wantStats, actual)
		}
		t.Logf("%s history table=%d channel=%d sender=%d thread=%d actual=%d", phase, tab, channel, sender, thread, actual)
		// A distinct, hint-free comment forces a new parse for these
		// statistics. Reusing an invalidated cursor can reset the
		// execution counter that RowSourceStats checks.
		tag := " /* " + env.Unique("history") + " */"
		sparseHistory(t, env, db.SQL(), ch, first-1, func(r historyRead, want int, name string) {
			r.stmt += tag
			key := "MSG_CHANNEL_SEQ_IX"
			if name == "sender" {
				key = "MSG_SENDER_ID_IX"
			}
			r.checkOracle(t, env, want, key, phase+" "+name)
		})

		// The first thread has 1,000 rows. Its newest 50 and the
		// pagination lookahead must be read directly from the thread index.
		root := first + 40000
		q := &historyTrace{Queryer: db.SQL()}
		page, err := messages.NewStore(db).History(ctx, q, messages.HistoryQuery{ChannelID: ch, Limit: 50, ThreadRoot: &root})
		check(t, err)
		if len(page.Items) != 50 {
			t.Fatalf("thread page has %d rows, want 50", len(page.Items))
		}
		for i, m := range page.Items {
			if m.ThreadRoot != root || m.ChannelID != ch || m.Seq != root+20*int64(999-i) {
				t.Fatalf("incorrect thread row %d", i)
			}
		}
		q.page.stmt += tag
		q.page.checkOracle(t, env, 51, "MSG_CHANNEL_THREAD_SEQ_IX", phase+" thread")
	}
}

// Use the actual cursor with its original binds. An estimated plan or
// the output of the top-N sort alone cannot bound the source rows.
func (r historyRead) checkOracle(t *testing.T, env *storetest.Env, want int, key, label string) {
	t.Helper()
	lines, err := env.RowSourceStats(t.Context(), env.DB.SQL(), func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, r.stmt, r.args...)
		if err != nil {
			return env.DB.Describe("query sparse history", err)
		}
		defer func() { _ = rows.Close() }()
		n := 0
		for rows.Next() {
			n++
		}
		if err := rows.Err(); err != nil {
			return env.DB.Describe("read sparse history", err)
		}
		if n != want {
			return fmt.Errorf("%s returned %d rows, want %d", label, n, want)
		}
		return nil
	})
	check(t, err)
	var index, table int64
	for _, l := range lines {
		if l.LastStarts == 0 {
			continue
		}
		switch l.ObjectName {
		case "MSG_PK":
			t.Errorf("%s scanned the global message index", label)
		case key:
			if !strings.Contains(l.Options, "RANGE SCAN") {
				t.Errorf("%s missing range scan on %s", label, key)
			}
			index += l.LastOutputRows
		case "MSG_CHANNEL_SEQ_IX", "MSG_SENDER_ID_IX", "MSG_CHANNEL_THREAD_SEQ_IX":
			t.Errorf("%s also scanned %d entries of %s", label, l.LastOutputRows, l.ObjectName)
		case "MESSAGES":
			if strings.Contains(l.Options, "FULL") {
				t.Errorf("%s full message scan", label)
			}
			table += l.LastOutputRows
		}
	}
	// The lowest seq can be read from the index alone.
	if index != int64(want) || table > int64(want) {
		t.Errorf("%s visited %d index entries and %d message rows, want %d entries and at most that many rows", label, index, table, want)
	}
}
