// Package tokens is the server tokens (identity-22, identity-23): generating
// them, storing only their hashes, and looking a bearer up as a principal.
package tokens

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
)

// Prefix starts every server token.
const Prefix = "amtok_"

// Length is a server token's length in bytes: the prefix and 32 random bytes
// in unpadded base64url (43 characters).
const Length = 49

const randomBytes = 32

// New returns a new server token and its hash, from crypto/rand alone.
func New() (raw, hash string, err error) { return newFrom(rand.Reader) }

// newFrom takes the token's 32 bytes from r; a failed or short read is an
// error with empty results (there is no fallback source).
func newFrom(r io.Reader) (raw, hash string, err error) {
	var b [randomBytes]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return "", "", errors.New("tokens: the random source failed")
	}
	raw = Prefix + base64.RawURLEncoding.EncodeToString(b[:])
	return raw, Hash(raw), nil
}

// WellFormed reports whether raw has a server token's prefix, length and
// alphabet.
func WellFormed(raw string) bool {
	if len(raw) != Length || raw[:len(Prefix)] != Prefix {
		return false
	}
	for i := len(Prefix); i < len(raw); i++ {
		c := raw[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// Hash is the lowercase hex SHA-256 of the whole token: the only form stored.
func Hash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// validHash reports whether h has Hash's form.
func validHash(h string) bool {
	if len(h) != 2*sha256.Size {
		return false
	}
	for i := range len(h) {
		c := h[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
