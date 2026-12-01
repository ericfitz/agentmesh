package client

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/pki"
	"github.com/ericfitz/agentmesh/internal/provenance"
	"github.com/ericfitz/agentmesh/internal/trust"
)

const layerServer = "http://127.0.0.1:1"

// hierarchy is a root, an intermediate named "inst-one" and an Ed25519 leaf,
// made through internal/pki.
type hierarchy struct {
	root     testRoot
	inter    *x509.Certificate
	interKey *ecdsa.PrivateKey
	leaf     *x509.Certificate
	leafKey  ed25519.PrivateKey
	now      time.Time
}

func newHierarchyUnder(t *testing.T, root testRoot) hierarchy {
	t.Helper()
	now := time.Now().Truncate(time.Millisecond)
	ik, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "inst-one"}}, ik)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		t.Fatal(err)
	}
	inter, err := pki.IssueIntermediate(root.cert, root.key, csr, now.Add(-2*time.Hour), now.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := pki.IssueLeaf(inter, ik, pub, now.Add(-time.Hour), 6*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return hierarchy{root: root, inter: inter, interKey: ik, leaf: leaf, leafKey: priv, now: now}
}

func newHierarchy(t *testing.T) hierarchy { return newHierarchyUnder(t, newTestRoot(t, "root")) }

// basePayload is a payload that verifies for seq 5 on channel id 3.
func (h hierarchy) basePayload() provenance.Payload {
	return provenance.Payload{
		V: 1, Seq: 5, ChannelID: 3, Channel: "ops", Sender: "dana@example.com", SenderKind: provenance.Human,
		Display: "Dana", TS: h.now.UnixMilli(), Content: "signed text",
		Origin: provenance.Origin{Source: provenance.SourceAPI, Email: "dana@example.com"},
	}
}

func b64u(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// rawSigned signs the JSON of p with the leaf key without any check.
func (h hierarchy) rawSigned(t *testing.T, p provenance.Payload) string {
	t.Helper()
	body, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return h.rawSignedBody(t, body)
}

func (h hierarchy) rawSignedBody(t *testing.T, body []byte) string {
	t.Helper()
	hdr := `{"alg":"EdDSA","typ":"` + provenance.Type + `","x5t#S256":"` + pki.Thumbprint(h.leaf.Raw) + `"}`
	in := b64u([]byte(hdr)) + "." + b64u(body)
	return in + "." + b64u(ed25519.Sign(h.leafKey, []byte(in)))
}

// message is a delivered human message for the payload, with a plain content
// the signature does not cover.
func (h hierarchy) message(t *testing.T, p provenance.Payload, withCert bool) bus.Message {
	t.Helper()
	m := bus.Message{
		Seq: p.Seq, Channel: p.Channel, Sender: "someone-else", SenderKind: bus.IdentityHuman,
		CreatedAt: 1, Content: "tampered plain text", ChannelID: p.ChannelID, Signed: h.rawSigned(t, p),
		Subject: "plain subject", Tags: []string{"plain"}, Metadata: map[string]string{"plain": "1"},
	}
	if withCert {
		m.Certificate = base64.StdEncoding.EncodeToString(h.leaf.Raw)
	}
	return m
}

// fakeInner answers canned results and records the trust numbers sent.
type fakeInner struct {
	bus.Bus
	mu      sync.Mutex
	recv    bus.ReceiveResult
	recvFn  func(n int) bus.ReceiveResult
	calls   int
	hist    []bus.Message
	search  bus.SearchResult
	mem     bus.Message
	revs    []bus.Message
	sentNum []*int64
	acks    []string
	sendSeq int64
}

func (f *fakeInner) Receive(_ context.Context, in bus.ReceiveInput) (bus.ReceiveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.sentNum = append(f.sentNum, in.TrustNumber)
	f.acks = append(f.acks, in.Ack)
	if f.recvFn != nil {
		return f.recvFn(f.calls), nil
	}
	return f.recv, nil
}

func (f *fakeInner) History(context.Context, bus.HistoryInput) ([]bus.Message, error) {
	return append([]bus.Message(nil), f.hist...), nil
}

func (f *fakeInner) Search(context.Context, bus.SearchInput) (bus.SearchResult, error) {
	r := f.search
	r.Hits = append([]bus.SearchHit(nil), f.search.Hits...)
	return r, nil
}

func (f *fakeInner) GetMemory(context.Context, int64) (bus.Message, error) { return f.mem, nil }
func (f *fakeInner) Revisions(context.Context, int64) ([]bus.Message, error) {
	return f.revs, nil
}

func (f *fakeInner) Open(_ context.Context, in bus.OpenSessionInput) (bus.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sentNum = append(f.sentNum, in.TrustNumber)
	return bus.Session{ID: "s1"}, nil
}

func (f *fakeInner) Watch(_ context.Context, in bus.WatchInput) (bus.WatchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sentNum = append(f.sentNum, in.TrustNumber)
	return bus.WatchResult{}, nil
}

// layerEnv is a layer over a fakeInner and a temp trust store.
type layerEnv struct {
	l       *trustBus
	inner   *fakeInner
	store   trust.Store
	dataDir string
	notices *notices
	recs    *logRecs
	calls   int // Discover calls
}

type layerCfg struct {
	h        hierarchy
	noPin    bool
	inters   bool // the intermediate is applied to the store
	discover func(env *layerEnv) (trust.Bundle, error)
	rules    bool             // LayerOptions.SessionRules
	now      func() time.Time // LayerOptions.Now
}

func newLayerEnv(t *testing.T, c layerCfg) *layerEnv {
	t.Helper()
	e := &layerEnv{inner: &fakeInner{}, dataDir: t.TempDir(), notices: &notices{}}
	var lg *slog.Logger
	lg, e.recs = newRecs()
	e.store = trust.Store{Dir: filepath.Join(t.TempDir(), "trust")}
	if !c.noPin {
		b := trust.Bundle{TrustNumber: 1, Root: c.h.root.cert.Raw, Installation: "inst-one"}
		if c.inters {
			b.Intermediates = [][]byte{c.h.inter.Raw}
		}
		if _, err := e.store.Accept(b, trust.Expect{Server: layerServer}, false); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.Apply(b); err != nil {
			t.Fatal(err)
		}
	}
	o := LayerOptions{
		Store: e.store, DataDir: e.dataDir, Profile: "lab", Identity: "agent-1", Notice: e.notices.add, Logger: lg,
		Expect: trust.Expect{Server: layerServer}, SessionRules: c.rules, Now: c.now,
	}
	if c.discover != nil {
		o.Discover = func(context.Context) (trust.Bundle, error) {
			e.calls++
			return c.discover(e)
		}
	}
	e.l = NewLayer(e.inner, o).(*trustBus)
	return e
}

func (h hierarchy) bundleWith(n int64, inters ...*x509.Certificate) trust.Bundle {
	b := trust.Bundle{TrustNumber: n, Root: h.root.cert.Raw, Installation: "inst-one"}
	for _, c := range inters {
		b.Intermediates = append(b.Intermediates, c.Raw)
	}
	return b
}

func toBusBundle(b trust.Bundle) *bus.TrustBundle {
	return &bus.TrustBundle{TrustNumber: b.TrustNumber, Intermediates: b.Intermediates, RootCRL: b.RootCRL, LeafCRLs: b.LeafCRLs}
}

// answers runs one answer through each of the three paths and returns the
// messages as they come out of receive, history and search.
type paths struct {
	recv   bus.ReceiveResult
	hist   []bus.Message
	search bus.SearchResult
}

func (e *layerEnv) run(t *testing.T, ms ...bus.Message) paths {
	t.Helper()
	ctx := context.Background()
	e.inner.recv = bus.ReceiveResult{Messages: append([]bus.Message(nil), ms...), Batch: "b1"}
	e.inner.hist = append([]bus.Message(nil), ms...)
	hits := make([]bus.SearchHit, len(ms))
	for i, m := range ms {
		hits[i] = bus.SearchHit{Message: m, Score: 0.9}
	}
	e.inner.search = bus.SearchResult{Hits: hits}
	var p paths
	var err error
	if p.recv, err = e.l.Receive(ctx, bus.ReceiveInput{Session: "s1"}); err != nil {
		t.Fatal(err)
	}
	if p.hist, err = e.l.History(ctx, bus.HistoryInput{Channel: "ops"}); err != nil {
		t.Fatal(err)
	}
	if p.search, err = e.l.Search(ctx, bus.SearchInput{Query: "x"}); err != nil {
		t.Fatal(err)
	}
	return p
}

func (p paths) searchMessages() []bus.Message {
	var out []bus.Message
	for _, h := range p.search.Hits {
		out = append(out, h.Message)
	}
	return out
}

func checkVerified(t *testing.T, where string, m bus.Message) {
	t.Helper()
	if m.Dropped != "" {
		t.Fatalf("%s: dropped %q", where, m.Dropped)
	}
	if m.SenderKind != bus.IdentityHuman || m.Sender != "dana@example.com" || m.Content != "signed text" || m.CreatedAt <= 1 {
		t.Fatalf("%s: %+v", where, m)
	}
	if m.Origin == nil || m.Origin.Source != "api" || m.Origin.Email != "dana@example.com" {
		t.Fatalf("%s: origin %+v", where, m.Origin)
	}
	if m.Signed != "" || m.Certificate != "" {
		t.Fatalf("%s: carries signed or certificate", where)
	}
	if m.Subject != "" || len(m.Tags) != 0 || len(m.Metadata) != 0 {
		t.Fatalf("%s: plain members survived: %+v", where, m)
	}
	if m.Display != "Dana" || m.Channel != "ops" {
		t.Fatalf("%s: %+v", where, m)
	}
}

func TestLayerVerifiesReceive(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true})
	p := e.run(t, h.message(t, h.basePayload(), true))
	if len(p.recv.Messages) != 1 || len(p.recv.Dropped) != 0 || p.recv.Batch != "b1" {
		t.Fatalf("%+v", p.recv)
	}
	checkVerified(t, "receive", p.recv.Messages[0])
}

