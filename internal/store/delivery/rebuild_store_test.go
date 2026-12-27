//go:build store

package delivery_test

import (
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

// Keep write available while read is revoked. The caller can still see the
// channel, but visibility and subscription alone never allow delivery.
func (r receiver) readGrant(t *testing.T, i int, allow bool) {
	t.Helper()
	names := []string{"write"}
	if allow {
		names = append(names, "read")
	}
	e, err := channels.CreationEntry(r.caller.IdentityID(), "", names)
	if err != nil {
		t.Fatal(err)
	}
	if err := channels.SetACLForTest(t.Context(), r.env.DB, r.subs[i].ChannelID, []access.Entry{e}); err != nil {
		t.Fatal(err)
	}
}

func (r receiver) held(t *testing.T, i int, want int64) {
	t.Helper()
	db := r.env.DB
	p := db.Dialect().Placeholder
	var h sql.NullInt64
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT held_below_seq FROM batch_channels WHERE session_id="+p(1)+" AND subscription_id="+p(2), r.session.View.ID(), r.subs[i].ID).Scan(&h); err != nil {
		t.Fatal(db.Describe("test: read held position", err))
	}
	if h.Valid != (want != 0) || h.Int64 != want {
		t.Fatalf("held position %v, want %d (zero is NULL)", h, want)
	}
}

func (r receiver) deleteMessage(t *testing.T, seq int64) {
	t.Helper()
	d := r.env.DB.Dialect()
	//nolint:gosec // Only dialect placeholders are interpolated. Values are bound.
	if _, err := r.env.Owner.ExecContext(t.Context(), "DELETE FROM messages WHERE seq="+d.Placeholder(1), seq); err != nil {
		t.Fatal(r.env.DB.Describe("test: delete message", err))
	}
}

func TestRule_delivery_24_RebuildLeavesOut(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 2)
		lost := r.send(t, 0, nil, "", "deny")
		gone := r.send(t, 1, nil, "", "delete")
		redacted := r.send(t, 1, nil, "subject", "redact")
		kept := r.send(t, 1, nil, "", "keep")
		first := r.receive(t, r.params(20, ""))
		checkMessages(t, first, lost, gone, redacted, kept)
		r.readGrant(t, 0, false)
		r.deleteMessage(t, gone)
		d := env.DB.Dialect()
		//nolint:gosec // Only dialect placeholders are interpolated. Values are bound.
		if _, err := env.Owner.ExecContext(t.Context(), "UPDATE messages SET content=NULL, search_id=NULL, redacted="+d.Placeholder(1)+" WHERE seq="+d.Placeholder(2), d.Bool(true), redacted); err != nil {
			t.Fatal(env.DB.Describe("test: redact", err))
		}
		again := r.receive(t, r.params(20, ""))
		checkMessages(t, again, redacted, kept)
		if again.Token != first.Token || !again.Messages[0].Redacted || again.Messages[0].Content != "" || again.Messages[0].Subject != "" || again.Messages[1].Content != "keep" {
			t.Fatal("redelivery did not reflect current message state")
		}
		r.held(t, 0, lost)
		r.held(t, 1, 0)
	})

}

func TestRule_delivery_24_LostThenRestoredBeforeAck(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 2)
		own := r.send(t, 0, &r.session.View, "", "passed")
		low := r.send(t, 0, nil, "", "hold here")
		ok := r.send(t, 1, nil, "", "still readable")
		high := r.send(t, 0, nil, "", "also held")
		first := r.receive(t, r.params(20, ""))
		checkMessages(t, first, low, ok, high)
		r.readGrant(t, 0, false)
		denied := r.receive(t, r.params(20, ""))
		checkMessages(t, denied, ok)
		r.held(t, 0, low)
		r.readGrant(t, 0, true)
		restored := r.receive(t, r.params(20, ""))
		checkMessages(t, restored, low, ok, high)
		if denied.Token != first.Token || restored.Token != first.Token {
			t.Fatal("permission change replaced the pending token")
		}
		r.held(t, 0, low)
		next := r.receive(t, r.params(20, first.Token))
		checkMessages(t, next, low, high)
		if next.Token == first.Token {
			t.Fatal("ack did not create a new batch")
		}
		r.checkCursor(t, 0, own, 0)
		r.checkMark(t, 0, own)
		r.checkCursor(t, 1, ok, 0)
		r.checkMark(t, 1, ok)
		r.held(t, 0, 0)
		r.receive(t, r.params(20, next.Token))
		r.checkCursor(t, 0, high, 0)
		r.checkMark(t, 0, high)
	})
}

func TestRebuild_LowestHeldNeverRaised(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		low := r.send(t, 0, nil, "", "earlier")
		high := r.send(t, 0, nil, "", "later")
		batch := r.receive(t, r.params(20, ""))
		r.readGrant(t, 0, false)
		checkMessages(t, r.receive(t, r.params(20, "")))
		r.held(t, 0, low)
		r.deleteMessage(t, low)
		checkMessages(t, r.receive(t, r.params(20, "")))
		r.held(t, 0, low)
		r.readGrant(t, 0, true)
		next := r.receive(t, r.params(20, batch.Token))
		checkMessages(t, next, high)
		r.checkCursor(t, 0, low-1, 0)
	})
}

