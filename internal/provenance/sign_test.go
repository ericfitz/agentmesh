package provenance

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/go-jose/go-jose/v4"

	"github.com/ericfitz/agentmesh/internal/pki"
)

func parse(t *testing.T, tok string) *jose.JSONWebSignature {
	t.Helper()
	obj, err := jose.ParseSignedCompact(tok, []jose.SignatureAlgorithm{jose.EdDSA, jose.ES256})
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

func TestSignHeader(t *testing.T) {
	f := newFixture(t)
	tok, err := Sign(apiPayload(), f.leaf, f.leafKey)
	if err != nil {
		t.Fatal(err)
	}
	obj := parse(t, tok)
	if len(obj.Signatures) != 1 {
		t.Fatalf("%d signatures", len(obj.Signatures))
	}
	h := obj.Signatures[0].Protected
	if h.Algorithm != "EdDSA" {
		t.Errorf("alg %s", h.Algorithm)
	}
	if typ, _ := h.ExtraHeaders[jose.HeaderType].(string); typ != Type {
		t.Errorf("typ %v", h.ExtraHeaders[jose.HeaderType])
	}
	if x5t, _ := h.ExtraHeaders["x5t#S256"].(string); x5t != pki.Thumbprint(f.leaf.Raw) {
		t.Errorf("x5t#S256 %v", h.ExtraHeaders["x5t#S256"])
	}
	if _, err := obj.Verify(f.leafKey.Public()); err != nil {
		t.Errorf("verify: %v", err)
	}

	c, k := p256Leaf(t)
	tok, err = Sign(apiPayload(), c, k)
	if err != nil {
		t.Fatal(err)
	}
	obj = parse(t, tok)
	if obj.Signatures[0].Protected.Algorithm != "ES256" {
		t.Errorf("alg %s", obj.Signatures[0].Protected.Algorithm)
	}
	if _, err := obj.Verify(&k.PublicKey); err != nil {
		t.Errorf("verify: %v", err)
	}
}

func TestSignSortsTags(t *testing.T) {
	f := newFixture(t)
	p := apiPayload()
	p.Tags = []string{"b", "a", "b"}
	tok, err := Sign(p, f.leaf, f.leafKey)
	if err != nil {
		t.Fatal(err)
	}
	var got Payload
	if err := json.Unmarshal(parse(t, tok).UnsafePayloadWithoutVerification(), &got); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Tags, []string{"a", "b"}) {
		t.Errorf("signed tags %v", got.Tags)
	}
	if !slices.Equal(p.Tags, []string{"b", "a", "b"}) {
		t.Errorf("caller's tags changed: %v", p.Tags)
	}
}

func TestSignRefusesWhatCheckRefuses(t *testing.T) {
	f := newFixture(t)
	p := apiPayload()
	p.V = 2
	if tok, err := Sign(p, f.leaf, f.leafKey); err == nil || tok != "" {
		t.Errorf("signed a v 2 payload: %q %v", tok, err)
	}
	s := slackPayload()
	s.TS = 1794096000123 - 61000
	if _, err := Sign(s, f.leaf, f.leafKey); !errors.Is(err, ErrOriginTime) {
		t.Errorf("late Slack time: err %v, want ErrOriginTime", err)
	}
}

func TestSignRefusesAKeyThatIsNotTheLeafs(t *testing.T) {
	f := newFixture(t)
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if tok, err := Sign(apiPayload(), f.leaf, other); err == nil || tok != "" {
		t.Errorf("signed with a key that is not the leaf's: %q %v", tok, err)
	}
}

func TestSignRefusesASecondKeyOfTheSameType(t *testing.T) {
	f := newFixture(t)
	_, other, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if tok, err := Sign(apiPayload(), f.leaf, other); err == nil || tok != "" {
		t.Errorf("signed with a second Ed25519 key: %q %v", tok, err)
	}
}
