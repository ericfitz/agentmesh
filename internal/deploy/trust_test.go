package deploy

import (
	"bytes"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/pki"
	"github.com/ericfitz/agentmesh/internal/pki/rootca"
)

func trustState(t *testing.T) state {
	t.Helper()
	s, err := openState([]string{"AGENTMESH_CONFIG_DIR=" + t.TempDir()}, "x")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEnsureRootIsStable(t *testing.T) {
	s := trustState(t)
	now := time.Now()
	a, err := ensureRoot(s, now)
	if err != nil {
		t.Fatal(err)
	}
	b, err := ensureRoot(s, now.Add(time.Hour))
	if err != nil || a != b || a == "" {
		t.Fatalf("second call: %q %q %v", a, b, err)
	}
	root, err := rootca.Root(s.rootDir())
	if err != nil || pki.Thumbprint(root.Raw) != a || root.Subject.CommonName != "agentmesh-deploy x root" {
		t.Fatalf("root: %v %v", root, err)
	}
	if _, err := caReadKey(s.rootDir() + "/root.key"); err != nil {
		t.Fatalf("root.key is not owner-only: %v", err)
	}
}

func csrFor(t *testing.T, st *fakeState, name string) []byte {
	t.Helper()
	k, err := fakeKey(st)
	if err != nil {
		t.Fatal(err)
	}
	der, err := pki.NewRequest(k, name)
	if err != nil {
		t.Fatal(err)
	}
	return pki.EncodePEM("CERTIFICATE REQUEST", der)
}

func TestIntermediateReuse(t *testing.T) {
	s := trustState(t)
	now := time.Now()
	if _, err := ensureRoot(s, now); err != nil {
		t.Fatal(err)
	}
	st1, st2 := &fakeState{}, &fakeState{}
	csr := csrFor(t, st1, "deploy-x")
	a, signed, err := intermediate(s, csr, now)
	if err != nil || !signed {
		t.Fatalf("first: %v %v", signed, err)
	}
	b, signed, err := intermediate(s, csr, now)
	if err != nil || signed || !bytes.Equal(a, b) {
		t.Fatalf("second: signed=%v equal=%v %v", signed, bytes.Equal(a, b), err)
	}
	c, signed, err := intermediate(s, csrFor(t, st2, "deploy-x"), now)
	if err != nil || !signed || bytes.Equal(a, c) {
		t.Fatalf("another key: signed=%v %v", signed, err)
	}
	// Near expiry: the same key is signed again.
	d, signed, err := intermediate(s, csrFor(t, st2, "deploy-x"), now.Add(340*24*time.Hour))
	if err != nil || !signed || bytes.Equal(c, d) {
		t.Fatalf("near expiry: signed=%v %v", signed, err)
	}
}