func TestRule_delivery_24_NoReadAtAck(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 3)
		a := r.send(t, 0, nil, "", "lost")
		b := r.send(t, 1, nil, "", "still readable")
		own := r.send(t, 2, &r.session.View, "", "passed")
		first := r.receive(t, r.params(20, ""))
		checkMessages(t, first, a, b)
		r.readGrant(t, 0, false)
		r.readGrant(t, 2, false)
		// No intermediate hand-out. Ack must make its own access decision
		// even for a channel that had no batch_items entry.
		if got := r.receive(t, r.params(20, first.Token)); got.Token != "" || len(got.Messages) > 0 {
			t.Fatal("lost-read acknowledgement left a pending batch")
		}
		for _, i := range []int{0, 2} {
			r.checkCursor(t, i, 0, 0)
			r.checkMark(t, i, 0)
		}
		r.checkCursor(t, 1, b, 0)
		r.checkMark(t, 1, b)
		r.readGrant(t, 0, true)
		r.readGrant(t, 2, true)
		p := r.params(20, "")
		p.IncludeOwn = true
		checkMessages(t, r.receive(t, p), a, own)
	})
}

func TestRule_delivery_24_UnsubscribeResubscribeAck(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 2)
		a := r.send(t, 0, nil, "", "subscribe again")
		b := r.send(t, 1, nil, "", "unsubscribe")
		first := r.receive(t, r.params(20, ""))
		checkMessages(t, first, a, b)
		ctx, who := t.Context(), r.caller.IdentityID()
		for _, sub := range r.subs {
			if ok, err := unsubscribe(ctx, env.DB, who, sub.ChannelID); err != nil || !ok {
				t.Fatalf("unsubscribe: %v %v", ok, err)
			}
		}
		newSub, made, err := subscribe(ctx, env.DB, who, r.subs[0].ChannelID, true)
		if err != nil || !made || newSub.ID == r.subs[0].ID {
			t.Fatalf("subscription id did not change: %v", err)
		}
		r.subs[0] = newSub
		replay := r.receive(t, r.params(20, ""))
		checkMessages(t, replay, a, b)
		if replay.Token != first.Token {
			t.Fatal("an unsubscribe replaced a pending batch")
		}
		next := r.receive(t, r.params(20, first.Token))
		checkMessages(t, next, a)
		r.checkCursor(t, 0, 0, 0)
		r.checkMark(t, 0, 0)
		var n int
		p := env.DB.Dialect().Placeholder
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM cursors WHERE session_id="+p(1)+" AND subscription_id="+p(2), r.session.View.ID(), r.subs[1].ID).Scan(&n); err != nil || n != 0 {
			t.Fatalf("recreated removed cursor: %d, %v", n, err)
		}
	})
}

func TestRule_delivery_24_NeverBackward(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		first := r.send(t, 0, nil, "", "earlier")
		b := r.receive(t, r.params(20, ""))
		checkMessages(t, b, first)
		higher := r.send(t, 0, nil, "", "later")
		p := env.DB.Dialect().Placeholder
		//nolint:gosec // Only dialect placeholders are interpolated. Values are bound.
		if _, err := env.Owner.ExecContext(t.Context(), "UPDATE cursors SET seq="+p(1)+" WHERE session_id="+p(2)+" AND subscription_id="+p(3), higher, r.session.View.ID(), r.subs[0].ID); err != nil {
			t.Fatal(env.DB.Describe("test: advance cursor", err))
		}
		if got := r.receive(t, r.params(20, b.Token)); got.Token != "" {
			t.Fatal("old acknowledgement repeated a passed message")
		}
		r.checkCursor(t, 0, higher, 0)
	})
}

func TestRule_delivery_23_EmptyRebuildKeepsToken(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		gone := r.send(t, 0, nil, "", "deleted")
		b := r.receive(t, r.params(20, ""))
		checkMessages(t, b, gone)
		r.deleteMessage(t, gone)
		again := r.receive(t, r.params(20, ""))
		checkMessages(t, again)
		if again.Token != b.Token {
			t.Fatal("lost empty rebuild token")
		}
		if next := r.receive(t, r.params(20, again.Token)); next.Token != "" {
			t.Fatal("ack of deleted message left a batch")
		}
		r.checkCursor(t, 0, gone, 0)
		r.checkMark(t, 0, gone)
	})
}

func TestRule_delivery_15_DeliveredWhenReadReturns(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		r.readGrant(t, 0, false)
		first := r.send(t, 0, nil, "", "while denied")
		if b := r.receive(t, r.params(20, "")); b.Token != "" || len(b.Messages) > 0 {
			t.Fatal("delivered without read")
		}
		r.checkCursor(t, 0, 0, 0)
		r.readGrant(t, 0, true)
		second := r.send(t, 0, nil, "", "after restoration")
		checkMessages(t, r.receive(t, r.params(20, "")), first, second)
	})
}