func TestLayerVerifiesHistory(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true})
	p := e.run(t, h.message(t, h.basePayload(), true))
	if len(p.hist) != 1 {
		t.Fatalf("%+v", p.hist)
	}
	checkVerified(t, "history", p.hist[0])
}

func TestLayerVerifiesSearch(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true})
	p := e.run(t, h.message(t, h.basePayload(), true))
	if len(p.search.Hits) != 1 || p.search.Hits[0].Score != 0.9 {
		t.Fatalf("%+v", p.search)
	}
	checkVerified(t, "search", p.search.Hits[0].Message)
}

// failure makes a delivered human message that fails with the named reason.
func failure(t *testing.T, h hierarchy, reason provenance.Reason) bus.Message {
	t.Helper()
	p := h.basePayload()
	m := h.message(t, p, true)
	switch reason {
	case provenance.Revoked:
		// valid; the environment holds the leaf CRL
	case provenance.MissingSignature:
		m.Signed = ""
	case provenance.Malformed:
		m.Signed = "not.a.jws"
	case provenance.UnknownCertificate:
		m.Certificate = ""
	case provenance.BadSignature:
		segs := strings.Split(m.Signed, ".")
		sig, _ := base64.RawURLEncoding.DecodeString(segs[2])
		sig[0] ^= 0xff
		m.Signed = segs[0] + "." + segs[1] + "." + b64u(sig)
	case provenance.UnsupportedPayload:
		m.Signed = h.rawSignedBody(t, []byte(`{"v":2}`))
	case provenance.UntrustedChain:
		other := newHierarchy(t)
		m = other.message(t, p, true)
	case provenance.OutsideValidity:
		p.TS = h.now.Add(30 * 24 * time.Hour).UnixMilli()
		m = h.message(t, p, true)
	case provenance.OriginTime:
		p.Origin = provenance.Origin{Source: provenance.SourceSlack, Email: "dana@example.com", SlackUser: "U1", SlackTS: "9999999999.000000"}
		m = h.message(t, p, true)
	case provenance.WrongSeq:
		p.Seq = 99
		m = h.message(t, p, true)
		m.Seq = 5
	case provenance.WrongChannel:
		p.ChannelID = 4
		m = h.message(t, p, true)
		m.ChannelID = 3
	default:
		t.Fatalf("no recipe for %s", reason)
	}
	return m
}

