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
