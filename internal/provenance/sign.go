package provenance

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/cryptosigner"

	"github.com/ericfitz/agentmesh/internal/pki"
)

// Sign signs p as a compact JWS. It sorts and compacts a copy of the tags (as
// AppendMessage stores them), refuses what Check refuses, and signs with EdDSA
// for an Ed25519 key and ES256 for a P-256 one. The header carries alg, typ and
// x5t#S256 (the leaf's thumbprint, the value the bearer header uses).
func Sign(p Payload, leaf *x509.Certificate, key crypto.Signer) (string, error) {
	if leaf == nil || key == nil {
		return "", fmt.Errorf("provenance: sign: a leaf certificate and a key are required")
	}
	// A key that is not the leaf's would sign a token no verifier can check.
	if eq, ok := key.Public().(interface{ Equal(crypto.PublicKey) bool }); !ok || !eq.Equal(leaf.PublicKey) {
		return "", fmt.Errorf("provenance: sign: the key is not the leaf certificate's key")
	}
	var alg jose.SignatureAlgorithm
	switch pub := key.Public().(type) {
	case ed25519.PublicKey:
		alg = jose.EdDSA
	case *ecdsa.PublicKey:
		if pub.Curve != elliptic.P256() {
			return "", fmt.Errorf("provenance: sign: unsupported curve %s", pub.Curve.Params().Name)
		}
		alg = jose.ES256
	default:
		return "", fmt.Errorf("provenance: sign: unsupported key type %T", key.Public())
	}
	if p.Tags != nil {
		tags := slices.Clone(p.Tags)
		slices.Sort(tags)
		p.Tags = slices.Compact(tags)
	}
	if err := p.Check(); err != nil {
		return "", err
	}
	// encoding/json matches member names case-insensitively and accepts a
	// duplicate member, but only here, where this process encodes its own
	// Payload; Verify decodes with DisallowUnknownFields on the signed bytes.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(p); err != nil {
		return "", fmt.Errorf("provenance: sign: %w", err)
	}
	payload := bytes.TrimRight(buf.Bytes(), "\n")
	opts := (&jose.SignerOptions{}).WithType(Type).WithHeader("x5t#S256", pki.Thumbprint(leaf.Raw))
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: cryptosigner.Opaque(key)}, opts)
	if err != nil {
		return "", fmt.Errorf("provenance: sign: %w", err)
	}
	obj, err := signer.Sign(payload)
	if err != nil {
		return "", fmt.Errorf("provenance: sign: %w", err)
	}
	return obj.CompactSerialize()
}
