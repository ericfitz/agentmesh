package credential

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"
)

var kinds = map[Kind]string{
	ServerToken:       "amtok_",
	Secret:            "amsec_",
	RegistrationToken: "amreg_",
	EnrollmentToken:   "amenr_",
	ResumeToken:       "amres_",
}

var tail = regexp.MustCompile(`^[A-Za-z0-9_-]{43,}$`)

func TestCredential_Forms(t *testing.T) {
	for k, prefix := range kinds {
		seen := map[string]bool{}
		for range 200 {
			raw, hash, err := New(k)
			if err != nil {
				t.Fatal(err)
			}
			v := raw.Reveal()
			if !strings.HasPrefix(v, prefix) || !tail.MatchString(v[len(prefix):]) {
				t.Fatalf("kind %q: value is not the prefix and 43 or more base64url characters", prefix)
			}
			if !WellFormed(k, v) {
				t.Fatalf("kind %q: WellFormed refuses New's value", prefix)
			}
			if hash != Hash(v) {
				t.Fatalf("kind %q: New's hash is not Hash of its value", prefix)
			}
			if seen[v] {
				t.Fatalf("kind %q: New repeated a value", prefix)
			}
			seen[v] = true
			for other, op := range kinds {
				if other != k && WellFormed(other, v) {
					t.Fatalf("kind %q value accepted as %q", prefix, op)
				}
			}
		}
		good := prefix + strings.Repeat("A", 43)
		bad := map[string]string{
			"short":  good[:len(good)-1],
			"long":   good + "A",
			"plus":   good[:len(good)-1] + "+",
			"slash":  good[:len(good)-1] + "/",
			"equals": good[:len(good)-1] + "=",
			"space":  good[:len(good)-1] + " ",
			"high":   good[:len(good)-1] + "\xc3",
			"empty":  "",
		}
		if !WellFormed(k, good) {
			t.Errorf("kind %q: WellFormed refuses a well-formed value", prefix)
		}
		for name, s := range bad {
			if WellFormed(k, s) {
				t.Errorf("kind %q: WellFormed accepts %s", prefix, name)
			}
		}
	}
}

func TestCredential_UnknownKind(t *testing.T) {
	for _, k := range []Kind{0, -1, Kind(len(kinds) + 1), 99} {
		if raw, hash, err := New(k); err == nil || !raw.IsZero() || hash != "" {
			t.Errorf("New(%d): want an error and empty results", k)
		}
		if WellFormed(k, "amtok_"+strings.Repeat("A", 43)) {
			t.Errorf("WellFormed accepts unknown kind %d", k)
		}
	}
}

func TestCredential_ZeroKindRefused(t *testing.T) {
	var k Kind
	if _, _, err := New(k); err == nil {
		t.Error("New accepts the zero Kind")
	}
	for _, p := range prefixes {
		if WellFormed(k, p+strings.Repeat("A", 43)) || WellFormed(k, "_"+strings.Repeat("A", 43)) {
			t.Error("WellFormed accepts the zero Kind")
		}
	}
}

func TestHash(t *testing.T) {
	raw := "amtok_" + strings.Repeat("x", 43)
	sum := sha256.Sum256([]byte(raw))
	if got := Hash(raw); got != hex.EncodeToString(sum[:]) || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(got) {
		t.Fatal("Hash is not the lowercase hex SHA-256 of the whole value")
	}
}

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, errors.New("no entropy") }

func TestNew_ReaderFailure(t *testing.T) {
	for name, r := range map[string]io.Reader{
		"failing":      failing{},
		"short by one": strings.NewReader(strings.Repeat("a", 31)),
	} {
		raw, hash, err := newFrom(r, ServerToken)
		if err == nil || !raw.IsZero() || hash != "" {
			t.Errorf("%s reader: want an error and empty results", name)
		}
	}
}