func TestRule_delivery_27_GapOfUnreadableChannel(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		from := r.send(t, 0, nil, "", "skip")
		keep := r.send(t, 0, nil, "", "keep")
		r.session = openFor(t, env.DB, sessionStore(env.DB, 100), r.caller.IdentityID(), delivery.OpenParams{Backlog: "all", CatchupMessages: 1})
		first := r.receive(t, r.params(20, ""))
		checkMessages(t, first, keep)
		if len(first.Gaps) != 1 || first.Gaps[0].FromSeq != from {
			t.Fatal("expected catch-up gap")
		}
		r.readGrant(t, 0, false)
		hidden := r.receive(t, r.params(20, ""))
		if hidden.Token != first.Token || len(hidden.Messages) != 0 || len(hidden.Gaps) != 0 {
			t.Fatal("lost read disclosed gap or message or lost token")
		}
		if b := r.receive(t, r.params(20, hidden.Token)); b.Token != "" || len(b.Gaps) != 0 {
			t.Fatal("ack while denied exposed a gap")
		}
		r.checkCursor(t, 0, keep-1, from)
		r.checkMark(t, 0, 0)
		r.readGrant(t, 0, true)
		next := r.receive(t, r.params(20, ""))
		checkMessages(t, next, keep)
		if !slices.Equal(first.Gaps, next.Gaps) {
			t.Fatal("denied acknowledgement consumed gap")
		}
	})
}

// The public subscribe path refuses agents on a memory channel. Preserve
// their existing subscription while changing the fixture kind to exercise
// the second line of defense at selection, redelivery and acknowledgement.
func TestRebuild_MemoryOnlyForHumans(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		ctx, db := t.Context(), env.DB
		ch := r.subs[0].ChannelID
		seq := r.send(t, 0, nil, "", "shared before the kind changed")
		original := r.receive(t, r.params(20, ""))
		checkMessages(t, original, seq)
		//nolint:gosec // Only the placeholder is dialect text. The id is bound.
		if _, err := env.Owner.ExecContext(ctx, "UPDATE channels SET kind='memory' WHERE id="+db.Dialect().Placeholder(1), ch); err != nil {
			t.Fatal(db.Describe("test: memory fixture", err))
		}
		denied := r.receive(t, r.params(20, ""))
		checkMessages(t, denied)
		if denied.Token != original.Token {
			t.Fatal("changed pending token")
		}
		r.held(t, 0, seq)
		if b := r.receive(t, r.params(20, original.Token)); b.Token != "" || len(b.Messages) > 0 {
			t.Fatal("agent received memory")
		}
		r.checkCursor(t, 0, 0, 0)
		r.checkMark(t, 0, 0)
		// Positive control with the same access grant, channel and message.
		id := storetest.SeedIdentity(t, env, env.Unique("human"), access.Human, false)
		// SeedIdentity bypasses inbox provisioning. Leave no missing inbox
		// for a later startup backfill in this shared schema.
		if err := db.InTx(ctx, func(tx *sql.Tx) error {
			owner, err := idrow.LockLive(ctx, tx, db.Dialect(), id)
			if err != nil {
				return err
			}
			_, err = inboxStore(db, true).ProvisionInbox(ctx, tx, owner)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		principal, err := tokens.NewStore(db).Lookup(ctx, credential.Hash(storetest.SeedToken(t, env, id, time.Hour)))
		if err != nil {
			t.Fatal(err)
		}
		sub, created, err := subscribe(ctx, db, id, ch, true)
		if err != nil || !created {
			t.Fatalf("human subscription: %v, %v", created, err)
		}
		human := receiver{env: env, caller: principal, subs: []delivery.Subscription{sub}, session: openFor(t, db, sessionStore(db, 100), id, delivery.OpenParams{})}
		b := human.receive(t, human.params(20, ""))
		checkMessages(t, b, seq)
		human.receive(t, human.params(20, b.Token))
		human.checkCursor(t, 0, seq, 0)
	})
}

// The 1 MiB limit splits 100 full-size messages across seven batches.
func TestReceive_LargeBacklog(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		r := newReceiver(t, env, 1)
		first := r.send(t, 0, nil, "", strings.Repeat("x", 65536))
		r.grow(t, first, 1, 100)
		b := r.receive(t, r.params(100, ""))
		for sent := 0; sent < 100; {
			n := min(16, 100-sent)
			checkMessages(t, b, consecutive(first+int64(sent), n)...)
			for _, m := range b.Messages {
				if len(m.Content) != 65536 {
					t.Fatal("large message truncated")
				}
			}
			sent += n
			b = r.receive(t, r.params(100, b.Token))
		}
		if b.Token != "" || len(b.Messages) != 0 {
			t.Fatal("large backlog not exhausted")
		}
		r.checkCursor(t, 0, first+99, 0)
	})
}
