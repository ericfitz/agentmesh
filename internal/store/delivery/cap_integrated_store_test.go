//go:build store

package delivery_test

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Record the reads without repeating any query inside the transaction.
type timedPages struct {
	*sql.Tx
	pages []pageRead
}

func (l *timedPages) QueryContext(ctx context.Context, stmt string, args ...any) (*sql.Rows, error) {
	// Record all metadata reads, including any accidental direct page.
	if strings.Contains(stmt, "m.size_bytes,m.session_id FROM ") {
		l.pages = append(l.pages, pageRead{query: stmt, args: slices.Clone(args)})
	}
	return l.Tx.QueryContext(ctx, stmt, args...)
}

// Seed two contiguous runs from actual appends. Interleave both by
// channel so every channel needs all five pages before the first batch
// can end. No per-channel round trips are needed to build the backlog.
func capReceiver(t *testing.T, env *storetest.Env, n, rowsPerChannel int) (receiver, []int64) {
	t.Helper()
	r := newReceiver(t, env, 2)
	fixture.MoveSessionLease(t, env, r.session.View.ID(), time.Hour)
	first := r.send(t, 0, &r.session.View, "", "own")
	r.grow(t, first, 1, n*rowsPerChannel)
	last := r.send(t, 0, nil, "", "deliverable")
	if last != first+int64(n*rowsPerChannel) {
		t.Fatal("expected contiguous message runs")
	}
	// Leave one extra unread message on each of the two original channels.
	r.grow(t, last, 1, n+1)
	r.send(t, 1, nil, "", "unread")
	db, ctx := env.DB, t.Context()
	who := r.caller.IdentityID()
	d := db.Dialect()
	p := d.Placeholder
	prefix := "general/" + env.Unique("cap") + "-"
	if err := db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, d, who); err != nil {
			return err
		}
		ch := channels.NewStore(db)
		for _, sub := range r.subs {
			if _, err := ch.LockLive(ctx, tx, sub.ChannelID); err != nil {
				return err
			}
		}
		for _, sub := range r.subs {
			if err := ch.Hide(ctx, tx, sub.ChannelID); err != nil {
				return err
			}
		}
		if err := r.seedSubscriptions(ctx, tx, prefix, first, int64(n)); err != nil {
			return err
		}
		//nolint:gosec // Fixed identifiers and dialect placeholders only.
		ins := "INSERT INTO cursors (session_id,subscription_id,seq) SELECT " + p(1) + ",s.id,0 FROM subscriptions s JOIN channels c ON c.id=s.channel_id WHERE s.identity_id=" + p(2) + " AND c.live_name LIKE " + p(3)
		if err := seedRows(ctx, tx, int64(n), ins, r.session.View.ID(), who, prefix+"%"); err != nil {
			return err
		}
		//nolint:gosec // Fixed identifiers and dialect placeholders only.
		move := "UPDATE messages m SET channel_id=(SELECT c.id FROM channels c WHERE c.live_name=" + p(1) + "||CAST(MOD(m.seq-" + p(2) + "," + p(3) + ") AS VARCHAR(20))) WHERE m.seq BETWEEN " + p(4) + " AND " + p(5)
		return seedRows(ctx, tx, int64(n*(rowsPerChannel+1)), move, prefix, first, n, first, last+int64(n)-1)
	}); err != nil {
		t.Fatal(db.Describe("seed subscription ceiling", err))
	}
	want := make([]int64, n)
	for i := range want {
		want[i] = last + int64(i)
	}
	return r, want
}

func TestReceive_WorstCaseUnderLock(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		const channels, count, pages = 100, 100, 5
		ctx := t.Context()
		r, want := capReceiver(t, env, channels, count*pages)
		db := env.DB

		var trace timedPages
		var batch delivery.Batch
		if err := db.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, db.Dialect(), r.caller.IdentityID()); err != nil {
				return err
			}
			trace = timedPages{Tx: tx}
			var err error
			batch, err = delivery.ReceiveOn(sessionStore(db, 100), ctx, &trace, r.params(count, ""))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(batch.Messages) != 0 || batch.Token == "" {
			t.Fatalf("first receive: got %d messages, want only a progress token", len(batch.Messages))
		}

		// One grouped read per round, independent of the channel count.
		if len(trace.pages) != pages {
			t.Fatalf("recorded %d page queries, want %d", len(trace.pages), pages)
		}

		// No ack yet, so the cursors and fixture are unchanged. Count the exact
		// recorded queries after the commit, outside the interval under test.
		totals := map[int64]int{}
		if err := db.InTx(ctx, func(tx *sql.Tx) error {
			clear(totals)
			log := pageLog{Tx: tx}
			for _, read := range trace.pages {
				n, err := log.pageSizes(ctx, read.query, read.args...)
				if err != nil {
					return err
				}
				for ch, rows := range n {
					totals[ch] += rows
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, hidden := range r.subs {
			if totals[hidden.ChannelID] != 0 {
				t.Fatal("page read from a deleted channel")
			}
		}
		if len(totals) != channels {
			t.Fatalf("read %d channels, want %d live channels", len(totals), channels)
		}
		total := 0
		for id, n := range totals {
			if n != count*pages {
				t.Fatalf("channel %d: read %d metadata rows, want %d", id, n, count*pages)
			}
			total += n
		}
		t.Logf("subscriptions=%d count=%d metadata_rows=%d page_queries=%d", channels, count, total, len(trace.pages))
		checkMessages(t, r.receive(t, r.params(count, batch.Token)), want...)
	})
}
