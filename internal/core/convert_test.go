package core

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store"
)

// TestToBusMessagesCertificate: a certificate rides on the first message of a
// call for each distinct leaf; every message carries its channel id; a row
// without a blob carries neither signed nor certificate (Plan rulings 5, 6).
func TestToBusMessagesCertificate(t *testing.T) {
	c, _ := newTestCore(t, nil)
	mustIdentity(t, c, "dana", false)
	ch := mustChannel(t, c, store.ChannelCreate{Name: "dev", Kind: store.KindOrdinary, Creator: "dana"})

	leaf := map[string]int64{}
	der := map[string][]byte{"A": []byte("der-of-leaf-A"), "B": []byte("der-of-leaf-B")}
	mustTx(t, c, func(ctx context.Context, tx store.Tx) error {
		for name, d := range der {
			id, err := tx.PutTrustCertificate(ctx, store.TrustCertificate{
				Kind: store.TrustLeaf, Thumbprint: "tp-" + name, DER: d, IssuerKey: "k",
				NotAfter: startMs + 1000, CreatedAt: startMs,
			})
			if err != nil {
				return err
			}
			leaf[name] = id
		}
		return nil
	})
	var seqs []int64
	err := c.Store.Append(context.Background(), func(ctx context.Context, tx store.Tx) error {
		for _, l := range []string{"A", "A", "", "B"} {
			nm := store.NewMessage{ChannelID: ch.ID, Sender: "dana", SenderKind: store.IdentityHuman, CreatedAt: startMs, Content: "x"}
			if l != "" {
				id := leaf[l]
				nm.Seal = func(int64) (string, int64, error) { return "jws-" + l, id, nil }
			}
			seq, err := tx.AppendMessage(ctx, nm)
			if err != nil {
				return err
			}
			seqs = append(seqs, seq)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	mustTx(t, c, func(ctx context.Context, tx store.Tx) error {
		rows, err := tx.MessagesBySeqs(ctx, seqs)
		if err != nil {
			return err
		}
		got, err := c.ToBusMessages(ctx, tx, rows)
		if err != nil {
			return err
		}
		wantCert := []string{base64.StdEncoding.EncodeToString(der["A"]), "", "", base64.StdEncoding.EncodeToString(der["B"])}
		wantSigned := []string{"jws-A", "jws-A", "", "jws-B"}
		for i, m := range got {
			if m.ChannelID != ch.ID {
				t.Errorf("message %d: ChannelID = %d, want %d", i, m.ChannelID, ch.ID)
			}
			if m.Certificate != wantCert[i] || m.Signed != wantSigned[i] {
				t.Errorf("message %d: Signed %q Certificate %q, want %q and %q", i, m.Signed, m.Certificate, wantSigned[i], wantCert[i])
			}
		}
		return nil
	})
}
