package provenance

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/pki"
)

const (
	testSeq     = 7
	testChannel = 3
)

type worldOpts struct {
	at       time.Time // the base time of every period; zero: fixtureNow
	interMod func(*x509.Certificate)
	leafMod  func(*x509.Certificate)
	p256Leaf bool
}

// world is a root, an intermediate and a leaf built from templates so a row can
// break exactly one profile rule.
type world struct {
	at       time.Time
	root     *x509.Certificate
	rootKey  *ecdsa.PrivateKey
	inter    *x509.Certificate
	interKey *ecdsa.PrivateKey
	leaf     *x509.Certificate
	leafKey  crypto.Signer
}

func serialNumber(t *testing.T) *big.Int {
	t.Helper()
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 100))
	if err != nil {
		t.Fatal(err)
	}
	return n.Add(n, big.NewInt(1))
}

func p256Key(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func issue(t *testing.T, tmpl, parent *x509.Certificate, pub any, signer crypto.Signer) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func interTemplate(t *testing.T, cn string, at time.Time) *x509.Certificate {
	return &x509.Certificate{
		SerialNumber: serialNumber(t), Subject: pkix.Name{CommonName: cn},
		NotBefore: at.Add(-time.Hour), NotAfter: at.Add(12 * time.Hour),
		KeyUsage:           x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		UnknownExtKeyUsage: []asn1.ObjectIdentifier{pki.ExtKeyUsageAgentmesh}, BasicConstraintsValid: true,
		IsCA: true, MaxPathLen: 0, MaxPathLenZero: true,
	}
}

func leafTemplate(t *testing.T, at time.Time) *x509.Certificate {
	return &x509.Certificate{
		SerialNumber: serialNumber(t), Subject: pkix.Name{CommonName: "agentmesh leaf"},
		NotBefore: at.Add(-time.Minute), NotAfter: at.Add(time.Hour),
		KeyUsage:           x509.KeyUsageDigitalSignature,
		UnknownExtKeyUsage: []asn1.ObjectIdentifier{pki.ExtKeyUsageAgentmesh}, BasicConstraintsValid: true,
	}
}

func newWorld(t *testing.T, o worldOpts) world {
	t.Helper()
	at := o.at
	if at.IsZero() {
		at = fixtureNow
	}
	w := world{at: at, rootKey: p256Key(t), interKey: p256Key(t)}
	var err error
	w.root, err = pki.NewRoot(w.rootKey, "test root", at.Add(-24*time.Hour), at.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	it := interTemplate(t, "test-install", at)
	if o.interMod != nil {
		o.interMod(it)
	}
	w.inter = issue(t, it, w.root, w.interKey.Public(), w.rootKey)
	lt := leafTemplate(t, at)
	if o.leafMod != nil {
		o.leafMod(lt)
	}
	w.leaf, w.leafKey = w.newLeaf(t, lt, o.p256Leaf, w.inter, w.interKey)
	return w
}

func (w world) newLeaf(t *testing.T, tmpl *x509.Certificate, p256 bool, parent *x509.Certificate, parentKey crypto.Signer) (*x509.Certificate, crypto.Signer) {
	t.Helper()
	if p256 {
		k := p256Key(t)
		return issue(t, tmpl, parent, k.Public(), parentKey), k
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return issue(t, tmpl, parent, pub, parentKey), priv
}

func (w world) trust() Trust {
	return Trust{Root: w.root, Installation: "test-install", Intermediates: []*x509.Certificate{w.inter}}
}

func (w world) payload() Payload {
	p := apiPayload()
	p.Seq, p.ChannelID = testSeq, testChannel
	p.TS = w.at.UnixMilli()
	return p
}

func (w world) delivered(signed string) Delivered {
	return Delivered{Signed: signed, Seq: testSeq, ChannelID: testChannel}
}

// rawSign signs input with the key's own algorithm, whatever the header says.
func rawSign(t *testing.T, key crypto.Signer, input []byte) []byte {
	t.Helper()
	switch k := key.(type) {
	case ed25519.PrivateKey:
		return ed25519.Sign(k, input)
	case *ecdsa.PrivateKey:
		sum := sha256.Sum256(input)
		r, s, err := ecdsa.Sign(rand.Reader, k, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		out := make([]byte, 64)
		r.FillBytes(out[:32])
		s.FillBytes(out[32:])
		return out
	}
	t.Fatalf("key %T", key)
	return nil
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// forge builds a compact JWS with exactly the header and payload bytes given,
// signed by key over them.
func forge(t *testing.T, key crypto.Signer, hdr map[string]any, payload []byte) string {
	t.Helper()
	hb, err := json.Marshal(hdr)
	if err != nil {
		t.Fatal(err)
	}
	input := b64(hb) + "." + b64(payload)
	return input + "." + b64(rawSign(t, key, []byte(input)))
}

func (w world) header(alg string) map[string]any {
	return map[string]any{"alg": alg, "typ": Type, "x5t#S256": pki.Thumbprint(w.leaf.Raw)}
}

func (w world) algOf() string {
	if _, ok := w.leafKey.(ed25519.PrivateKey); ok {
		return "EdDSA"
	}
	return "ES256"
}

func (w world) forgePayload(t *testing.T, p any) string {
	t.Helper()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return forge(t, w.leafKey, w.header(w.algOf()), b)
}

func (w world) sign(t *testing.T, p Payload) string {
	t.Helper()
	s, err := Sign(p, w.leaf, w.leafKey)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// payloadMap is p as a generic JSON object, for rows that add a member.
func payloadMap(t *testing.T, p Payload) map[string]any {
	t.Helper()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// replaceSegment returns signed with segment i (0 header, 1 payload) rewritten.
func replaceSegment(t *testing.T, signed string, i int, f func([]byte) []byte) string {
	t.Helper()
	segs := strings.Split(signed, ".")
	raw, err := base64.RawURLEncoding.DecodeString(segs[i])
	if err != nil {
		t.Fatal(err)
	}
	segs[i] = b64(f(raw))
	return strings.Join(segs, ".")
}

type row struct {
	name     string
	opts     worldOpts
	build    func(t *testing.T, w world) (Delivered, [][]byte, Trust)
	want     Reason
	wantSelf func(t *testing.T, w world, got Verified) // accepting rows: extra checks
}

func supply(w world, signed string) (Delivered, [][]byte, Trust) {
	return w.delivered(signed), [][]byte{w.leaf.Raw}, w.trust()
}

// renewedWorld renews the intermediate under the same key (valid until
// renewedEnd after w.at), lists the old certificate first and issues the leaf
// under the renewed one; the payload's ts is w.at plus tsOffset.
func renewedWorld(t *testing.T, w world, renewedEnd, tsOffset time.Duration) (Delivered, [][]byte, Trust) {
	t.Helper()
	tmpl := interTemplate(t, "test-install", w.at)
	tmpl.NotAfter = w.at.Add(renewedEnd)
	renewed := issue(t, tmpl, w.root, w.interKey.Public(), w.rootKey)
	leaf, key := w.newLeaf(t, leafTemplate(t, w.at), false, renewed, w.interKey)
	w.leaf, w.leafKey = leaf, key
	p := w.payload()
	p.TS = w.at.Add(tsOffset).UnixMilli()
	tr := w.trust()
	tr.Intermediates = []*x509.Certificate{w.inter, renewed}
	return w.delivered(w.sign(t, p)), [][]byte{leaf.Raw}, tr
}

func TestVerifyMatrix(t *testing.T) {
	slackAt := func(w world, ts string) Payload {
		p := w.payload()
		p.Origin = Origin{Source: SourceSlack, Email: "dana@example.com", SlackUser: "U123", SlackTS: ts}
		return p
	}
	plain := func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
		return supply(w, w.sign(t, w.payload()))
	}
	rows := []row{
		{name: "verifies", build: plain, wantSelf: func(t *testing.T, w world, got Verified) {
			if !reflect.DeepEqual(got.Payload, w.payload()) {
				t.Errorf("payload %+v", got.Payload)
			}
			if got.Thumbprint != pki.Thumbprint(w.leaf.Raw) || got.Leaf == nil || !got.Leaf.Equal(w.leaf) {
				t.Errorf("leaf %v thumbprint %q", got.Leaf, got.Thumbprint)
			}
		}},
		// The period ended long before the real current time: only a verifier that
		// never reads the clock accepts this (and the 2030 rows below).
		{name: "verifies-after-leaf-expired", opts: worldOpts{at: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}, build: plain},
		{name: "verifies-from-cache", build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			tr := w.trust()
			tr.Leaf = func(string) *x509.Certificate { return w.leaf }
			return w.delivered(w.sign(t, w.payload())), nil, tr
		}},
		{name: "p256-leaf-es256", opts: worldOpts{p256Leaf: true}, build: plain},
		{name: "altered-content", want: BadSignature, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			s := replaceSegment(t, w.sign(t, w.payload()), 1, func(b []byte) []byte {
				return bytes.Replace(b, []byte(`"hi"`), []byte(`"ho"`), 1)
			})
			return supply(w, s)
		}},
		{name: "altered-header", want: BadSignature, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			s := replaceSegment(t, w.sign(t, w.payload()), 0, func(b []byte) []byte {
				return bytes.Replace(b, []byte(`{`), []byte(`{"extra":"1",`), 1)
			})
			return supply(w, s)
		}},
		{name: "wrong-seq", want: WrongSeq, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			d, s, tr := plain(t, w)
			d.Seq++
			return d, s, tr
		}},
		{name: "wrong-channel", want: WrongChannel, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			d, s, tr := plain(t, w)
			d.ChannelID++
			return d, s, tr
		}},
		{name: "ts-before-leaf", want: OutsideValidity, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			p := w.payload()
			p.TS = w.leaf.NotBefore.UnixMilli() - 1
			return supply(w, w.sign(t, p))
		}},
		{name: "ts-after-leaf", want: OutsideValidity, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			p := w.payload()
			p.TS = w.leaf.NotAfter.UnixMilli() + 1
			return supply(w, w.sign(t, p))
		}},
		{name: "revoked-leaf", want: Revoked, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			d, s, tr := plain(t, w)
			tr.Revoked = pki.Revocations{Leaves: map[string][]string{pki.KeyID(w.inter.SubjectKeyId): {pki.SerialText(w.leaf.SerialNumber)}}}
			return d, s, tr
		}},
		{name: "revoked-intermediate", want: Revoked, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			d, s, tr := plain(t, w)
			tr.Revoked = pki.Revocations{Root: []string{pki.SerialText(w.inter.SerialNumber)}}
			return d, s, tr
		}},
		{name: "other-certificate-of-revoked-key", want: Revoked, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			d, s, tr := plain(t, w)
			renewal := issue(t, interTemplate(t, "test-install", w.at), w.root, w.interKey.Public(), w.rootKey)
			tr.Intermediates = []*x509.Certificate{w.inter, renewal}
			tr.Revoked = pki.Revocations{Root: []string{pki.SerialText(renewal.SerialNumber)}}
			return d, s, tr
		}},
		{name: "revoked-on-earlier-crl", want: Revoked, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			d, s, tr := plain(t, w)
			key := pki.KeyID(w.inter.SubjectKeyId)
			var kept pki.Revocations
			kept.Merge(pki.Revocations{Leaves: map[string][]string{key: {pki.SerialText(w.leaf.SerialNumber)}}})
			kept.Merge(pki.Revocations{Leaves: map[string][]string{key: nil}}) // the current CRL lists nothing
			tr.Revoked = kept
			return d, s, tr
		}},
		{name: "unknown-root", want: UntrustedChain, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			d, s, tr := plain(t, w)
			k := p256Key(t)
			other, err := pki.NewRoot(k, "other root", w.at.Add(-time.Hour), w.at.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			tr.Root = other
			return d, s, tr
		}},
		{name: "unknown-intermediate", want: UntrustedChain, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			d, s, tr := plain(t, w)
			tr.Intermediates = nil
			return d, s, tr
		}},
		{name: "no-root", want: UntrustedChain, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			d, s, tr := plain(t, w)
			tr.Root = nil
			return d, s, tr
		}},
		{name: "unknown-leaf", want: UnknownCertificate, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			return w.delivered(w.sign(t, w.payload())), nil, w.trust()
		}},
		{name: "cache-returns-nil", want: UnknownCertificate, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			tr := w.trust()
			tr.Leaf = func(string) *x509.Certificate { return nil }
			return w.delivered(w.sign(t, w.payload())), nil, tr
		}},
		{name: "missing-blob", want: MissingSignature, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			return supply(w, "")
		}},
		{name: "bearer-as-message", want: Malformed, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			h := w.header(w.algOf())
			h["typ"] = "at+jwt"
			b, _ := json.Marshal(w.payload())
			return supply(w, forge(t, w.leafKey, h, b))
		}},
		{name: "alg-none", want: Malformed, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			h := w.header("none")
			b, _ := json.Marshal(w.payload())
			return supply(w, forge(t, w.leafKey, h, b))
		}},
		{name: "no-thumbprint", want: Malformed, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			h := w.header(w.algOf())
			delete(h, "x5t#S256")
			b, _ := json.Marshal(w.payload())
			return supply(w, forge(t, w.leafKey, h, b))
		}},
		{name: "two-signatures", want: Malformed, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			segs := strings.Split(w.sign(t, w.payload()), ".")
			sig := `{"protected":"` + segs[0] + `","signature":"` + segs[2] + `"}`
			return supply(w, `{"payload":"`+segs[1]+`","signatures":[`+sig+`,`+sig+`]}`)
		}},
		{name: "two-segments", want: Malformed, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			segs := strings.Split(w.sign(t, w.payload()), ".")
			return supply(w, segs[0]+"."+segs[1])
		}},
		{name: "unknown-member", want: UnsupportedPayload, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			m := payloadMap(t, w.payload())
			m["extra"] = 1
			return supply(w, w.forgePayload(t, m))
		}},
		{name: "unknown-origin-member", want: UnsupportedPayload, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			m := payloadMap(t, w.payload())
			m["origin"].(map[string]any)["extra"] = 1
			return supply(w, w.forgePayload(t, m))
		}},
		{name: "trailing-data", want: UnsupportedPayload, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			b, _ := json.Marshal(w.payload())
			return supply(w, forge(t, w.leafKey, w.header(w.algOf()), append(b, []byte(` {}`)...)))
		}},
		{name: "version-2", want: UnsupportedPayload, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			p := w.payload()
			p.V = 2
			return supply(w, w.forgePayload(t, p))
		}},
		{name: "kind-agent", want: UnsupportedPayload, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			p := w.payload()
			p.SenderKind = "agent"
			return supply(w, w.forgePayload(t, p))
		}},
		{name: "supplied-thumbprint-mismatch", want: UnknownCertificate, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			return w.delivered(w.sign(t, w.payload())), [][]byte{w.inter.Raw}, w.trust()
		}},
		{name: "supplied-thumbprint-mismatch-cache-hit", build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			tr := w.trust()
			tr.Leaf = func(string) *x509.Certificate { return w.leaf }
			return w.delivered(w.sign(t, w.payload())), [][]byte{w.inter.Raw}, tr
		}},
		// The signature is real, over the forged header, so only the algorithm
		// check refuses these two.
		{name: "es256-over-ed25519", want: BadSignature, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			b, _ := json.Marshal(w.payload())
			return supply(w, forge(t, w.leafKey, w.header("ES256"), b))
		}},
		{name: "eddsa-over-p256", opts: worldOpts{p256Leaf: true}, want: BadSignature, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			b, _ := json.Marshal(w.payload())
			return supply(w, forge(t, w.leafKey, w.header("EdDSA"), b))
		}},
		{name: "signed-by-intermediate", want: UntrustedChain, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			s, err := Sign(w.payload(), w.inter, w.interKey)
			if err != nil {
				t.Fatal(err)
			}
			return w.delivered(s), [][]byte{w.inter.Raw}, w.trust()
		}},
		{name: "chain-of-four", want: UntrustedChain, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			subKey := p256Key(t)
			sub := issue(t, interTemplate(t, "sub-ca", w.at), w.inter, subKey.Public(), w.interKey)
			leaf, key := w.newLeaf(t, leafTemplate(t, w.at), false, sub, subKey)
			w2 := w
			w2.leaf, w2.leafKey = leaf, key
			tr := w.trust()
			tr.Intermediates = []*x509.Certificate{w.inter, sub}
			return w.delivered(w2.sign(t, w.payload())), [][]byte{leaf.Raw, sub.Raw}, tr
		}},
		{name: "leaf-is-ca", want: UntrustedChain, opts: worldOpts{leafMod: func(c *x509.Certificate) { c.IsCA = true; c.KeyUsage |= x509.KeyUsageCertSign }}, build: plain},
		{name: "leaf-without-digital-signature", want: UntrustedChain, opts: worldOpts{leafMod: func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageKeyEncipherment }}, build: plain},
		{name: "other-installation", want: UntrustedChain, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			d, s, tr := plain(t, w)
			tr.Installation = "elsewhere"
			return d, s, tr
		}},
		{name: "intermediate-without-usage", want: UntrustedChain, opts: worldOpts{interMod: func(c *x509.Certificate) { c.UnknownExtKeyUsage = nil }}, build: plain},
		{name: "leaf-without-usage", want: UntrustedChain, opts: worldOpts{leafMod: func(c *x509.Certificate) { c.UnknownExtKeyUsage = nil }}, build: plain},
		{name: "leaf-lifetime-over", want: UntrustedChain, opts: worldOpts{leafMod: func(c *x509.Certificate) {
			c.NotAfter = c.NotBefore.Add(pki.MaxLeafLifetime + time.Second)
		}}, build: plain},
		{name: "slack-61s", want: OriginTime, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			return supply(w, w.forgePayload(t, slackAt(w, "1900000061.000000")))
		}},
		{name: "slack-60s", build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			return supply(w, w.forgePayload(t, slackAt(w, "1900000060.000000")))
		}},
		{name: "slack-59s", build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			return supply(w, w.sign(t, slackAt(w, "1900000059.000000")))
		}},
		{name: "crit-present", want: Malformed, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			h := w.header(w.algOf())
			h["crit"] = []string{"x"}
			b, _ := json.Marshal(w.payload())
			return supply(w, forge(t, w.leafKey, h, b))
		}},
		{name: "newline-in-signature", want: Malformed, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			return supply(w, w.sign(t, w.payload())+"\n")
		}},
		{name: "newline-inside-signature", want: Malformed, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			signed := w.sign(t, w.payload())
			return supply(w, signed[:len(signed)-4]+"\r\n"+signed[len(signed)-4:])
		}},
		{name: "renewed-intermediate-old-first", opts: worldOpts{interMod: func(c *x509.Certificate) { c.NotAfter = c.NotBefore.Add(time.Hour + 30*time.Minute) }}, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			return renewedWorld(t, w, 12*time.Hour, 45*time.Minute)
		}},
		{name: "renewed-intermediate-ts-outside-both", want: OutsideValidity, opts: worldOpts{interMod: func(c *x509.Certificate) { c.NotAfter = c.NotBefore.Add(time.Hour + 30*time.Minute) }}, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			return renewedWorld(t, w, 40*time.Minute, 50*time.Minute)
		}},
		{name: "slack-ts-malformed", want: UnsupportedPayload, build: func(t *testing.T, w world) (Delivered, [][]byte, Trust) {
			return supply(w, w.forgePayload(t, slackAt(w, "19000000.12")))
		}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			w := newWorld(t, r.opts)
			d, supplied, tr := r.build(t, w)
			got, reason := Verify(d, supplied, tr)
			if reason != r.want {
				t.Fatalf("reason %q, want %q", reason, r.want)
			}
			if r.want != "" {
				if !reflect.DeepEqual(got, Verified{}) {
					t.Errorf("a refused message returned %+v", got)
				}
				return
			}
			if r.wantSelf != nil {
				r.wantSelf(t, w, got)
			}
		})
	}
}

func TestThumbprintOfBlob(t *testing.T) {
	w := newWorld(t, worldOpts{})
	s := w.sign(t, w.payload())
	if got := Thumbprint(s); got != pki.Thumbprint(w.leaf.Raw) {
		t.Errorf("thumbprint %q", got)
	}
	for _, bad := range []string{"", "a.b", "not.base64!.x", `{"x":1}`} {
		if got := Thumbprint(bad); got != "" {
			t.Errorf("Thumbprint(%q) = %q", bad, got)
		}
	}
}

func TestLag(t *testing.T) {
	all := []Reason{MissingSignature, Malformed, UnknownCertificate, BadSignature, UnsupportedPayload,
		UntrustedChain, Revoked, OutsideValidity, OriginTime, WrongSeq, WrongChannel, ""}
	for _, r := range all {
		want := r == UnknownCertificate || r == UntrustedChain
		if got := Lag(r); got != want {
			t.Errorf("Lag(%q) = %v", r, got)
		}
	}
}
