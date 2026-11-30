package provenance

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/pki"
)

// Reason is why a signed message did not verify; "" means it verified.
type Reason string

const (
	MissingSignature   Reason = "missing_signature"
	Malformed          Reason = "malformed"
	UnknownCertificate Reason = "unknown_certificate"
	BadSignature       Reason = "bad_signature"
	UnsupportedPayload Reason = "unsupported_payload"
	UntrustedChain     Reason = "untrusted_chain"
	Revoked            Reason = "revoked"
	OutsideValidity    Reason = "outside_validity"
	OriginTime         Reason = "origin_time"
	WrongSeq           Reason = "wrong_seq"
	WrongChannel       Reason = "wrong_channel"
)

// The reasons of the session rules (spec 2 section 4.11): the client layer
// applies them after Verify, so Verify never returns them.
const (
	Postdated      Reason = "postdated"
	BeforeSession  Reason = "before_session"
	NoSessionState Reason = "no_session_state"
)

const (
	algEdDSA = "EdDSA"
	algES256 = "ES256"
)

// Trust is what the verifier holds: the client's trust store, read once for an answer.
type Trust struct {
	Root          *x509.Certificate // nil: nothing verifies (untrusted_chain)
	Installation  string
	Intermediates []*x509.Certificate
	Revoked       pki.Revocations
	Leaf          func(thumbprint string) *x509.Certificate // the cache; nil or a nil result: not held
}

// Delivered is what the answer carried: the signed blob and the message's own
// sequence number and channel.
type Delivered struct {
	Signed         string
	Seq, ChannelID int64
}

// Verified is an accepted message: the signed payload, the leaf and its thumbprint.
type Verified struct {
	Payload    Payload
	Leaf       *x509.Certificate
	Thumbprint string
}

type header struct {
	Alg  string          `json:"alg"`
	Typ  string          `json:"typ"`
	X5t  string          `json:"x5t#S256"`
	Crit json.RawMessage `json:"crit"`
}

// splitSigned cuts a compact JWS into its decoded header and its three raw segments.
func splitSigned(signed string) (h header, segs []string, ok bool) {
	if strings.ContainsAny(signed, "\r\n") {
		// Go's base64 decoder skips CR and LF even in strict mode.
		return header{}, nil, false
	}
	segs = strings.Split(signed, ".")
	if len(segs) != 3 {
		return header{}, nil, false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(segs[0])
	if err != nil {
		return header{}, nil, false
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		return header{}, nil, false
	}
	return h, segs, true
}

// Thumbprint is the header's x5t#S256, unverified, "" when the blob is
// unreadable. It is for log lines only.
func Thumbprint(signed string) string {
	h, _, ok := splitSigned(signed)
	if !ok {
		return ""
	}
	return h.X5t
}

// Lag reports a reason a client may clear by refreshing its trust store
// (Decision 33): unknown_certificate or untrusted_chain.
func Lag(r Reason) bool { return r == UnknownCertificate || r == UntrustedChain }

// algorithmOf is the JWS algorithm of the leaf's key type, "" for an unsupported one.
func algorithmOf(c *x509.Certificate) string {
	switch pub := c.PublicKey.(type) {
	case ed25519.PublicKey:
		return algEdDSA
	case *ecdsa.PublicKey:
		if pub.Curve == elliptic.P256() {
			return algES256
		}
	}
	return ""
}

// signatureValid checks sig over input by the leaf's key type.
func signatureValid(leaf *x509.Certificate, input, sig []byte) bool {
	switch pub := leaf.PublicKey.(type) {
	case ed25519.PublicKey:
		return ed25519.Verify(pub, input, sig)
	case *ecdsa.PublicKey:
		if len(sig) != 64 {
			return false
		}
		sum := sha256.Sum256(input)
		return ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
	}
	return false
}

// Verify runs the checks of section 4.10 in order; the first failure is the
// reason. supplied are the DER certificates the answer carried. It reads no
// clock: the time checked is the payload's own ts.
func Verify(d Delivered, supplied [][]byte, t Trust) (Verified, Reason) {
	if d.Signed == "" {
		return Verified{}, MissingSignature
	}
	h, segs, ok := splitSigned(d.Signed)
	if !ok || h.Crit != nil {
		return Verified{}, Malformed
	}
	alg, typ, x5t := h.Alg, h.Typ, h.X5t
	if alg != algEdDSA && alg != algES256 {
		return Verified{}, Malformed
	}
	if typ != Type {
		return Verified{}, Malformed
	}
	if x5t == "" {
		return Verified{}, Malformed
	}
	payloadBytes, err := base64.RawURLEncoding.Strict().DecodeString(segs[1])
	if err != nil {
		return Verified{}, Malformed
	}
	sig, err := base64.RawURLEncoding.Strict().DecodeString(segs[2])
	if err != nil {
		return Verified{}, Malformed
	}

	var leaf *x509.Certificate
	for _, der := range supplied {
		if pki.Thumbprint(der) != x5t {
			continue
		}
		if c, err := x509.ParseCertificate(der); err == nil {
			leaf = c
			break
		}
	}
	if leaf == nil && t.Leaf != nil {
		if c := t.Leaf(x5t); c != nil && pki.Thumbprint(c.Raw) == x5t {
			leaf = c
		}
	}
	if leaf == nil {
		return Verified{}, UnknownCertificate
	}

	if alg != algorithmOf(leaf) {
		return Verified{}, BadSignature
	}
	if !signatureValid(leaf, []byte(segs[0]+"."+segs[1]), sig) {
		return Verified{}, BadSignature
	}

	var p Payload
	dec := json.NewDecoder(bytes.NewReader(payloadBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return Verified{}, UnsupportedPayload
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Verified{}, UnsupportedPayload
	}
	if err := p.CheckShape(); err != nil {
		return Verified{}, UnsupportedPayload
	}

	trusted, inside := false, false
	for _, im := range t.Intermediates {
		v, err := pki.CheckChain([]*x509.Certificate{leaf, im}, t.Root, t.Installation)
		if err != nil {
			continue
		}
		trusted = true
		if v.ValidAt(time.UnixMilli(p.TS), 0) {
			inside = true
			break
		}
	}
	if !trusted {
		return Verified{}, UntrustedChain
	}
	if t.Revoked.LeafRevoked(leaf, t.Intermediates) {
		return Verified{}, Revoked
	}
	if !inside {
		return Verified{}, OutsideValidity
	}
	err = p.CheckOriginTime()
	if errors.Is(err, ErrOriginTime) {
		return Verified{}, OriginTime
	}
	if p.Seq != d.Seq {
		return Verified{}, WrongSeq
	}
	if p.ChannelID != d.ChannelID {
		return Verified{}, WrongChannel
	}
	return Verified{Payload: p, Leaf: leaf, Thumbprint: x5t}, ""
}
