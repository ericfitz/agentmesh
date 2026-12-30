//go:build apitest

package delivery

import (
	"database/sql"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/messages"
)

func (r receiving) allow(t *testing.T, read bool) {
	t.Helper()
	var acl []access.Entry
	if read {
		entry, err := channels.CreationEntry(r.agent.ID, "", []string{"read", "write"})
		if err != nil {
			t.Fatal(err)
		}
		acl = append(acl, entry)
	}
	if err := channels.SetACLForTest(t.Context(), r.in.Env.DB, r.channel, acl); err != nil {
		t.Fatal(err)
	}
}

func TestRebuild_ThroughAPI(t *testing.T) {
	r := receivingSession(t)
	other := r.subscribe(t)
	low := r.send(t, r.channel, map[string]string{"content": "lost read"})
	kept := r.send(t, other, map[string]string{"content": "kept"})
	high := r.send(t, r.channel, map[string]string{"content": "also hidden"})
	first := r.batch(t, nil, low, kept, high)
	r.allow(t, false)
	again := r.batch(t, nil, kept)
	if *again.BatchToken != *first.BatchToken {
		t.Fatal("lost access replaced pending token")
	}
	r.allow(t, true)
	// Even if a later hand-out shows both messages again, the earlier
	// omission holds this channel below the first excluded seq.
	restored := r.batch(t, nil, low, kept, high)
	if *restored.BatchToken != *first.BatchToken {
		t.Fatal("restored access replaced pending token")
	}
	next := r.batch(t, map[string]string{"ack": *first.BatchToken}, low, high)
	if *next.BatchToken == *first.BatchToken {
		t.Fatal("ack did not advance batch number")
	}
	if b := r.batch(t, map[string]string{"ack": *next.BatchToken}); b.BatchToken != nil {
		t.Fatal("held messages repeated twice")
	}
}

func TestRule_api_04_EmptyMessages(t *testing.T) {
	r := receivingSession(t)
	seq := r.send(t, r.channel, map[string]string{"content": "remove"})
	first := r.batch(t, nil, seq)
	d := r.in.Env.DB.Dialect()
	//nolint:gosec // The dialect supplies only placeholders. All values are bound.
	if _, err := r.in.Env.Owner.ExecContext(t.Context(), "DELETE FROM messages WHERE seq="+d.Placeholder(1), seq); err != nil {
		t.Fatal(r.in.Env.DB.Describe("test: delete", err))
	}
	again := r.batch(t, nil)
	if again.BatchToken == nil || *again.BatchToken != *first.BatchToken {
		t.Fatal("empty rebuild lost token")
	}
	if b := r.batch(t, map[string]string{"ack": *again.BatchToken}); b.BatchToken != nil {
		t.Fatal("empty rebuild failed to acknowledge")
	}
}

func TestReceive_GapVisibility(t *testing.T) {
	r := receivingSession(t)
	skipped := r.send(t, r.channel, map[string]string{"content": "before session"})
	r.session = openSession(t, r.in, r.agent, map[string]string{"backlog": "none"}, 201)
	if b := r.batch(t, nil); b.BatchToken != nil || b.Gaps != nil {
		t.Fatal("gap alone should stay pending on its cursor")
	}
	keep := r.send(t, r.channel, map[string]string{"content": "after session"})
	first := r.batch(t, nil, keep)
	if first.Gaps == nil || len(*first.Gaps) != 1 {
		t.Fatal("missing catch-up gap")
	}
	gap := (*first.Gaps)[0]
	if gap.Channel == nil || *gap.Channel != r.channel || gap.FromSeq != skipped || gap.ToSeq != skipped || gap.Reason != "catch_up" {
		t.Fatal("wrong gap range")
	}
	r.allow(t, false)
	hidden := r.batch(t, nil)
	if hidden.Gaps != nil || hidden.BatchToken == nil || *hidden.BatchToken != *first.BatchToken {
		t.Fatal("gap leaked or token changed after read was lost")
	}
}

func TestReceive_RebuildRedactedMessage(t *testing.T) {
	r := receivingSession(t)
	seq := r.send(t, r.channel, map[string]any{"content": "private", "subject": "subject", "metadata": map[string]string{"key": "value"}})
	first := r.batch(t, nil, seq)
	db := r.in.Env.DB
	if err := db.InTx(t.Context(), func(tx *sql.Tx) error {
		_, err := messages.NewStore(db).Redact(t.Context(), tx, r.channel, seq)
		return err
	}); err != nil {
		t.Fatal(db.Describe("test: redact", err))
	}
	again := r.batch(t, nil, seq)
	m := again.Messages[0]
	if *again.BatchToken != *first.BatchToken || !m.Redacted || m.Content != nil || m.Subject != nil || m.Metadata != nil {
		t.Fatal("hand-out leaked redacted text, subject or metadata")
	}
}

type receivePosition struct {
	seq, gap, acked sql.NullInt64
}

// Close deletes cursors but keeps subscriptions. A missing cursor must stay absent.
func (r receiving) position(t *testing.T) receivePosition {
	t.Helper()
	db := r.in.Env.DB
	p := db.Dialect().Placeholder
	var row receivePosition
	//nolint:gosec // Only dialect placeholders are interpolated.
	query := "SELECT c.seq,c.gap_from_seq,s.acked_seq FROM subscriptions s LEFT JOIN cursors c ON c.subscription_id=s.id AND c.session_id=" + p(1) + " WHERE s.identity_id=" + p(2) + " AND s.channel_id=" + p(3)
	if err := db.SQL().QueryRowContext(t.Context(), query, sessionRowID(t, r.session), r.agent.ID, r.channel).Scan(&row.seq, &row.gap, &row.acked); err != nil {
		t.Fatal(db.Describe("read receive position", err))
	}
	return row
}

// A tombstone differs from an ACL change. A replay still owes the same
// token, but neither its gap nor its message can be delivered or acked.
func TestReceive_HiddenDuringPending(t *testing.T) {
	r := receivingSession(t)
	r.send(t, r.channel, map[string]string{"content": "before"})
	r.session = openSession(t, r.in, r.agent, map[string]string{"backlog": "none"}, 201)
	seq := r.send(t, r.channel, map[string]string{"content": "waiting"})
	first := r.batch(t, nil, seq)
	if first.Gaps == nil || len(*first.Gaps) != 1 {
		t.Fatal("missing gap before hide")
	}
	db := r.in.Env.DB
	ctx := t.Context()
	before := r.position(t)
	if !before.gap.Valid || !before.seq.Valid || before.seq.Int64 >= seq {
		t.Fatal("missing pending position")
	}
	store := channels.NewStore(db)
	if err := db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := store.LockLive(ctx, tx, r.channel); err != nil {
			return err
		}
		return store.Hide(ctx, tx, r.channel)
	}); err != nil {
		t.Fatal(err)
	}
	again := r.batch(t, nil)
	if again.Gaps != nil || again.BatchToken == nil || *again.BatchToken != *first.BatchToken {
		t.Fatal("hidden channel leaked or pending token changed")
	}
	idle := r.batch(t, map[string]string{"ack": *first.BatchToken})
	// The delete took the cursor; the acknowledged mark stays where it was.
	if idle.BatchToken != nil || idle.Gaps != nil || r.position(t) != (receivePosition{acked: before.acked}) {
		t.Fatal("hidden channel returned data or advanced on acknowledgement")
	}
}