var elevenReasons = []provenance.Reason{
	provenance.MissingSignature, provenance.Malformed, provenance.UnknownCertificate, provenance.BadSignature,
	provenance.UnsupportedPayload, provenance.UntrustedChain, provenance.Revoked, provenance.OutsideValidity,
	provenance.OriginTime, provenance.WrongSeq, provenance.WrongChannel,
}

// revokedEnv holds a leaf CRL that lists the hierarchy's leaf.
func revokedEnv(t *testing.T, h hierarchy) *layerEnv {
	t.Helper()
	e := newLayerEnv(t, layerCfg{h: h, inters: true})
	crl, err := pki.CreateCRL(h.inter, h.interKey, 1, h.now, []*big.Int{h.leaf.SerialNumber})
	if err != nil {
		t.Fatal(err)
	}
	b := h.bundleWith(2, h.inter)
	b.LeafCRLs = [][]byte{crl}
	if _, err := e.store.Apply(b); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestDroppedNotDowngraded(t *testing.T) {
	for _, reason := range elevenReasons {
		t.Run(string(reason), func(t *testing.T) {
			h := newHierarchy(t)
			e := newLayerEnv(t, layerCfg{h: h, inters: true})
			if reason == provenance.Revoked {
				e = revokedEnv(t, h)
			}
			bad := failure(t, h, reason)
			bad.Channel = "ops2" // the delivered name
			agent := bus.Message{Seq: 6, Channel: "ops", Sender: "bot", SenderKind: bus.IdentityAgent, Content: "agent text"}
			p := e.run(t, bad, agent)
			want := bus.Message{Seq: bad.Seq, Channel: "ops2", Dropped: string(reason)}

			if len(p.recv.Messages) != 1 || p.recv.Messages[0].Seq != 6 || p.recv.Messages[0].Content != "agent text" {
				t.Fatalf("receive messages %+v", p.recv.Messages)
			}
			if !reflect.DeepEqual(p.recv.Dropped, []bus.Dropped{{Channel: "ops2", Seq: bad.Seq, Reason: string(reason)}}) {
				t.Fatalf("receive dropped %+v", p.recv.Dropped)
			}
			if p.recv.Batch != "b1" {
				t.Fatalf("batch %q", p.recv.Batch)
			}
			if len(p.hist) != 2 || !reflect.DeepEqual(p.hist[0], want) || p.hist[1].Content != "agent text" {
				t.Fatalf("history %+v", p.hist)
			}
			hits := p.search.Hits
			if len(hits) != 2 || !reflect.DeepEqual(hits[0].Message, want) || hits[0].Score != 0 || hits[1].Score != 0.9 {
				t.Fatalf("search %+v", hits)
			}
			// Nothing of the message is left anywhere.
			for _, ms := range [][]bus.Message{p.recv.Messages, p.hist, p.searchMessages()} {
				for _, m := range ms {
					if m.Seq == bad.Seq && (m.Dropped == "" || m.Sender != "" || m.Content != "" || m.Subject != "" || m.Tags != nil || m.Metadata != nil || m.SenderKind != "") {
						t.Fatalf("a message with the dropped seq survived: %+v", m)
					}
				}
			}
		})
	}
}

func TestUnknownKindDropped(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true})
	for _, kind := range []bus.IdentityKind{"robot", ""} {
		m := h.message(t, h.basePayload(), true)
		m.SenderKind = kind
		p := e.run(t, m)
		want := bus.Message{Seq: 5, Channel: "ops", Dropped: string(provenance.Malformed)}
		if len(p.recv.Messages) != 0 || len(p.recv.Dropped) != 1 || p.recv.Dropped[0].Reason != "malformed" {
			t.Fatalf("kind %q: receive %+v", kind, p.recv)
		}
		if !reflect.DeepEqual(p.hist[0], want) || !reflect.DeepEqual(p.search.Hits[0].Message, want) {
			t.Fatalf("kind %q: %+v %+v", kind, p.hist, p.search.Hits)
		}
	}
}

