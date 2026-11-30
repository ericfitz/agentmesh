package core

import (
	"context"
	"reflect"
	"testing"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/store"
)

type fakeSigner struct {
	calls  []HumanMessage
	behind int
	err    error
}

func (f *fakeSigner) Sign(_ context.Context, m HumanMessage) (string, int64, error) {
	f.calls = append(f.calls, m)
	if f.err != nil {
		return "", 0, f.err
	}
	return "blob", 7, nil
}
func (f *fakeSigner) Behind() { f.behind++ }

type numTrust struct{ n int64 }

func (n numTrust) Bundle() bus.TrustBundle    { return bus.TrustBundle{TrustNumber: n.n} }
func (n numTrust) Signing() bus.HealthSigning { return bus.HealthSigning{} }

var apiOrigin = bus.Origin{Source: "api", Email: "h@example.com"}

// signingCore is a core with a fake signer, a trust source at held, the stored
// number at stored, a human "hal" and an agent "pat".
func signingCore(t *testing.T, held, stored int64) (*Core, *fakeSigner, store.Channel) {
	t.Helper()
	c, _ := newTestCore(t, nil)
	fs := &fakeSigner{}
	c.signer, c.trust = fs, numTrust{held}
	mustIdentity(t, c, "pat", false)
	mustIdentity(t, c, "hal", false)
	mustTx(t, c, func(ctx context.Context, tx store.Tx) error {
		_, err := tx.BumpTrustNumber(ctx, stored)
		return err
	})
	ch := mustChannel(t, c, store.ChannelCreate{Name: "a", Kind: store.KindOrdinary, Creator: "pat"})
	return c, fs, ch
}

func humanIn(ch store.Channel) AppendInput {
	return AppendInput{ChannelID: ch.ID, Channel: ch.Name, Display: "hal/x-1", Kind: ch.Kind, Sender: "hal", SenderKind: store.IdentityHuman,
		SessionID: "s1", Type: "t", Subject: "sub", Content: "c", Metadata: map[string]string{"k": "v"}, Tags: []string{"a", "b"}, Origin: &apiOrigin}
}

func rowOf(t *testing.T, c *Core, seq int64) store.Message {
	t.Helper()
	var m store.Message
	mustTx(t, c, func(ctx context.Context, tx store.Tx) (err error) { m, err = tx.Message(ctx, seq); return })
	return m
}

func maxSeq(t *testing.T, c *Core) (n int64) {
	mustTx(t, c, func(ctx context.Context, tx store.Tx) (err error) { n, err = tx.MaxSeq(ctx); return })
	return
}

func TestAppendSignsHuman(t *testing.T) {
	c, fs, ch := signingCore(t, 5, 5)
	seq, _, err := appendOne(t, c, humanIn(ch))
	if err != nil || len(fs.calls) != 1 {
		t.Fatalf("Append = %d, %v; calls %d", seq, err, len(fs.calls))
	}
	want := HumanMessage{Seq: seq, ChannelID: ch.ID, Channel: "a", Sender: "hal", Session: "s1", Display: "hal/x-1", TS: startMs,
		Type: "t", Subject: "sub", Content: "c", Metadata: map[string]string{"k": "v"}, Tags: []string{"a", "b"}, Origin: apiOrigin}
	if !reflect.DeepEqual(fs.calls[0], want) {
		t.Errorf("Sign got %+v, want %+v", fs.calls[0], want)
	}
	m := rowOf(t, c, seq)
	if m.Signed != "blob" || m.LeafID == nil || *m.LeafID != 7 || m.CreatedAt != fs.calls[0].TS {
		t.Errorf("row = %+v", m)
	}
}

func TestAppendSignsThreadRoot(t *testing.T) {
	c, fs, ch := signingCore(t, 5, 5)
	liveBridge(t, c, ch)
	root := rawMsg(t, c, ch.ID, nil)
	reply := rawMsg(t, c, ch.ID, &root)
	in := humanIn(ch)
	in.ReplyTo = &reply
	if _, _, err := appendOne(t, c, in); err != nil {
		t.Fatal(err)
	}
	if r := fs.calls[0].ReplyTo; r == nil || *r != root {
		t.Errorf("signed reply_to = %v, want %d", r, root)
	}
}

func TestAppendAgentNotSigned(t *testing.T) {
	c, fs, ch := signingCore(t, 5, 5)
	seq, _, err := appendOne(t, c, AppendInput{ChannelID: ch.ID, Kind: ch.Kind, Sender: "pat", SenderKind: store.IdentityAgent, Content: "x"})
	if err != nil || len(fs.calls) != 0 || rowOf(t, c, seq).Signed != "" {
		t.Fatalf("Append = %v, calls %d, signed %q", err, len(fs.calls), rowOf(t, c, seq).Signed)
	}
}

func TestAppendHumanNeedsOrigin(t *testing.T) {
	c, fs, ch := signingCore(t, 5, 5)
	in := humanIn(ch)
	in.Origin = nil
	before := maxSeq(t, c)
	if _, _, err := appendOne(t, c, in); bus.CodeOf(err) != bus.CodeInternal || len(fs.calls) != 0 || maxSeq(t, c) != before {
		t.Fatalf("Append = %v, calls %d", err, len(fs.calls))
	}
}

