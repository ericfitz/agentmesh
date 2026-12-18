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
	// Apply #154 items 2 and 3: immediate invalidation (no_invalidate => FALSE)
	// and locked statistics during the stale phase so auto stats cannot refresh.
	const (
		gather = "BEGIN DBMS_STATS.GATHER_TABLE_STATS(ownname=>USER,tabname=>'MESSAGES',cascade=>TRUE,estimate_percent=>100,no_invalidate=>FALSE); END;"
		lock   = "BEGIN DBMS_STATS.LOCK_TABLE_STATS(ownname=>USER,tabname=>'MESSAGES'); END;"
		unlock = "BEGIN DBMS_STATS.UNLOCK_TABLE_STATS(ownname=>USER,tabname=>'MESSAGES'); END;"
	)
	// Gather once target has ~1,250 messages (12,000 total) and all 256 senders
	// are represented, lock stats, then grow to 100,000 (50,000 target + 50,000 noise).
	const sample, total = 12000, 100000
	var loaded int64 = 1
	statsLocked := false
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
			// Match sparseSeq: n in 10001..90000 with MOD(n-10001,8) < 5 belongs
			// to ch (50,000 rows, 10 threads of 5,000, 256 senders); all other
			// 50,000 rows belong to noise (authored by a.ID).
			const copyRows = `INSERT INTO messages (seq,channel_id,sender_id,sender_kind,created_at,msg_type,content,reply_to,thread_root,redacted,size_bytes)
 SELECT m.seq+g.n-1,
        CASE WHEN g.n BETWEEN 10001 AND 90000 AND MOD(g.n-10001,8)<5 THEN :1 ELSE m.channel_id END,
        CASE WHEN g.n BETWEEN 10001 AND 90000 AND MOD(g.n-10001,8)<5
             THEN (SELECT id FROM identities WHERE name=:2||'-'||TO_CHAR(1+MOD(5*TRUNC((g.n-10001)/8)+MOD(g.n-10001,8),256)))
             ELSE m.sender_id END,
        m.sender_kind,m.created_at,m.msg_type,m.content,
        NULL,
        CASE WHEN g.n BETWEEN 10001 AND 90000 AND MOD(g.n-10001,8)<5
             THEN m.seq+10000+TRUNC(MOD(5*TRUNC((g.n-10001)/8)+MOD(g.n-10001,8),10)/5)*8+MOD(MOD(5*TRUNC((g.n-10001)/8)+MOD(g.n-10001,8),10),5)
             ELSE m.seq+g.n-1 END,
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
			t.Cleanup(func() {
				if statsLocked {
					ownerExec(t, env, unlock)
				}
				ownerExec(t, env, "DELETE FROM messages WHERE channel_id IN (:1,:2)", ch, noise)
				ownerExec(t, env, `DELETE FROM identities WHERE name IN
 (SELECT :1||'-'||TO_CHAR(LEVEL) FROM dual CONNECT BY LEVEL<=256)`, prefix)
				ownerExec(t, env, gather)
			})
			ownerExec(t, env, gather)
			ownerExec(t, env, lock)
			statsLocked = true
		}
		loaded = end
	}
	for _, phase := range []string{"stale", "fresh"} {
		if phase == "fresh" {
			ownerExec(t, env, unlock)
			statsLocked = false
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
		// Share one tag across latest-2-after-1001 and sender-none-1001 within
		// each phase so only the literal 1001 vs bound limit separates their
		// cursors, while isolating phases from each other.
		tag := " /* " + env.Unique("history") + " */"
		sparseHistory(t, env, db.SQL(), ch, a.ID, first-1, func(r historyRead, want int, index, name string) {
			// Give latest-2-first its own parse tag so it verifies #147
			// independently before 1001 is ever parsed in this phase.
			if name == "latest-2-first" {
				r.stmt += " /* " + env.Unique("first2") + " */"
			} else {
				r.stmt += tag
			}
			r.checkOracle(t, env, want, strings.ToUpper(index), phase+" "+name)
		})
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
	var index, table, crGets int64
	hasStopkey := false
	for _, l := range lines {
		if l.LastStarts == 0 {
			continue
		}
		if l.ID == 0 {
			crGets = l.LastCRBufferGets
		}
		// Match explicit SORT operations (not substring "SORT", because
		// FETCH FIRST shows as WINDOW NOSORT STOPKEY) and reject HASH JOIN.
		if (l.Operation == "SORT" && (strings.HasPrefix(l.Options, "ORDER BY") || l.Options == "JOIN")) ||
			l.Operation == "HASH JOIN" {
			t.Errorf("%s used %s %s", label, l.Operation, l.Options)
		}
		if strings.Contains(l.Options, "STOPKEY") {
			hasStopkey = true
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
	if !hasStopkey {
		t.Errorf("%s missing STOPKEY operation", label)
	}
	// The lowest seq can be read from the index alone.
	if index != int64(want) || table > int64(want) {
		t.Errorf("%s visited %d index entries and %d message rows, want %d entries and at most that many rows", label, index, table, want)
	}
	t.Logf("%s: index=%d table=%d cr_buffer_gets=%d", label, index, table, crGets)
}