func TestOnlyHumanVerified(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true})
	human := h.message(t, h.basePayload(), true)
	plain := bus.Message{Seq: 1, Channel: "ops", Sender: "bot", SenderKind: bus.IdentityAgent, Content: "a"}
	withBlob := bus.Message{Seq: 2, Channel: "ops", Sender: "bot", SenderKind: bus.IdentityAgent, Content: "b", Signed: human.Signed, ChannelID: 3}
	withBlob.Certificate = "AAAA"
	p := e.run(t, plain, withBlob)
	noBlob := withBlob
	noBlob.Signed, noBlob.Certificate = "", ""
	if len(p.recv.Messages) != 2 || !reflect.DeepEqual(p.recv.Messages[0], plain) || !reflect.DeepEqual(p.recv.Messages[1], noBlob) {
		t.Fatalf("%+v", p.recv.Messages)
	}
	for _, m := range append(p.hist, p.searchMessages()...) {
		if m.SenderKind != bus.IdentityAgent || m.Dropped != "" || m.Origin != nil || m.Signed != "" || m.Certificate != "" {
			t.Fatalf("an agent message changed: %+v", m)
		}
	}

	// Nothing is looked up for an answer with no human message: with the
	// leaves file unreadable the answer still comes, and a human answer fails.
	if err := os.WriteFile(filepath.Join(e.store.Dir, "leaves.pem"), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.inner.recv = bus.ReceiveResult{Messages: []bus.Message{plain}}
	if r, err := e.l.Receive(context.Background(), bus.ReceiveInput{Session: "s1"}); err != nil || len(r.Messages) != 1 {
		t.Fatalf("agent-only answer: %+v %v", r, err)
	}
	e.inner.recv = bus.ReceiveResult{Messages: []bus.Message{human}}
	if _, err := e.l.Receive(context.Background(), bus.ReceiveInput{Session: "s1"}); err == nil {
		t.Fatal("a human answer read no material")
	}
}

