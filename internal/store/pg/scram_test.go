package pg

import (
	"regexp"
	"strings"
	"testing"
)

func TestScramVerifier_Form(t *testing.T) {
	const pw = "SENTINEL-pw-7f3a" //nolint:gosec // the test sentinel, not a credential
	form := regexp.MustCompile(`^SCRAM-SHA-256\$4096:[A-Za-z0-9+/=]+\$[A-Za-z0-9+/=]+:[A-Za-z0-9+/=]+$`)
	a, err := ScramVerifier(pw)
	if err != nil {
		t.Fatal(err)
	}
	b, err := ScramVerifier(pw)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{a, b} {
		if !form.MatchString(v) {
			t.Errorf("verifier does not have the SCRAM-SHA-256 form")
		}
		if strings.Contains(v, pw) {
			t.Errorf("verifier holds the password")
		}
	}
	if a == b {
		t.Error("two verifiers are equal: the salt is not random")
	}
}

// TestScramVerifier_Known checks the derivation against a verifier computed
// independently (RFC 7677 construction) for a fixed salt.
func TestScramVerifier_Known(t *testing.T) {
	salt := []byte("0123456789abcdef")
	got, err := scramVerifier("pencil", salt, 4096)
	if err != nil {
		t.Fatal(err)
	}
	// Computed with Python's hashlib and hmac (an independent implementation).
	const want = "SCRAM-SHA-256$4096:MDEyMzQ1Njc4OWFiY2RlZg==$nQpbZ77WudtqufPwikHXGRt6g2QJ4zns8bZLw273DRM=:jn2amWP1q1h+jgjy0YTO14S6/F02SV7taipOeB7ef20="
	if got != want {
		t.Errorf("verifier = %s, want %s", got, want)
	}
}

func TestScramVerifier_Empty(t *testing.T) {
	if _, err := ScramVerifier(""); err == nil {
		t.Error("an empty password was accepted")
	}
}
