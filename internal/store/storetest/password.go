package storetest

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"

	"github.com/ericfitz/agentmesh/internal/secret"
)

const passwordAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// NewPassword returns 24 characters of [A-Za-z0-9] from crypto/rand with at
// least one upper-case letter, one lower-case letter and one digit (a draw
// without all three is drawn again), as the ADB's password rules ask.
func NewPassword() (secret.String, error) {
	limit := big.NewInt(int64(len(passwordAlphabet)))
	for {
		b := make([]byte, 24)
		for i := range b {
			n, err := rand.Int(rand.Reader, limit)
			if err != nil {
				return secret.String{}, fmt.Errorf("storetest: password: %w", err)
			}
			b[i] = passwordAlphabet[n.Int64()]
		}
		p := string(b)
		if strings.ContainsAny(p, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") &&
			strings.ContainsAny(p, "abcdefghijklmnopqrstuvwxyz") &&
			strings.ContainsAny(p, "0123456789") {
			return secret.New(p), nil
		}
	}
}
