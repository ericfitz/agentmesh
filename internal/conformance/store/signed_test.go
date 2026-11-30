package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/dbtest"
	ab2store "github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/sqlstore"
)

var errSeal = errors.New("seal failed")

func sealTo(blob string, leaf int64, calls *[]int64) func(int64) (string, int64, error) {
	return func(seq int64) (string, int64, error) {
		*calls = append(*calls, seq)
		return blob, leaf, nil
	}
}

func TestAppendSeal(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, _, _ := openStore(t, e, sqlstore.Options{})
		ch := mustChannel(t, s, "a", ab2store.KindOrdinary, "", nil)
		var calls []int64
		seq := mustAppend(t, s, ab2store.NewMessage{ChannelID: ch.ID, Sender: "pat", SenderKind: ab2store.IdentityHuman, Content: "x",
			Tags: []string{"t"}, Seal: sealTo("blob", 7, &calls)})
		if !reflect.DeepEqual(calls, []int64{seq}) {
			t.Fatalf("seal calls = %v, want exactly [%d]", calls, seq)
		}
		check := func(what string, m ab2store.Message) {
			t.Helper()
			if m.Signed != "blob" || m.LeafID == nil || *m.LeafID != 7 {
				t.Errorf("%s: Signed %q LeafID %v, want blob and 7", what, m.Signed, m.LeafID)
			}
		}
		check("Message", messageGet(t, s, seq))
		mustRead(t, s, func(ctx context.Context, tx ab2store.Tx) error {
			ms, err := tx.MessagesInRange(ctx, ch.ID, seq, seq, nil, ab2store.MessageFilter{}, 10)
			if err != nil || len(ms) != 1 {
				t.Fatalf("MessagesInRange = %v, %v", ms, err)
			}
			check("MessagesInRange", ms[0])
			ms, err = tx.MessagesAfter(ctx, ch.ID, 0, ab2store.MessageFilter{}, 10)
			if err != nil || len(ms) != 1 {
				t.Fatalf("MessagesAfter = %v, %v", ms, err)
			}
			check("MessagesAfter", ms[0])
			ms, err = tx.MessagesBySeqs(ctx, []int64{seq})
			if err != nil || len(ms) != 1 {
				t.Fatalf("MessagesBySeqs = %v, %v", ms, err)
			}
			check("MessagesBySeqs", ms[0])
			ms, err = tx.MessagesBefore(ctx, ch.ID, seq+1, nil, ab2store.MessageFilter{}, 10)
			if err != nil || len(ms) != 1 {
				t.Fatalf("MessagesBefore = %v, %v", ms, err)
			}
			check("MessagesBefore", ms[0])
			return nil
		})
	})
}

func TestAppendWithoutSeal(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, _, _ := openStore(t, e, sqlstore.Options{})
		ch := mustChannel(t, s, "a", ab2store.KindOrdinary, "", nil)
		seq := mustAppend(t, s, ab2store.NewMessage{ChannelID: ch.ID, Sender: "pat", Content: "x"})
		if m := messageGet(t, s, seq); m.Signed != "" || m.LeafID != nil {
			t.Fatalf("Signed %q LeafID %v, want empty and nil", m.Signed, m.LeafID)
		}
	})
}

func TestSealError(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, _, _ := openStore(t, e, sqlstore.Options{})
		ch := mustChannel(t, s, "a", ab2store.KindOrdinary, "", nil)
		var seen int64
		err := s.Append(context.Background(), func(ctx context.Context, tx ab2store.Tx) error {
			_, err := tx.AppendMessage(ctx, ab2store.NewMessage{ChannelID: ch.ID, Sender: "pat", Content: "x", CreatedAt: fixedNow,
				Seal: func(seq int64) (string, int64, error) { seen = seq; return "", 0, errSeal }})
			return err
		})
		if !errors.Is(err, errSeal) {
			t.Fatalf("err = %v, want errSeal", err)
		}
		if seen == 0 {
			t.Fatal("the seal was not called")
		}
		mustRead(t, s, func(ctx context.Context, tx ab2store.Tx) error {
			if _, err := tx.Message(ctx, seen); !errors.Is(err, ab2store.ErrNotFound) {
				t.Errorf("Message(%d) = %v, want ErrNotFound", seen, err)
			}
			return nil
		})
	})
}