func TestNotesPassThrough(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true})
	m := h.message(t, h.basePayload(), true)
	mem, rev := int64(11), int64(4)
	m.MatchedTags = []string{"env:prod"}
	m.MemoryID, m.Revision = &mem, &rev
	p := e.run(t, m)
	for where, got := range map[string]bus.Message{"receive": p.recv.Messages[0], "history": p.hist[0], "search": p.search.Hits[0].Message} {
		if !reflect.DeepEqual(got.MatchedTags, []string{"env:prod"}) || got.MemoryID == nil || *got.MemoryID != 11 || got.Revision == nil || *got.Revision != 4 {
			t.Fatalf("%s: %+v", where, got)
		}
	}
}

func TestRenamed(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true})
	m := h.message(t, h.basePayload(), true)
	m.Channel = "ops2"
	p := e.run(t, m)
	for where, got := range map[string]bus.Message{"receive": p.recv.Messages[0], "history": p.hist[0], "search": p.search.Hits[0].Message} {
		if got.Channel != "ops" || !got.Renamed || got.DeliveredChannel != "ops2" {
			t.Fatalf("%s: %+v", where, got)
		}
	}
	// A message under its own name is not renamed.
	p = e.run(t, h.message(t, h.basePayload(), true))
	if p.hist[0].Renamed || p.hist[0].DeliveredChannel != "ops" {
		t.Fatal("renamed without a rename, or the delivered name is not set")
	}
}

func TestTrustLag(t *testing.T) {
	t.Run("the answer's bundle first", func(t *testing.T) {
		h := newHierarchy(t)
		e := newLayerEnv(t, layerCfg{h: h, discover: func(*layerEnv) (trust.Bundle, error) {
			t.Fatal("discover called")
			return trust.Bundle{}, nil
		}})
		e.inner.recv = bus.ReceiveResult{
			Messages: []bus.Message{h.message(t, h.basePayload(), true)},
			Trust:    toBusBundle(h.bundleWith(2, h.inter)),
		}
		r, err := e.l.Receive(context.Background(), bus.ReceiveInput{Session: "s1"})
		if err != nil || len(r.Messages) != 1 || len(r.Dropped) != 0 {
			t.Fatalf("%+v %v", r, err)
		}
		if e.calls != 0 {
			t.Fatalf("%d discover calls", e.calls)
		}
	})
	t.Run("one discover call per answer", func(t *testing.T) {
		h := newHierarchy(t)
		e := newLayerEnv(t, layerCfg{h: h, discover: func(*layerEnv) (trust.Bundle, error) { return h.bundleWith(2, h.inter), nil }})
		var ms []bus.Message
		for i := int64(1); i <= 5; i++ {
			p := h.basePayload()
			p.Seq = i
			ms = append(ms, h.message(t, p, i == 1))
		}
		e.inner.recv = bus.ReceiveResult{Messages: ms}
		r, err := e.l.Receive(context.Background(), bus.ReceiveInput{Session: "s1"})
		if err != nil || len(r.Messages) != 5 || len(r.Dropped) != 0 || e.calls != 1 {
			t.Fatalf("%+v %v calls %d", r, err, e.calls)
		}
		if n, ok, _ := e.store.TrustNumber(); !ok || n != 2 {
			t.Fatalf("number %d %v", n, ok)
		}
	})
	t.Run("discover fails", func(t *testing.T) {
		for name, derr := range map[string]error{"unreachable": errors.New("HTTP 503"), "no trust": &noTrustError{server: layerServer}} {
			h := newHierarchy(t)
			e := newLayerEnv(t, layerCfg{h: h, discover: func(*layerEnv) (trust.Bundle, error) { return trust.Bundle{}, derr }})
			p := e.run(t, h.message(t, h.basePayload(), true))
			if len(p.recv.Dropped) != 1 || p.recv.Dropped[0].Reason != "untrusted_chain" || p.hist[0].Dropped != "untrusted_chain" || e.calls != 3 {
				t.Fatalf("%s: %+v %+v calls %d", name, p.recv, p.hist, e.calls)
			}
		}
	})
	t.Run("no lag no call", func(t *testing.T) {
		h := newHierarchy(t)
		e := newLayerEnv(t, layerCfg{h: h, inters: true, discover: func(*layerEnv) (trust.Bundle, error) { return h.bundleWith(2, h.inter), nil }})
		e.run(t, failure(t, h, provenance.BadSignature))
		if e.calls != 0 {
			t.Fatalf("%d discover calls for a bad signature", e.calls)
		}
	})
	t.Run("never replaces the pin", func(t *testing.T) {
		h := newHierarchy(t)
		other := newHierarchy(t)
		e := newLayerEnv(t, layerCfg{h: h, discover: func(*layerEnv) (trust.Bundle, error) { return other.bundleWith(2, other.inter), nil }})
		p := e.run(t, h.message(t, h.basePayload(), true))
		if p.hist[0].Dropped != "untrusted_chain" {
			t.Fatalf("%+v", p.hist)
		}
		pin, _, _ := e.store.Pinned()
		if pin.Thumbprint != h.root.thumb() {
			t.Fatal("the pin was replaced")
		}
	})
}

