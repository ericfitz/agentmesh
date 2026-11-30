package maintenance

import (
	"context"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/trusttest"
)

func jobNames(s Service) []string {
	var out []string
	for _, j := range s.Jobs() {
		out = append(out, j.Name)
	}
	return out
}

// TestExpiredLeafRemovalJob: the job runs where the two old signing key jobs
// ran (before the last job) and only when Trust is set; its count is the rows
// removed (ADR 0019 section 4.16).
func TestExpiredLeafRemovalJob(t *testing.T) {
	a, _, clk := twoCores(t)
	for _, n := range jobNames(a) {
		if n == "expired leaf removal" || n == "signing key rotation" || n == "signing key removal" {
			t.Fatalf("job %q present with Trust nil", n)
		}
	}
	fx := trusttest.New(t, time.UnixMilli(startMs))
	fx.Install(t, a.Core)
	tr := fx.Trust(a.Core)
	a.Trust = &tr
	names := jobNames(a)
	l := len(names)
	if names[l-1] != "assertion replay expiry" || names[l-2] != "expired leaf removal" {
		t.Fatalf("tail of jobs = %v", names[l-3:])
	}
	for _, n := range names {
		if n == "signing key rotation" || n == "signing key removal" {
			t.Fatalf("old job %q is back", n)
		}
	}

	ctx := context.Background()
	fx.Leaf(t, a.Core, clk.now(), 2*time.Hour)
	fx.Leaf(t, a.Core, clk.now(), 2*time.Hour)
	if n, err := a.RunJob(ctx, "expired leaf removal"); n != 0 || err != nil {
		t.Fatalf("before expiry: %d, %v", n, err)
	}
	clk.advance(4 * time.Hour)
	if n, err := a.RunJob(ctx, "expired leaf removal"); n != 2 || err != nil {
		t.Fatalf("after expiry: %d, %v; want 2", n, err)
	}
	if n, err := a.RunJob(ctx, "expired leaf removal"); n != 0 || err != nil {
		t.Fatalf("second run: %d, %v", n, err)
	}
}

// TestExpiredLeafKeptWhileNamed: a leaf row 61 minutes past its end stays while
// a message names it, and goes in the tick after message retention deleted that
// message (ADR 0019 spec 2 Plan ruling 4).
func TestExpiredLeafKeptWhileNamed(t *testing.T) {
	a, _, clk := twoCores(t)
	ctx := context.Background()
	fx := trusttest.New(t, time.UnixMilli(startMs))
	fx.Install(t, a.Core)
	tr := fx.Trust(a.Core)
	a.Trust = &tr
	fx.Leaf(t, a.Core, clk.now(), time.Hour)
	var leafID int64
	err := a.Store.Tx(ctx, func(ctx context.Context, tx store.Tx) error {
		rows, err := tx.TrustCertificates(ctx, store.TrustLeaf)
		if err != nil || len(rows) != 1 {
			return err
		}
		leafID = rows[0].ID
		if err := tx.CreateIdentity(ctx, "pat", 1); err != nil {
			return err
		}
		m, err := tx.MaxSeq(ctx)
		if err != nil {
			return err
		}
		_, err = tx.CreateChannel(ctx, store.ChannelCreate{Name: "general", Kind: store.KindOrdinary, Creator: "pat", CreatedSeq: m, CreatedAt: clk.now().UnixMilli()})
		return err
	})
	if err != nil || leafID < 1 {
		t.Fatalf("leaf row %d: %v", leafID, err)
	}
	err = a.Store.Append(ctx, func(ctx context.Context, tx store.Tx) error {
		ch, err := tx.ChannelByName(ctx, "general")
		if err != nil {
			return err
		}
		_, err = tx.AppendMessage(ctx, store.NewMessage{
			ChannelID: ch.ID, Sender: "pat", SenderKind: store.IdentityHuman, CreatedAt: clk.now().UnixMilli(), Content: "hi",
			Seal: func(int64) (string, int64, error) { return "blob", leafID, nil },
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	clk.advance(2*time.Hour + time.Minute) // the leaf ended 61 minutes ago
	if n, err := a.RunJob(ctx, "expired leaf removal"); n != 0 || err != nil {
		t.Fatalf("named leaf: removed %d, %v; want 0", n, err)
	}
	clk.advance(time.Duration(a.Cfg.MessageRetentionHours)*time.Hour + time.Hour)
	if n, err := a.RunJob(ctx, "message retention"); n != 1 || err != nil {
		t.Fatalf("message retention: %d, %v", n, err)
	}
	if n, err := a.RunJob(ctx, "expired leaf removal"); n != 1 || err != nil {
		t.Fatalf("after the message went: removed %d, %v; want 1", n, err)
	}
}