func TestAppendOriginShape(t *testing.T) {
	for name, o := range map[string]*bus.Origin{
		"api without email":     {Source: "api"},
		"slack without ts":      {Source: "slack", Email: "h@example.com", SlackUser: "U1"},
		"slack without user":    {Source: "slack", Email: "h@example.com", SlackTS: "1700000000.000001"},
		"api with slack member": {Source: "api", Email: "h@example.com", SlackUser: "U1"},
		"unknown source":        {Source: "other", Email: "h@example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			c, fs, ch := signingCore(t, 5, 5)
			in := humanIn(ch)
			in.Origin = o
			before := maxSeq(t, c)
			if _, _, err := appendOne(t, c, in); bus.CodeOf(err) != bus.CodeInternal || len(fs.calls) != 0 || maxSeq(t, c) != before {
				t.Fatalf("Append = %v", err)
			}
		})
	}
	t.Run("origin on an agent append", func(t *testing.T) {
		c, _, ch := signingCore(t, 5, 5)
		in := AppendInput{ChannelID: ch.ID, Kind: ch.Kind, Sender: "pat", SenderKind: store.IdentityAgent, Content: "x", Origin: &apiOrigin}
		if _, _, err := appendOne(t, c, in); bus.CodeOf(err) != bus.CodeInternal {
			t.Fatalf("Append = %v", err)
		}
	})
	t.Run("slack origin accepted", func(t *testing.T) {
		c, _, ch := signingCore(t, 5, 5)
		in := humanIn(ch)
		in.Origin = &bus.Origin{Source: "slack", Email: "h@example.com", SlackUser: "U1", SlackTS: "1700000000.000001"}
		if _, _, err := appendOne(t, c, in); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAppendBehind(t *testing.T) {
	c, fs, ch := signingCore(t, 4, 5)
	before := maxSeq(t, c)
	_, _, err := appendOne(t, c, humanIn(ch))
	be, _ := err.(*bus.Error)
	if be == nil || be.Code != bus.CodeUnavailable || !be.Retryable || fs.behind != 1 || len(fs.calls) != 0 || maxSeq(t, c) != before {
		t.Fatalf("Append = %v, behind %d, calls %d", err, fs.behind, len(fs.calls))
	}
	if _, _, err := appendOne(t, c, AppendInput{ChannelID: ch.ID, Kind: ch.Kind, Sender: "pat", SenderKind: store.IdentityAgent, Content: "x"}); err != nil {
		t.Fatalf("agent append while behind = %v", err)
	}
}

func TestAppendSignerRefusal(t *testing.T) {
	c, fs, ch := signingCore(t, 5, 5)
	fs.err = &bus.Error{Code: bus.CodeUnavailable, Retryable: true, Message: "no usable leaf"}
	before := maxSeq(t, c)
	_, _, err := appendOne(t, c, humanIn(ch))
	if err != fs.err || maxSeq(t, c) != before {
		t.Fatalf("Append = %v, want the signer's error and no row", err)
	}
}

func TestAppendNoSigner(t *testing.T) {
	c, _ := newTestCore(t, nil)
	mustIdentity(t, c, "hal", false)
	ch := mustChannel(t, c, store.ChannelCreate{Name: "a", Kind: store.KindOrdinary, Creator: "hal"})
	in := humanIn(ch)
	in.Origin = nil
	seq, _, err := appendOne(t, c, in)
	if err != nil {
		t.Fatal(err)
	}
	if m := rowOf(t, c, seq); m.SenderKind != store.IdentityHuman || m.Signed != "" || m.LeafID != nil {
		t.Errorf("row = %+v", m)
	}
	// TrustNumber is not read: a core with no signer must not need a trust source.
	if c.Signer() != nil {
		t.Error("Signer() not nil")
	}
}

func TestAppendMemoryRevisionSigned(t *testing.T) {
	c, fs, _ := signingCore(t, 5, 5)
	mem := mustChannel(t, c, store.ChannelCreate{Name: "mem", Kind: store.KindMemory, Creator: "pat"})
	in := humanIn(mem)
	seq, memID, err := appendOne(t, c, in)
	if err != nil || memID == nil || *memID != seq || len(fs.calls) != 1 || rowOf(t, c, seq).Signed != "blob" {
		t.Fatalf("Append = %d, %v, %v", seq, memID, err)
	}
	mustTx(t, c, func(ctx context.Context, tx store.Tx) error {
		if m, err := tx.LiveMemory(ctx, seq); err != nil || m.Seq != seq {
			t.Errorf("LiveMemory = %+v, %v", m, err)
		}
		return nil
	})
}

func TestAppendSignsTagsAsStored(t *testing.T) {
	c, fs, ch := signingCore(t, 5, 5)
	in := humanIn(ch)
	in.Tags = []string{"b", "a", "b"}
	in.Metadata = map[string]string{}
	seq, _, err := appendOne(t, c, in)
	if err != nil {
		t.Fatal(err)
	}
	if got := fs.calls[0].Tags; !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("signed tags = %v, want [a b]", got)
	}
	if fs.calls[0].Metadata != nil {
		t.Errorf("signed metadata = %v, want nil when empty", fs.calls[0].Metadata)
	}
	if !reflect.DeepEqual(rowOf(t, c, seq).Tags, []string{"a", "b"}) {
		t.Errorf("stored tags = %v", rowOf(t, c, seq).Tags)
	}
	if in.Tags[0] != "b" {
		t.Error("input tags were modified")
	}
}

func TestAppendHumanNeedsChannelName(t *testing.T) {
	c, fs, ch := signingCore(t, 5, 5)
	in := humanIn(ch)
	in.Channel = ""
	before := maxSeq(t, c)
	if _, _, err := appendOne(t, c, in); bus.CodeOf(err) != bus.CodeInternal || len(fs.calls) != 0 || maxSeq(t, c) != before {
		t.Fatalf("Append = %v", err)
	}
}