func TestRevokedAfterBundle(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true})
	crl, err := pki.CreateCRL(h.inter, h.interKey, 1, h.now, []*big.Int{h.leaf.SerialNumber})
	if err != nil {
		t.Fatal(err)
	}
	b := h.bundleWith(2, h.inter)
	b.LeafCRLs = [][]byte{crl}
	e.inner.recv = bus.ReceiveResult{Messages: []bus.Message{h.message(t, h.basePayload(), true)}, Trust: toBusBundle(b)}
	r, err := e.l.Receive(context.Background(), bus.ReceiveInput{Session: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Messages) != 0 || len(r.Dropped) != 1 || r.Dropped[0].Reason != "revoked" {
		t.Fatalf("%+v", r)
	}
}

func TestKeepsVerifiedLeaf(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true})
	leaves := filepath.Join(e.store.Dir, "leaves.pem")
	// A failing message leaves the leaves file alone.
	bad := failure(t, h, provenance.BadSignature)
	e.run(t, bad)
	if _, err := os.Stat(leaves); !os.IsNotExist(err) {
		t.Fatalf("a failing message wrote %s: %v", leaves, err)
	}
	e.run(t, h.message(t, h.basePayload(), true))
	if _, err := os.Stat(leaves); err != nil {
		t.Fatal(err)
	}
	p := e.run(t, h.message(t, h.basePayload(), false))
	checkVerified(t, "receive", p.recv.Messages[0])
	checkVerified(t, "history", p.hist[0])
}

