package tokens

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"
)

var tail = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func TestTokenForm(t *testing.T) {
	seen := make(map[string]bool, 1000)
	for range 1000 {
		raw, hash, err := New()
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) != Length || !strings.HasPrefix(raw, Prefix) || !tail.MatchString(raw[len(Prefix):]) {
			t.Fatalf("New gave a token of %d bytes that is not the prefix and 43 base64url characters", len(raw))
		}
		if !WellFormed(raw) {
			t.Fatal("WellFormed refuses a token from New")
		}
		if hash != Hash(raw) {
			t.Fatal("New's hash is not Hash of its token")
		}
		if seen[raw] {
			t.Fatal("New repeated a token")
		}
		seen[raw] = true
	}
	good := Prefix + strings.Repeat("A", 43)
	if !WellFormed(good) {
		t.Fatal("WellFormed refuses a well-formed token")
	}
	bad := map[string]string{
		"48 bytes":       good[:48],
		"50 bytes":       good + "A",
		"another prefix": "amreg_" + strings.Repeat("A", 43),
		"plus":           good[:48] + "+",
		"slash":          good[:48] + "/",
		"equals":         good[:48] + "=",
		"space":          good[:48] + " ",
		"empty":          "",
	}
	for name, s := range bad {
		if WellFormed(s) {
			t.Errorf("WellFormed accepts %s", name)
		}
	}
}

func TestHash(t *testing.T) {
	raw := Prefix + strings.Repeat("x", 43)
	sum := sha256.Sum256([]byte(raw))
	got := Hash(raw)
	if got != hex.EncodeToString(sum[:]) {
		t.Fatal("Hash is not the SHA-256 of the whole token")
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(got) {
		t.Fatal("Hash is not 64 lowercase hex characters")
	}
}

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, errors.New("no entropy") }

func TestTokenNew_ReaderFailure(t *testing.T) {
	for name, r := range map[string]io.Reader{
		"failing":      failing{},
		"short by one": strings.NewReader(strings.Repeat("a", 31)),
	} {
		raw, hash, err := newFrom(r)
		if err == nil || raw != "" || hash != "" {
			t.Errorf("%s reader: err %v, raw empty %v, hash empty %v; want an error and both empty", name, err, raw == "", hash == "")
		}
	}
}
