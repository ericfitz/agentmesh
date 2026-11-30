package bus

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	ab2bus "github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/core"
	"github.com/ericfitz/agentmesh/internal/dbtest"
	ab2store "github.com/ericfitz/agentmesh/internal/store"
)

// TestCertificateSurvivesTheCut: a history page (newest first) and a search
// page, each cut by size to two of three messages under one leaf, carry that
// leaf's certificate exactly once (Plan ruling 5). The cut keeps a prefix of
// the converted list and the certificate rides on its first message, so it
// is never cut away while a message of its leaf stays.
func TestCertificateSurvivesTheCut(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		cfg := core.Defaults()
		cfg.ResultDefaultKiB = 2
		h := newHarness(t, e, harnessOptions{cfg: &cfg})
		ctx := context.Background()
		ch := h.channel("dev", ab2store.KindOrdinary, "pat", nil)

		der := []byte(strings.Repeat("d", 90))
		var leaf int64
		if err := h.raw.Tx(ctx, func(ctx context.Context, tx ab2store.Tx) error {
			var err error
			leaf, err = tx.PutTrustCertificate(ctx, ab2store.TrustCertificate{
				Kind: ab2store.TrustLeaf, Thumbprint: "tp", DER: der, IssuerKey: "k", NotAfter: fixedNowMs + 1000, CreatedAt: fixedNowMs,
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		err := h.raw.Append(ctx, func(ctx context.Context, tx ab2store.Tx) error {
			for range 3 {
				if _, err := tx.AppendMessage(ctx, ab2store.NewMessage{
					ChannelID: ch.ID, Sender: "pat", SenderKind: ab2store.IdentityHuman, CreatedAt: fixedNowMs,
					Content: "rate " + strings.Repeat("x", 500),
					Seal:    func(int64) (string, int64, error) { return strings.Repeat("j", 250), leaf, nil },
				}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		want := base64.StdEncoding.EncodeToString(der)
		count := func(ms []ab2bus.Message) (n int) {
			for _, m := range ms {
				if m.Certificate != "" {
					if m.Certificate != want {
						t.Errorf("seq %d certificate = %q, want %q", m.Seq, m.Certificate, want)
					}
					n++
				}
				if m.ChannelID != ch.ID || m.Signed == "" {
					t.Errorf("seq %d: channel id %d (want %d), signed %q", m.Seq, m.ChannelID, ch.ID, m.Signed)
				}
			}
			return n
		}

		h.ensureIdentity("pat")
		b := newUnlayeredBus(h, "pat") // the rows carry blobs the layer would drop
		hist, err := b.History(ctx, ab2bus.HistoryInput{Channel: "dev", Before: sendInt64p(4)})
		if err != nil || len(hist) != 2 {
			t.Fatalf("history = %v, %v; want two of three", historySeqs(hist), err)
		}
		if n := count(hist); n != 1 {
			t.Errorf("history page carries %d certificates, want 1", n)
		}
		res, err := b.Search(ctx, ab2bus.SearchInput{Query: "rate"})
		if err != nil || len(res.Hits) != 2 {
			t.Fatalf("search = %v, %v; want two of three", hitSeqs(res), err)
		}
		ms := make([]ab2bus.Message, len(res.Hits))
		for i, hit := range res.Hits {
			ms[i] = hit.Message
		}
		if n := count(ms); n != 1 {
			t.Errorf("search page carries %d certificates, want 1", n)
		}

		// Receive (Task 6 review): the batch cut by size keeps the certificate
		// of the leaf too, once.
		if err := b.Subscribe(ctx, ab2bus.SubscribeInput{Channel: "dev", From: "oldest"}); err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		sess, err := b.Open(ctx, ab2bus.OpenSessionInput{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		rec, err := b.Receive(ctx, ab2bus.ReceiveInput{Session: sess.ID})
		if err != nil || len(rec.Messages) == 0 || len(rec.Messages) >= 3 {
			t.Fatalf("receive = %v, %v; want fewer than three of three", recvSeqs(rec), err)
		}
		if n := count(rec.Messages); n != 1 {
			t.Errorf("receive batch carries %d certificates, want 1", n)
		}
	})
}
