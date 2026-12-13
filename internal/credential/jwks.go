package credential

import (
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"encoding/base64"
	"errors"
	"math/big"
	"unicode/utf8"
)

const (
	maxJWKSKeys = 10
	maxKidBytes = 128
	coordBytes  = 32
	coordB64Len = 43 // 32 bytes in unpadded base64url
)

// JWK is one public key of an agent's private_key_jwt key set (identity-20).
type JWK struct{ Kty, Crv, Alg, Kid, X, Y string }

// ErrBadKeys is returned when a key set or public key fails validation.
var ErrBadKeys = errors.New("credential: key set refused")

// CheckJWKS accepts 1 to 10 keys, each OKP/Ed25519/EdDSA with a 32-byte x and
// no y (on the curve, canonical, and not a small-order point), or
// EC/P-256/ES256 with 32-byte x and y naming a point on the curve; two keys
// may not share a non-empty kid, and kid is at most 128 bytes of valid UTF-8
// with no ASCII control characters (bytes < 0x20 or 0x7f).
func CheckJWKS(keys []JWK) error {
	if len(keys) < 1 || len(keys) > maxJWKSKeys {
		return ErrBadKeys
	}
	seenKids := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if err := checkKid(k.Kid); err != nil {
			return err
		}
		if k.Kid != "" {
			if _, dup := seenKids[k.Kid]; dup {
				return ErrBadKeys
			}
			seenKids[k.Kid] = struct{}{}
		}
		if _, err := ParsePublicKey(k); err != nil {
			return err
		}
	}
	return nil
}

// ParsePublicKey validates k and constructs its standard-library public key
// (ed25519.PublicKey or *ecdsa.PublicKey on P-256). Used both at registration
// (via CheckJWKS) and when loading stored keys before JWS verification.
func ParsePublicKey(k JWK) (crypto.PublicKey, error) {
	if err := checkKid(k.Kid); err != nil {
		return nil, err
	}
	switch {
	case k.Kty == "OKP" && k.Crv == "Ed25519" && k.Alg == "EdDSA":
		return parseEd25519(k)
	case k.Kty == "EC" && k.Crv == "P-256" && k.Alg == "ES256":
		return parseP256(k)
	default:
		return nil, ErrBadKeys
	}
}

func checkKid(kid string) error {
	if len(kid) > maxKidBytes || !utf8.ValidString(kid) {
		return ErrBadKeys
	}
	for i := range len(kid) {
		if kid[i] < 0x20 || kid[i] == 0x7f {
			return ErrBadKeys
		}
	}
	return nil
}

