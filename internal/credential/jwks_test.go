package credential

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func mustEd25519JWK(t *testing.T, kid string) (JWK, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	return JWK{
		Kty: "OKP",
		Crv: "Ed25519",
		Alg: "EdDSA",
		Kid: kid,
		X:   base64.RawURLEncoding.EncodeToString(pub),
	}, priv
}

func mustP256JWK(t *testing.T, kid string) (JWK, *ecdsa.PrivateKey) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	ecdhPub, err := priv.PublicKey.ECDH()
	if err != nil {
		t.Fatalf("ECDH: %v", err)
	}
	raw := ecdhPub.Bytes() // 0x04 || x(32) || y(32)
	return JWK{
		Kty: "EC",
		Crv: "P-256",
		Alg: "ES256",
		Kid: kid,
		X:   base64.RawURLEncoding.EncodeToString(raw[1:33]),
		Y:   base64.RawURLEncoding.EncodeToString(raw[33:65]),
	}, priv
}

func mustHexB64(t *testing.T, hexStr string) string {
	t.Helper()
	b, err := hex.DecodeString(hexStr)
	if err != nil {
		t.Fatalf("hex decode %q: %v", hexStr, err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func TestCredential_CheckJWKS(t *testing.T) {
	edKey, edPriv := mustEd25519JWK(t, "ed-1")
	p256Key, p256Priv := mustP256JWK(t, "ec-1")

	// Build a P-256 point strictly off the curve by flipping the last bit of Y.
	yOff, err := base64.RawURLEncoding.DecodeString(p256Key.Y)
	if err != nil {
		t.Fatalf("decode p256 Y: %v", err)
	}
	yOff[31] ^= 0x01
	p256OffCurve := p256Key
	p256OffCurve.Y = base64.RawURLEncoding.EncodeToString(yOff)

	// Build an Ed25519 x with non-canonical trailing base64url bits (last char
	// encodes 6 bits; for 32 bytes = 256 bits, 43*6 = 258 bits, so low 2 bits
	// must be zero). Flipping the low bit of the 43rd base64url char produces
	// a valid alphabet string with non-zero unused pad bits.
	nonCanonB64 := func(s string) string {
		const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
		last := strings.IndexByte(alphabet, s[len(s)-1])
		return s[:len(s)-1] + string(alphabet[last^1])
	}

	// Build an off-curve Ed25519 candidate deterministically by searching from y=2.
	var edOffCurveX string
	for v := byte(2); v < 250; v++ {
		var cand [32]byte
		cand[0] = v
		if !validEd25519Point(cand[:]) {
			edOffCurveX = base64.RawURLEncoding.EncodeToString(cand[:])
			break
		}
	}
	if edOffCurveX == "" {
		t.Fatal("failed to construct off-curve Ed25519 coordinate")
	}

	// Eleven keys for the over-limit refusal.
	eleven := make([]JWK, 11)
	for i := range eleven {
		k, _ := mustEd25519JWK(t, fmt.Sprintf("k-%d", i))
		eleven[i] = k
	}

	refusals := []struct {
		name string
		keys []JWK
	}{
		{"nil keys", nil},
		{"0 keys", []JWK{}},
		{"11 keys", eleven},
		{"kty RSA", []JWK{{Kty: "RSA", Crv: "", Alg: "RS256", X: edKey.X}}},
		{"kty oct", []JWK{{Kty: "oct", Alg: "HS256", X: edKey.X}}},
		{"Ed25519 with y", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: edKey.X, Y: p256Key.Y}}},
		{"Ed25519 off curve", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: edOffCurveX}}},
		{"Ed25519 non-canonical y=p", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: mustHexB64(t, "edffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f")}}},
		{"Ed25519 non-canonical y=2^255-1", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: mustHexB64(t, "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f")}}},
		{"Ed25519 non-canonical -0 at y=1", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: mustHexB64(t, "0100000000000000000000000000000000000000000000000000000000000080")}}},
		{"Ed25519 non-canonical -0 at y=-1", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: mustHexB64(t, "ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff")}}},
		{"Ed25519 small-order 1 (identity)", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: mustHexB64(t, "0100000000000000000000000000000000000000000000000000000000000000")}}},
		{"Ed25519 small-order 2", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: mustHexB64(t, "ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f")}}},
		{"Ed25519 small-order 4a", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: mustHexB64(t, "0000000000000000000000000000000000000000000000000000000000000000")}}},
		{"Ed25519 small-order 4b", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: mustHexB64(t, "0000000000000000000000000000000000000000000000000000000000000080")}}},
		{"Ed25519 small-order 8a", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: mustHexB64(t, "c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac037a")}}},
		{"Ed25519 small-order 8b", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: mustHexB64(t, "c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac03fa")}}},
		{"Ed25519 small-order 8c", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: mustHexB64(t, "26e8958fc2b227b045c3f489f2ef98f0d5dfac05d3c63339b13802886d53fc05")}}},
		{"Ed25519 small-order 8d", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: mustHexB64(t, "26e8958fc2b227b045c3f489f2ef98f0d5dfac05d3c63339b13802886d53fc85")}}},
		{"P-256 off curve", []JWK{p256OffCurve}},
		{"P-256 missing y", []JWK{{Kty: "EC", Crv: "P-256", Alg: "ES256", X: p256Key.X}}},
		{"P-256 zero point", []JWK{{Kty: "EC", Crv: "P-256", Alg: "ES256", X: base64.RawURLEncoding.EncodeToString(make([]byte, 32)), Y: base64.RawURLEncoding.EncodeToString(make([]byte, 32))}}},
		{"31-byte x Ed25519", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: base64.RawURLEncoding.EncodeToString(make([]byte, 31))}}},
		{"33-byte x Ed25519", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: base64.RawURLEncoding.EncodeToString(make([]byte, 33))}}},
		{"31-byte x P-256", []JWK{{Kty: "EC", Crv: "P-256", Alg: "ES256", X: base64.RawURLEncoding.EncodeToString(make([]byte, 31)), Y: p256Key.Y}}},
		{"non-base64url padding", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: edKey.X + "="}}},
		{"non-base64url plus", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: "+" + edKey.X[1:]}}},
		{"non-base64url slash", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: "/" + edKey.X[1:]}}},
		{"non-base64url embedded newline", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: edKey.X[:20] + "\n" + edKey.X[20:]}}},
		{"non-base64url embedded cr", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: edKey.X[:20] + "\r" + edKey.X[20:]}}},
		{"non-canonical trailing base64url bits", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: nonCanonB64(edKey.X)}}},
		{"alg disagrees with Ed25519", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "ES256", X: edKey.X}}},
		{"alg disagrees with P-256", []JWK{{Kty: "EC", Crv: "P-256", Alg: "EdDSA", X: p256Key.X, Y: p256Key.Y}}},
		{"alg none", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "none", X: edKey.X}}},
		{"empty alg", []JWK{{Kty: "OKP", Crv: "Ed25519", Alg: "", X: edKey.X}}},
		{"duplicate kid", []JWK{edKey, {Kty: p256Key.Kty, Crv: p256Key.Crv, Alg: p256Key.Alg, Kid: edKey.Kid, X: p256Key.X, Y: p256Key.Y}}},
		{"kid 129 bytes", []JWK{{Kty: edKey.Kty, Crv: edKey.Crv, Alg: edKey.Alg, Kid: strings.Repeat("a", 129), X: edKey.X}}},
		{"kid with NUL", []JWK{{Kty: edKey.Kty, Crv: edKey.Crv, Alg: edKey.Alg, Kid: "k\x001", X: edKey.X}}},
		{"kid with newline", []JWK{{Kty: edKey.Kty, Crv: edKey.Crv, Alg: edKey.Alg, Kid: "k\n1", X: edKey.X}}},
		{"kid with escape", []JWK{{Kty: edKey.Kty, Crv: edKey.Crv, Alg: edKey.Alg, Kid: "k\x1b1", X: edKey.X}}},
		{"kid with DEL", []JWK{{Kty: edKey.Kty, Crv: edKey.Crv, Alg: edKey.Alg, Kid: "k\x7f1", X: edKey.X}}},
		{"kid invalid UTF-8", []JWK{{Kty: edKey.Kty, Crv: edKey.Crv, Alg: edKey.Alg, Kid: "k\xff1", X: edKey.X}}},
	}

	for _, tc := range refusals {
		t.Run("refuse/"+tc.name, func(t *testing.T) {
			err := CheckJWKS(tc.keys)
			if !errors.Is(err, ErrBadKeys) {
				t.Fatalf("CheckJWKS(%s) = %v, want ErrBadKeys", tc.name, err)
			}
		})
	}

	t.Run("accept/one Ed25519 key", func(t *testing.T) {
		if err := CheckJWKS([]JWK{edKey}); err != nil {
			t.Fatalf("CheckJWKS: %v", err)
		}
		pub, err := ParsePublicKey(edKey)
		if err != nil {
			t.Fatalf("ParsePublicKey: %v", err)
		}
		edPub, ok := pub.(ed25519.PublicKey)
		if !ok {
			t.Fatalf("type %T, want ed25519.PublicKey", pub)
		}
		msg := []byte("agentmesh-ed25519-check")
		sig := ed25519.Sign(edPriv, msg)
		if !ed25519.Verify(edPub, msg, sig) {
			t.Fatal("parsed Ed25519 key failed to verify signature")
		}
	})

	t.Run("accept/one P-256 key", func(t *testing.T) {
		if err := CheckJWKS([]JWK{p256Key}); err != nil {
			t.Fatalf("CheckJWKS: %v", err)
		}
		pub, err := ParsePublicKey(p256Key)
		if err != nil {
			t.Fatalf("ParsePublicKey: %v", err)
		}
		ecPub, ok := pub.(*ecdsa.PublicKey)
		if !ok {
			t.Fatalf("type %T, want *ecdsa.PublicKey", pub)
		}
		sum := sha256.Sum256([]byte("agentmesh-p256-check"))
		r, s, err := ecdsa.Sign(rand.Reader, p256Priv, sum[:])
		if err != nil {
			t.Fatalf("ecdsa.Sign: %v", err)
		}
		if !ecdsa.Verify(ecPub, sum[:], r, s) {
			t.Fatal("parsed P-256 key failed to verify signature")
		}
	})

	t.Run("accept/ten keys with 128-byte kids and empty kids", func(t *testing.T) {
		ten := make([]JWK, 10)
		for i := range 8 {
			kid := fmt.Sprintf("%s-%d", strings.Repeat("k", 126), i)
			if len(kid) != 128 {
				t.Fatalf("kid len = %d, want 128", len(kid))
			}
			if i%2 == 0 {
				ten[i], _ = mustEd25519JWK(t, kid)
			} else {
				ten[i], _ = mustP256JWK(t, kid)
			}
		}
		// Two keys with empty kid are allowed (only non-empty kids must be unique).
		ten[8], _ = mustEd25519JWK(t, "")
		ten[9], _ = mustP256JWK(t, "")
		if err := CheckJWKS(ten); err != nil {
			t.Fatalf("CheckJWKS(10 keys): %v", err)
		}
	})

	t.Run("accept/twenty random Ed25519 keys", func(t *testing.T) {
		for range 20 {
			k, _ := mustEd25519JWK(t, "")
			if err := CheckJWKS([]JWK{k}); err != nil {
				t.Fatalf("CheckJWKS rejected generated Ed25519 key: %v", err)
			}
		}
	})

	t.Run("small-order vectors are on-curve and caught by order check", func(t *testing.T) {
		smallOrderHex := []string{
			"0100000000000000000000000000000000000000000000000000000000000000",
			"ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
			"0000000000000000000000000000000000000000000000000000000000000000",
			"0000000000000000000000000000000000000000000000000000000000000080",
			"c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac037a",
			"c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac03fa",
			"26e8958fc2b227b045c3f489f2ef98f0d5dfac05d3c63339b13802886d53fc05",
			"26e8958fc2b227b045c3f489f2ef98f0d5dfac05d3c63339b13802886d53fc85",
		}
		for _, hx := range smallOrderHex {
			b, err := hex.DecodeString(hx)
			if err != nil {
				t.Fatalf("hex %q: %v", hx, err)
			}
			x, y, ok := decodeEd25519Affine(b)
			if !ok {
				t.Fatalf("vector %s failed affine decode; expected on-curve canonical small-order point", hx)
			}
			if !ed25519IsSmallOrder(x, y) {
				t.Fatalf("vector %s was not flagged as small-order", hx)
			}
		}
	})
}