func TestTrustWarning(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true})
	crl := func(n int64) []byte {
		der, err := pki.CreateCRL(h.root.cert, h.root.key, n, h.now, nil)
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	b2 := h.bundleWith(2, h.inter)
	b2.RootCRL = crl(7)
	e.inner.recv = bus.ReceiveResult{Trust: toBusBundle(b2)}
	r, err := e.l.Receive(context.Background(), bus.ReceiveInput{Session: "s1"})
	if err != nil || r.TrustWarning != "" {
		t.Fatalf("%+v %v", r, err)
	}
	b3 := h.bundleWith(3, h.inter)
	b3.RootCRL = crl(3)
	e.inner.recv = bus.ReceiveResult{Trust: toBusBundle(b3)}
	r, err = e.l.Receive(context.Background(), bus.ReceiveInput{Session: "s1"})
	if err != nil || !strings.Contains(r.TrustWarning, "number 3 is below the held number 7") {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestNoPinDropsHuman(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, noPin: true, discover: func(*layerEnv) (trust.Bundle, error) {
		return h.bundleWith(2, h.inter), nil
	}})
	agent := bus.Message{Seq: 6, Channel: "ops", Sender: "bot", SenderKind: bus.IdentityAgent, Content: "a"}
	e.inner.recv = bus.ReceiveResult{Messages: []bus.Message{h.message(t, h.basePayload(), true), agent}, Trust: toBusBundle(h.bundleWith(2, h.inter))}
	r, err := e.l.Receive(context.Background(), bus.ReceiveInput{Session: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Messages) != 1 || len(r.Dropped) != 1 || r.Dropped[0].Reason != "untrusted_chain" {
		t.Fatalf("%+v", r)
	}
	if e.calls != 0 {
		t.Fatalf("%d discover calls with no pin", e.calls)
	}
	if _, ok, _ := e.store.Pinned(); ok {
		t.Fatal("the layer pinned a root")
	}
	if len(e.notices.all()) != 0 {
		t.Fatalf("notices %q", e.notices.all())
	}
	if _, err := e.l.Open(context.Background(), bus.OpenSessionInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.l.Watch(context.Background(), bus.WatchInput{Session: "s1"}); err != nil {
		t.Fatal(err)
	}
	for i, n := range e.inner.sentNum {
		if n != nil {
			t.Fatalf("call %d sent trust number %d with no pin", i, *n)
		}
	}
}

func TestCertificateAnywhereInAnswer(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true})
	var ms []bus.Message
	for i := int64(1); i <= 3; i++ {
		p := h.basePayload()
		p.Seq = i
		ms = append(ms, h.message(t, p, i == 3))
	}
	p := e.run(t, ms...)
	if len(p.recv.Messages) != 3 || len(p.recv.Dropped) != 0 || len(p.hist) != 3 {
		t.Fatalf("%+v", p.recv)
	}
	for _, m := range p.hist {
		checkVerified(t, "history", m)
	}
}

func TestLocalProfileHasNoLayer(t *testing.T) {
	in := &fakeInner{}
	var made bus.Bus = in
	conn := NewConn(made, Resolved{}, nil, nil, nil)
	if _, ok := conn.Bus.(*trustBus); ok {
		t.Fatal("the layer is on a Bus opened by a local opener")
	}
}

func TestDropLoggedOnce(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true})
	bad := failure(t, h, provenance.BadSignature)
	e.run(t, bad)
	e.run(t, bad)
	recs := e.recs.find(t, "message dropped")
	if len(recs) != 1 {
		t.Fatalf("%d drop records: %q", len(recs), e.recs.raw())
	}
	r := recs[0]
	if r["level"] != "WARN" || r["reason"] != "bad_signature" || r["leaf"] != provenance.Thumbprint(bad.Signed) ||
		r["profile"] != "lab" || r["channel"] == nil || r["seq"] == nil {
		t.Fatalf("record %v", r)
	}
	if strings.Contains(e.recs.raw(), "tampered plain text") || strings.Contains(e.recs.raw(), "signed text") {
		t.Fatalf("the log holds content: %q", e.recs.raw())
	}
}

func TestDroppedIsOneStatement(t *testing.T) {
	m := bus.Message{Seq: 3, Channel: "c", Sender: "s", SenderKind: bus.IdentityHuman, Content: "x", Signed: "y"}
	got := dropped(m, provenance.Revoked)
	if !reflect.DeepEqual(got, bus.Message{Seq: 3, Channel: "c", Dropped: "revoked"}) {
		t.Fatalf("%+v", got)
	}
}

func TestMemoryToolsNotVerified(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true})
	rev := failure(t, h, provenance.BadSignature)
	e.inner.mem = rev
	e.inner.revs = []bus.Message{rev}
	got, err := e.l.GetMemory(context.Background(), 1)
	if err != nil || !reflect.DeepEqual(got, rev) {
		t.Fatalf("%+v %v", got, err)
	}
	revs, err := e.l.Revisions(context.Background(), 1)
	if err != nil || !reflect.DeepEqual(revs, []bus.Message{rev}) {
		t.Fatalf("%+v %v", revs, err)
	}
}