func TestSealRollback(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, _, _ := openStore(t, e, sqlstore.Options{})
		ch := mustChannel(t, s, "a", ab2store.KindOrdinary, "", nil)
		var calls []int64
		var seq int64
		errLater := errors.New("later")
		err := s.Append(context.Background(), func(ctx context.Context, tx ab2store.Tx) (err error) {
			seq, err = tx.AppendMessage(ctx, ab2store.NewMessage{ChannelID: ch.ID, Sender: "pat", Content: "x", CreatedAt: fixedNow,
				Seal: sealTo("blob", 7, &calls)})
			if err != nil {
				return err
			}
			return errLater
		})
		if !errors.Is(err, errLater) {
			t.Fatalf("err = %v", err)
		}
		mustRead(t, s, func(ctx context.Context, tx ab2store.Tx) error {
			if _, err := tx.Message(ctx, seq); !errors.Is(err, ab2store.ErrNotFound) {
				t.Errorf("Message(%d) = %v, want ErrNotFound", seq, err)
			}
			if n, err := tx.CountSignedByLeaf(ctx, 7); err != nil || n != 0 {
				t.Errorf("CountSignedByLeaf = %d, %v, want 0", n, err)
			}
			return nil
		})
	})
}

func TestSealInvalid(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, _, _ := openStore(t, e, sqlstore.Options{})
		ch := mustChannel(t, s, "a", ab2store.KindOrdinary, "", nil)
		for name, c := range map[string]struct {
			blob string
			leaf int64
		}{"empty blob": {"", 7}, "zero leaf": {"blob", 0}, "negative leaf": {"blob", -1}} {
			err := s.Append(context.Background(), func(ctx context.Context, tx ab2store.Tx) error {
				_, err := tx.AppendMessage(ctx, ab2store.NewMessage{ChannelID: ch.ID, Sender: "pat", Content: "x", CreatedAt: fixedNow,
					Seal: func(int64) (string, int64, error) { return c.blob, c.leaf, nil }})
				return err
			})
			if !errors.Is(err, ab2store.ErrInvalid) {
				t.Errorf("%s: err = %v, want ErrInvalid", name, err)
			}
		}
	})
}

func TestSizeBytesCountsSigned(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, _, _ := openStore(t, e, sqlstore.Options{})
		ch := mustChannel(t, s, "a", ab2store.KindOrdinary, "", nil)
		var calls []int64
		plain := mustAppend(t, s, ab2store.NewMessage{ChannelID: ch.ID, Sender: "pat", Content: "x"})
		u0 := mustUsage(t, s)
		signed := mustAppend(t, s, ab2store.NewMessage{ChannelID: ch.ID, Sender: "pat", Content: "x", Seal: sealTo(strings.Repeat("a", 1000), 7, &calls)})
		u1 := mustUsage(t, s)
		plainBytes := mustAppend(t, s, ab2store.NewMessage{ChannelID: ch.ID, Sender: "pat", Content: "x"})
		u2 := mustUsage(t, s)
		if e.Name == "postgres" {
			// Postgres Usage is the logical sum of size_bytes; SQLite's counts pages.
			if d1, d2 := u1.Bytes-u0.Bytes, u2.Bytes-u1.Bytes; d1-d2 != 1000 {
				t.Errorf("signed append grew Usage by %d, plain by %d, want a difference of 1000", d1, d2)
			}
		} else {
			mustAppend(t, s, ab2store.NewMessage{ChannelID: ch.ID, Sender: "pat", Content: "x", Seal: sealTo(strings.Repeat("a", 64<<10), 7, &calls)})
			if grew := mustUsage(t, s).Bytes - u2.Bytes; grew < 60<<10 {
				t.Errorf("a 64 KiB blob grew SQLite Usage by %d bytes, want at least %d", grew, 60<<10)
			}
		}
		mustRead(t, s, func(ctx context.Context, tx ab2store.Tx) error {
			got, err := tx.OrdinaryMessagesBefore(ctx, 1<<62, 10)
			if err != nil || len(got) < 3 {
				t.Fatalf("OrdinaryMessagesBefore = %v, %v", got, err)
			}
			by := map[int64]int64{}
			for _, g := range got {
				by[g.Seq] = g.Bytes
			}
			if by[signed]-by[plain] != 1000 || by[plain] != by[plainBytes] {
				t.Errorf("Bytes plain %d signed %d, want a difference of 1000", by[plain], by[signed])
			}
			return nil
		})
	})
}

func TestCountSignedByLeaf(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, _, _ := openStore(t, e, sqlstore.Options{})
		ch := mustChannel(t, s, "a", ab2store.KindOrdinary, "", nil)
		var calls []int64
		var seqs []int64
		for _, leaf := range []int64{7, 7, 7, 8} {
			seqs = append(seqs, mustAppend(t, s, ab2store.NewMessage{ChannelID: ch.ID, Sender: "pat", Content: "x", Seal: sealTo("b", leaf, &calls)}))
		}
		mustTombstone(t, s, seqs[0])
		mustAppend(t, s, ab2store.NewMessage{ChannelID: ch.ID, Sender: "pat", Content: "unsigned"})
		mustRead(t, s, func(ctx context.Context, tx ab2store.Tx) error {
			for leaf, want := range map[int64]int64{7: 3, 8: 1, 99: 0} {
				if n, err := tx.CountSignedByLeaf(ctx, leaf); err != nil || n != want {
					t.Errorf("CountSignedByLeaf(%d) = %d, %v, want %d", leaf, n, err, want)
				}
			}
			return nil
		})
	})
}