// decodeCoord32 strictly decodes a 32-byte unpadded base64url coordinate.
// Go's base64.RawURLEncoding.Strict() ignores \r and \n, so the alphabet is
// checked byte by byte first.
func decodeCoord32(s string) ([]byte, error) {
	if len(s) != coordB64Len {
		return nil, ErrBadKeys
	}
	for i := range len(s) {
		c := s[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return nil, ErrBadKeys
		}
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil || len(b) != coordBytes {
		return nil, ErrBadKeys
	}
	return b, nil
}

var (
	ed25519P = func() *big.Int {
		p := new(big.Int).Lsh(big.NewInt(1), 255)
		return p.Sub(p, big.NewInt(19))
	}()
	ed25519D = func() *big.Int {
		// d = -121665 * 121666^-1 mod p
		num := new(big.Int).Sub(ed25519P, big.NewInt(121665))
		inv := new(big.Int).ModInverse(big.NewInt(121666), ed25519P)
		d := new(big.Int).Mul(num, inv)
		return d.Mod(d, ed25519P)
	}()
	bigOne = big.NewInt(1)
)

func parseEd25519(k JWK) (ed25519.PublicKey, error) {
	if k.Y != "" {
		return nil, ErrBadKeys
	}
	xb, err := decodeCoord32(k.X)
	if err != nil {
		return nil, ErrBadKeys
	}
	if !validEd25519Point(xb) {
		return nil, ErrBadKeys
	}
	return ed25519.PublicKey(xb), nil
}

// validEd25519Point verifies that b is a canonical RFC 8032 compressed point on
// Ed25519 (y < p, point on -x^2 + y^2 = 1 + d*x^2*y^2, canonical zero sign) and
// is not one of the eight small-order points (i.e. [8]P != (0, 1)).
func validEd25519Point(b []byte) bool {
	x, y, ok := decodeEd25519Affine(b)
	if !ok {
		return false
	}
	return !ed25519IsSmallOrder(x, y)
}

func decodeEd25519Affine(b []byte) (x, y *big.Int, ok bool) {
	if len(b) != ed25519.PublicKeySize {
		return nil, nil, false
	}
	sign := (b[31] >> 7) & 1
	var be [32]byte
	for i := range 32 {
		be[31-i] = b[i]
	}
	be[0] &^= 0x80
	y = new(big.Int).SetBytes(be[:])
	if y.Cmp(ed25519P) >= 0 {
		return nil, nil, false
	}

	// Recover x^2 = (y^2 - 1) / (d*y^2 + 1) mod p.
	y2 := new(big.Int).Mul(y, y)
	y2.Mod(y2, ed25519P)

	u := new(big.Int).Sub(y2, bigOne)
	u.Mod(u, ed25519P)

	v := new(big.Int).Mul(ed25519D, y2)
	v.Add(v, bigOne)
	v.Mod(v, ed25519P)

	vInv := new(big.Int).ModInverse(v, ed25519P)
	if vInv == nil {
		return nil, nil, false
	}
	x2 := new(big.Int).Mul(u, vInv)
	x2.Mod(x2, ed25519P)

	x = new(big.Int).ModSqrt(x2, ed25519P)
	if x == nil {
		return nil, nil, false
	}
	if x.Sign() == 0 {
		if sign == 1 {
			return nil, nil, false
		}
	} else if x.Bit(0) != uint(sign) {
		x.Sub(ed25519P, x)
	}
	return x, y, true
}

// ed25519IsSmallOrder doubles P three times to compute [8]P in projective
// coordinates (X:Y:Z). On Ed25519 (group order 8*L with L prime), P has small
// order dividing 8 if and only if [8]P is the identity (0 : 1 : 1), i.e.
// X == 0 and Y == Z.
func ed25519IsSmallOrder(x, y *big.Int) bool {
	px, py, pz := x, y, new(big.Int).Set(bigOne)
	for range 3 {
		px, py, pz = ed25519Double(px, py, pz)
	}
	return px.Sign() == 0 && py.Cmp(pz) == 0
}

// ed25519Double doubles (X:Y:Z) on the twisted Edwards curve -x^2 + y^2 = 1 + d*x^2*y^2.
func ed25519Double(x, y, z *big.Int) (rx, ry, rz *big.Int) {
	p := ed25519P
	// B = (X + Y)^2
	b := new(big.Int).Add(x, y)
	b.Mul(b, b)
	b.Mod(b, p)
	// C = X^2, D = Y^2
	c := new(big.Int).Mul(x, x)
	c.Mod(c, p)
	d := new(big.Int).Mul(y, y)
	d.Mod(d, p)
	// E = -C mod p (since a = -1)
	e := new(big.Int).Neg(c)
	e.Mod(e, p)
	// F = E + D
	f := new(big.Int).Add(e, d)
	f.Mod(f, p)
	// H = Z^2
	h := new(big.Int).Mul(z, z)
	h.Mod(h, p)
	// J = F - 2*H
	twoH := new(big.Int).Add(h, h)
	j := new(big.Int).Sub(f, twoH)
	j.Mod(j, p)
	// X3 = (B - C - D) * J
	rx = new(big.Int).Sub(b, c)
	rx.Sub(rx, d)
	rx.Mul(rx, j)
	rx.Mod(rx, p)
	// Y3 = F * (E - D)
	ry = new(big.Int).Sub(e, d)
	ry.Mul(ry, f)
	ry.Mod(ry, p)
	// Z3 = F * J
	rz = new(big.Int).Mul(f, j)
	rz.Mod(rz, p)
	return rx, ry, rz
}

func parseP256(k JWK) (*ecdsa.PublicKey, error) {
	xb, err := decodeCoord32(k.X)
	if err != nil {
		return nil, ErrBadKeys
	}
	yb, err := decodeCoord32(k.Y)
	if err != nil {
		return nil, ErrBadKeys
	}
	var uncompressed [1 + 2*coordBytes]byte
	uncompressed[0] = 0x04
	copy(uncompressed[1:1+coordBytes], xb)
	copy(uncompressed[1+coordBytes:], yb)
	if _, err := ecdh.P256().NewPublicKey(uncompressed[:]); err != nil {
		return nil, ErrBadKeys
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), uncompressed[:])
	if err != nil {
		return nil, ErrBadKeys
	}
	return pub, nil
}