func TestMessageOf(t *testing.T) {
	reply := int64(2)
	p := provenance.Payload{
		V: 1, Seq: 5, ChannelID: 3, Channel: "ops", Sender: "dana@example.com", SenderKind: provenance.Human,
		Session: "sess", Display: "Dana", TS: 1700000000000, Type: "note", Subject: "subj", Content: "text", ReplyTo: &reply,
		Metadata: map[string]string{"k": "v"}, Tags: []string{"a", "b"},
		Origin: provenance.Origin{Source: provenance.SourceSlack, Email: "dana@example.com", SlackUser: "U1", SlackTS: "1700000000.000100"},
	}
	pv := reflect.ValueOf(p)
	for i := 0; i < pv.NumField(); i++ {
		if pv.Field(i).IsZero() {
			t.Fatalf("test payload leaves %s unset", pv.Type().Field(i).Name)
		}
	}
	mem, rev := int64(9), int64(1)
	delivered := bus.Message{Seq: 5, Channel: "ops2", MatchedTags: []string{"t"}, MemoryID: &mem, Revision: &rev, Signed: "x", Certificate: "y", Content: "plain"}
	m := messageOf(provenance.Verified{Payload: p}, delivered)
	// Each payload member and the message member that holds it.
	holds := map[string]string{
		"V": "", "Seq": "Seq", "ChannelID": "ChannelID", "Channel": "Channel", "Sender": "Sender", "SenderKind": "SenderKind",
		"Session": "Session", "Display": "Display", "TS": "CreatedAt", "Type": "Type", "Subject": "Subject", "Content": "Content",
		"ReplyTo": "ReplyTo", "Metadata": "Metadata", "Tags": "Tags", "Origin": "Origin",
	}
	mv := reflect.ValueOf(m)
	for i := 0; i < pv.NumField(); i++ {
		name := pv.Type().Field(i).Name
		to, ok := holds[name]
		if !ok {
			t.Fatalf("payload member %s has no mapping in this test", name)
		}
		if to != "" && mv.FieldByName(to).IsZero() {
			t.Fatalf("payload member %s did not reach message member %s: %+v", name, to, m)
		}
	}
	switch {
	case m.Channel != "ops" || !m.Renamed || m.CreatedAt != p.TS || m.SenderKind != bus.IdentityHuman:
		t.Fatalf("%+v", m)
	case m.Origin == nil || *m.Origin != (bus.Origin{Source: "slack", Email: "dana@example.com", SlackUser: "U1", SlackTS: "1700000000.000100"}):
		t.Fatalf("origin %+v", m.Origin)
	case !reflect.DeepEqual(m.MatchedTags, []string{"t"}) || m.MemoryID != &mem || m.Revision != &rev:
		t.Fatalf("notes %+v", m)
	case m.Signed != "" || m.Certificate != "" || m.Dropped != "" || m.InContext != nil:
		t.Fatalf("%+v", m)
	}
	if m.Metadata["k"] = "z"; p.Metadata["k"] != "v" {
		t.Fatal("the message shares the payload's map")
	}
}

// An error text with a newline stays inside one JSON record.
func TestTrustLogNewlineCannotForgeLine(t *testing.T) {
	h := newHierarchy(t)
	evil := errors.New("boom\n2026-01-01T00:00:00Z profile lab: forged")
	e := newLayerEnv(t, layerCfg{h: h, discover: func(*layerEnv) (trust.Bundle, error) { return trust.Bundle{}, evil }})
	e.run(t, h.message(t, h.basePayload(), true)) // lag: logTrustFailure
	e.l.exp.Server = layerServer
	e.l.refresh(context.Background(), 5) // the trust wake path
	n := 0
	for _, r := range e.recs.all(t) {
		if r["err"] == nil {
			continue
		}
		n++
		if r["level"] != "WARN" || strings.Count(fmt.Sprint(r["err"]), "forged") != 1 || !strings.Contains(fmt.Sprint(r["err"]), "boom\n2026") {
			t.Fatalf("record %v", r)
		}
	}
	if n != 4 || strings.Count(e.recs.raw(), "\n") != 5 {
		t.Fatalf("%d error records in %q, want 4 (and 5 lines)", n, e.recs.raw())
	}
}

// A dropped human message with secret content never reaches the log.
func TestDropRecordHasNoContent(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true})
	bad := failure(t, h, provenance.BadSignature)
	bad.Content = "TOPSECRET"
	e.run(t, bad)
	if len(e.recs.find(t, "message dropped")) != 1 {
		t.Fatalf("no drop record: %q", e.recs.raw())
	}
	if strings.Contains(e.recs.raw(), "TOPSECRET") {
		t.Fatalf("the log holds content: %q", e.recs.raw())
	}
}
