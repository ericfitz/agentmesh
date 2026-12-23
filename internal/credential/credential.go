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
	"strings"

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

// MaxSuppliedBytes is the longest secret an operator may supply.
const MaxSuppliedBytes = 256

// WellFormed reports whether raw has the form New gives a secret of kind k. An
// unknown kind is never well formed.
func WellFormed(k Kind, raw string) bool {
	return wellFormed(k, raw) && len(raw) == len(prefixes[k])+bodyLength
}

// WellFormedSupplied is WellFormed for a secret an operator supplies (the
// bootstrap file), which may be longer: up to MaxSuppliedBytes in all.
func WellFormedSupplied(k Kind, raw string) bool {
	return wellFormed(k, raw) && len(raw) <= MaxSuppliedBytes
}

// wellFormed checks the prefix, the alphabet and the least length.
func wellFormed(k Kind, raw string) bool {
	if k < ServerToken || k >= kindCount {
		return false
	}
	body, ok := strings.CutPrefix(raw, prefixes[k])
	return ok && len(body) >= bodyLength && Base64URL(body)
}

// Base64URL reports whether every byte of s is in the unpadded base64url
// alphabet.
func Base64URL(s string) bool {
	for i := range len(s) {
		c := s[i]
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