func TestExpiredLeafSkipsReferenced(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, _, rawDSN := openStore(t, e, sqlstore.Options{})
		ch := mustChannel(t, s, "a", ab2store.KindOrdinary, "", nil)
		ids := putTrust(t, s, trustLeaf("a", "k1", fixedNow+1), trustLeaf("b", "k1", fixedNow+2))
		var calls []int64
		seq := mustAppend(t, s, ab2store.NewMessage{ChannelID: ch.ID, Sender: "pat", Content: "x", Seal: sealTo("b", ids[0], &calls)})
		expired := func() []int64 {
			var got []int64
			mustRead(t, s, func(ctx context.Context, tx ab2store.Tx) error {
				rows, err := tx.ExpiredLeafCertificates(ctx, fixedNow+100, 10)
				for _, r := range rows {
					got = append(got, r.ID)
				}
				return err
			})
			return got
		}
		if got := expired(); !reflect.DeepEqual(got, []int64{ids[1]}) {
			t.Fatalf("expired = %v, want only the unreferenced %d", got, ids[1])
		}
		mustTx(t, s, func(ctx context.Context, tx ab2store.Tx) error {
			_, err := tx.TombstoneMessage(ctx, seq, fixedNow)
			return err
		})
		if got := expired(); !reflect.DeepEqual(got, []int64{ids[1]}) {
			t.Fatalf("expired with a tombstoned reference = %v, want only %d", got, ids[1])
		}
		execAll(t, rawDB(t, e, rawDSN), fmt.Sprintf("DELETE FROM messages WHERE seq = %d", seq))
		if got := expired(); !reflect.DeepEqual(got, []int64{ids[0], ids[1]}) {
			t.Fatalf("expired after the message is deleted = %v, want %v", got, ids)
		}
	})
}

func TestTrustCertificatesByID(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, _, _ := openStore(t, e, sqlstore.Options{})
		ids := putTrust(t, s, trustIntermediate("a"), trustLeaf("b", "k1", fixedNow+5), trustLeaf("c", "k1", fixedNow+6))
		mustRead(t, s, func(ctx context.Context, tx ab2store.Tx) error {
			got, err := tx.TrustCertificatesByID(ctx, []int64{ids[2], ids[0], 9999})
			if err != nil || len(got) != 2 {
				t.Fatalf("got %+v, %v, want two rows", got, err)
			}
			have := map[int64]string{}
			for _, c := range got {
				have[c.ID] = c.Thumbprint
			}
			if have[ids[0]] != "a" || have[ids[2]] != "c" {
				t.Errorf("rows = %v", have)
			}
			if got, err := tx.TrustCertificatesByID(ctx, nil); err != nil || len(got) != 0 {
				t.Errorf("no ids = %v, %v", got, err)
			}
			return nil
		})
	})
}

// A seal that fails aborts the transaction, so the seq it saw is handed out
// again: the next append gets the same one.
func TestAppendAfterFailedSealReusesSeq(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, _, _ := openStore(t, e, sqlstore.Options{})
		ch := mustChannel(t, s, "a", ab2store.KindOrdinary, "", nil)
		var failed int64
		err := s.Append(context.Background(), func(ctx context.Context, tx ab2store.Tx) error {
			_, err := tx.AppendMessage(ctx, ab2store.NewMessage{ChannelID: ch.ID, Sender: "pat", Content: "x", CreatedAt: fixedNow,
				Seal: func(seq int64) (string, int64, error) { failed = seq; return "", 0, errSeal }})
			return err
		})
		if !errors.Is(err, errSeal) || failed == 0 {
			t.Fatalf("err = %v, failed seq %d", err, failed)
		}
		var got int64
		err = s.Append(context.Background(), func(ctx context.Context, tx ab2store.Tx) (err error) {
			got, err = tx.AppendMessage(ctx, ab2store.NewMessage{ChannelID: ch.ID, Sender: "pat", Content: "y", CreatedAt: fixedNow})
			return err
		})
		if err != nil || got != failed {
			t.Fatalf("append after a failed seal = %d, %v, want seq %d", got, err, failed)
		}
	})
}
