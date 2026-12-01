package trust

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/pki"
	"github.com/ericfitz/agentmesh/internal/provenance"
)

func newLeaf(t testing.TB, in testInter) *x509.Certificate {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c, err := pki.IssueLeaf(in.cert, in.key, pub, time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestMaterial(t *testing.T) {
	s := newStore(t)
	m, pinnedOK, err := s.Material()
	if err != nil || pinnedOK || m.Leaves != nil || m.Pin.Root != nil {
		t.Fatalf("no pin: %+v %v %v", m, pinnedOK, err)
	}
	c := newCA(t, "root")
	in := c.validInter(t, "inst")
	s = pinned(t, c, "inst")
	if _, err := s.Apply(Bundle{TrustNumber: 2, Intermediates: [][]byte{in.cert.Raw}, RootCRL: c.rootCRL(t, 1)}); err != nil {
		t.Fatal(err)
	}
	leaf := newLeaf(t, in)
	if err := s.KeepLeaf(leaf); err != nil {
		t.Fatal(err)
	}
	m, ok, err := s.Material()
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if m.Pin.Installation != "inst" || m.Pin.Thumbprint != pki.Thumbprint(c.root.Raw) {
		t.Fatalf("pin %+v", m.Pin)
	}
	if len(m.Intermediates) != 1 || !m.Intermediates[0].Equal(in.cert) {
		t.Fatalf("intermediates %v", m.Intermediates)
	}
	want, err := s.Revocations()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(m.Revoked, want) {
		t.Fatalf("revoked %+v want %+v", m.Revoked, want)
	}
	if got := m.Leaf(pki.Thumbprint(leaf.Raw)); got == nil || !got.Equal(leaf) {
		t.Fatalf("leaves %v", m.Leaves)
	}
	if m.Leaf("nope") != nil {
		t.Fatal("unknown thumbprint found")
	}
}

func TestKeepLeaf(t *testing.T) {
	c := newCA(t, "root")
	in := c.validInter(t, "inst")
	s := pinned(t, c, "inst")
	a, b := newLeaf(t, in), newLeaf(t, in)
	if err := s.KeepLeaf(a); err != nil {
		t.Fatal(err)
	}
	path := s.path(leavesFile)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if err := s.KeepLeaf(a); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.ModTime().After(old.Add(time.Second)) {
		t.Fatalf("file rewritten: %v", fi.ModTime())
	}
	if err := s.KeepLeaf(b); err != nil {
		t.Fatal(err)
	}
	m, _, err := s.Material()
	if err != nil || len(m.Leaves) != 2 || m.Leaf(pki.Thumbprint(a.Raw)) == nil || m.Leaf(pki.Thumbprint(b.Raw)) == nil {
		t.Fatalf("leaves %v %v", m.Leaves, err)
	}
}

func TestKeepLeafNoPin(t *testing.T) {
	c := newCA(t, "root")
	leaf := newLeaf(t, c.validInter(t, "inst"))
	for name, s := range map[string]Store{"no directory": newStore(t), "empty directory": {Dir: t.TempDir()}} {
		if err := s.KeepLeaf(leaf); err == nil {
			t.Fatalf("%s: no error", name)
		}
		if _, err := os.Stat(s.path(leavesFile)); err == nil {
			t.Fatalf("%s: leaves.pem written", name)
		}
	}
}

func TestNewRootDiscardsLeaves(t *testing.T) {
	c := newCA(t, "root")
	s := pinned(t, c, "inst")
	if err := s.KeepLeaf(newLeaf(t, c.validInter(t, "inst"))); err != nil {
		t.Fatal(err)
	}
	other := newCA(t, "other")
	if _, err := s.Accept(discover(other, "inst", 1), expect(srv), true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.path(leavesFile)); !os.IsNotExist(err) {
		t.Fatalf("leaves.pem survived: %v", err)
	}
}

func TestLeavesUnreadable(t *testing.T) {
	c := newCA(t, "root")
	s := pinned(t, c, "inst")
	if err := os.WriteFile(s.path(leavesFile), []byte("this is not a certificate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, ok, err := s.Material()
	if err == nil || ok || m.Leaves != nil {
		t.Fatalf("got %+v %v %v", m, ok, err)
	}
	if !strings.Contains(err.Error(), leavesFile) {
		t.Fatalf("error does not name the file: %v", err)
	}
	if !strings.Contains(err.Error(), "delete it to rebuild the cache") {
		t.Fatalf("error does not give the remedy: %v", err)
	}
}

// Expired leaves are pruned (issue #71): a leaf expired for more than the
// grace is dropped when KeepLeaf writes, is not kept when it arrives expired,
// and is not returned by Material; a message it signed still verifies from the
// certificate the server attaches.
func TestKeepLeafPrunesExpired(t *testing.T) {
	c := newCA(t, "root")
	in := c.validInter(t, "inst")
	s := pinned(t, c, "inst")
	base := time.Now()
	clock := base
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = time.Now })
	issue := func(at time.Time) *x509.Certificate {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		l, err := pki.IssueLeaf(in.cert, in.key, pub, at, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	a := issue(base)
	if err := s.KeepLeaf(a); err != nil {
		t.Fatal(err)
	}
	// 90 minutes on: a expired 30 minutes ago, inside the grace: kept.
	clock = base.Add(90 * time.Minute)
	b := issue(clock)
	if err := s.KeepLeaf(b); err != nil {
		t.Fatal(err)
	}
	if m, _, _ := s.Material(); len(m.Leaves) != 2 {
		t.Fatalf("inside the grace: %d leaves, want 2", len(m.Leaves))
	}
	// 3 hours on: a is past the grace; b (expires at +150 min) is inside it.
	clock = base.Add(3 * time.Hour)
	m, _, err := s.Material()
	if err != nil || len(m.Leaves) != 1 || m.Leaf(pki.Thumbprint(b.Raw)) == nil {
		t.Fatalf("Material after the grace: %d leaves, %v", len(m.Leaves), err)
	}
	clock = base.Add(4 * time.Hour) // b is past the grace now too
	cur := issue(clock)
	if err := s.KeepLeaf(cur); err != nil {
		t.Fatal(err)
	}
	held, err := s.heldLeaves()
	if err != nil || len(held) != 1 || !held[0].Equal(cur) {
		t.Fatalf("file holds %d leaves after a write, %v; want only the current one", len(held), err)
	}
	// A leaf that arrives already past the grace is not kept; the file is untouched.
	old := issue(base)
	if err := s.KeepLeaf(old); err != nil {
		t.Fatal(err)
	}
	if held, _ := s.heldLeaves(); len(held) != 1 {
		t.Fatalf("an expired arrival was kept: %d", len(held))
	}
}

// A message signed by a leaf that was pruned from Material still verifies with
// the certificate the response supplies, with the clock past the grace: the
// check uses the message's own time against the leaf's validity (issue #71).
func TestPrunedLeafStillVerifiesFromSuppliedCertificate(t *testing.T) {
	c := newCA(t, "root")
	in := c.validInter(t, "inst")
	s := pinned(t, c, "inst")
	if _, err := s.Apply(Bundle{TrustNumber: 2, Intermediates: [][]byte{in.cert.Raw}, RootCRL: c.rootCRL(t, 1)}); err != nil {
		t.Fatal(err)
	}
	base := time.Now().Truncate(time.Millisecond)
	clock := base
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = time.Now })
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := pki.IssueLeaf(in.cert, in.key, pub, base, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := provenance.Sign(provenance.Payload{
		V: 1, Seq: 5, ChannelID: 3, Channel: "ops", Sender: "dana@example.com", SenderKind: provenance.Human,
		TS: base.Add(10 * time.Minute).UnixMilli(), Content: "signed text",
		Origin: provenance.Origin{Source: provenance.SourceAPI, Email: "dana@example.com"},
	}, leaf, priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.KeepLeaf(leaf); err != nil {
		t.Fatal(err)
	}
	clock = base.Add(4 * time.Hour) // far past the grace
	// Another leaf's write prunes the old one from the file.
	if err := s.KeepLeaf(newLeaf(t, in)); err != nil {
		t.Fatal(err)
	}
	m, _, err := s.Material()
	if err != nil || m.Leaf(pki.Thumbprint(leaf.Raw)) != nil {
		t.Fatalf("the expired leaf is still held: %v", err)
	}
	tr := provenance.Trust{Root: m.Pin.Root, Installation: m.Pin.Installation, Intermediates: m.Intermediates, Revoked: m.Revoked, Leaf: m.Leaf}
	d := provenance.Delivered{Signed: signed, Seq: 5, ChannelID: 3}
	if _, r := provenance.Verify(d, nil, tr); r != provenance.UnknownCertificate {
		t.Fatalf("without the certificate: %q, want %q", r, provenance.UnknownCertificate)
	}
	v, r := provenance.Verify(d, [][]byte{leaf.Raw}, tr)
	if r != "" || v.Payload.Seq != 5 {
		t.Fatalf("with the supplied certificate: reason %q", r)
	}
}
