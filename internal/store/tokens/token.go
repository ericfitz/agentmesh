// Package tokens is the server tokens (identity-22, identity-23): generating
// them, storing only their hashes, and looking a bearer up as a principal.
package tokens

import (
	"crypto/sha256"

	"github.com/ericfitz/agentmesh/internal/credential"
)

// Prefix starts every server token.
const Prefix = "amtok_"

// Length is a server token's length in bytes: the prefix and 32 random bytes
// in unpadded base64url (43 characters).
const Length = 49

// New returns a new server token and its hash, from crypto/rand alone. It is
// credential.New(credential.ServerToken) with the value revealed, kept so part
// 1's callers compile unchanged.
func New() (raw, hash string, err error) {
	v, h, err := credential.New(credential.ServerToken)
	if err != nil {
		return "", "", err
	}
	return v.Reveal(), h, nil
}

// WellFormed reports whether raw has a server token's prefix, length and
// alphabet.
func WellFormed(raw string) bool { return credential.WellFormed(credential.ServerToken, raw) }

// Hash is the lowercase hex SHA-256 of the whole token: the only form stored.
func Hash(raw string) string { return credential.Hash(raw) }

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
