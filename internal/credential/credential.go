// Package credential is the form of every secret the server hands out: a
// five-letter prefix naming its kind and 256 random bits in unpadded
// base64url. It imports no database package, so the request layer can check a
// bearer's form without linking a driver.
package credential

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"

	"github.com/ericfitz/agentmesh/internal/secret"
)

// Kind is a credential's kind.
type Kind int

// The kinds.
const (
	ServerToken       Kind = iota + 1 // "amtok_"; the zero Kind is none and is refused
	Secret                            // "amsec_"
	RegistrationToken                 // "amreg_"
	EnrollmentToken                   // "amenr_"
	ResumeToken                       // "amres_"
	kindCount
)

var prefixes = [kindCount]string{ServerToken: "amtok_", Secret: "amsec_", RegistrationToken: "amreg_", EnrollmentToken: "amenr_", ResumeToken: "amres_"}

const (
	randomBytes = 32
	bodyLength  = 43 // 32 bytes in unpadded base64url
)

// ErrNotFound is a lookup's answer for a credential that names nothing valid.
var ErrNotFound = errors.New("credential: not found")

// New returns a new credential of kind k and its hash, from crypto/rand alone.
func New(k Kind) (raw secret.String, hash string, err error) { return newFrom(rand.Reader, k) }

// newFrom takes the value's 32 bytes from r; a failed or short read, or an
// unknown kind, is an error with empty results (there is no fallback source).
func newFrom(r io.Reader, k Kind) (secret.String, string, error) {
	if k < ServerToken || k >= kindCount {
		return secret.String{}, "", errors.New("credential: unknown kind")
	}
	var b [randomBytes]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return secret.String{}, "", errors.New("credential: the random source failed")
	}
	v := prefixes[k] + base64.RawURLEncoding.EncodeToString(b[:])
	return secret.New(v), Hash(v), nil
}

// WellFormed reports whether raw has kind k's prefix, length and alphabet. An
// unknown kind is never well formed.
func WellFormed(k Kind, raw string) bool {
	if k < ServerToken || k >= kindCount {
		return false
	}
	p := prefixes[k]
	if len(raw) != len(p)+bodyLength || raw[:len(p)] != p {
		return false
	}
	for i := len(p); i < len(raw); i++ {
		c := raw[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// Hash is the lowercase hex SHA-256 of the whole value: the only form stored.
func Hash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ValidHash reports whether h has Hash's form.
func ValidHash(h string) bool {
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
