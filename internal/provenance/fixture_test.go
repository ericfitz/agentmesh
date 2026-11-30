package provenance

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/pki"
)

var fixtureNow = time.Unix(1_900_000_000, 0).UTC()

// fixture is a root, an intermediate and an Ed25519 leaf made with the pki
// issuers.
type fixture struct {
	root, inter, leaf *x509.Certificate
	leafKey           ed25519.PrivateKey
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root, err := pki.NewRoot(rootKey, "test root", fixtureNow.Add(-time.Hour), fixtureNow.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	interKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "test-install"}}, interKey)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		t.Fatal(err)
	}
	inter, err := pki.IssueIntermediate(root, rootKey, csr, fixtureNow.Add(-time.Hour), fixtureNow.Add(12*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := pki.IssueLeaf(inter, interKey, pub, fixtureNow, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return fixture{root: root, inter: inter, leaf: leaf, leafKey: priv}
}

// p256Leaf is a self-signed P-256 certificate and its key: Sign reads only the
// certificate's DER and the key.
func p256Leaf(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "p256"}, NotBefore: fixtureNow, NotAfter: fixtureNow.Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c, k
}

func apiPayload() Payload {
	return Payload{V: 1, Seq: 7, ChannelID: 3, Channel: "dev", Sender: "dana@example.com", SenderKind: Human,
		TS: 1794096000000, Content: "hi", Origin: Origin{Source: SourceAPI, Email: "dana@example.com"}}
}

func slackPayload() Payload {
	p := apiPayload()
	p.Origin = Origin{Source: SourceSlack, Email: "dana@example.com", SlackUser: "U123", SlackTS: "1794096000.123456"}
	return p
}
