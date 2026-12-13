package cursor

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 12, 10, 0, 0, 123_000_000, time.UTC)

func TestCursor_RoundTrip(t *testing.T) {
	for _, p := range []Position{
		{ID: 1},
		{Name: "alice", ID: 42},
		{Name: "dm/ünï \U0001F600", ID: 1 << 52},
		{Name: strings.Repeat("n", 256), ID: 9007199254740991},
	} {
		s := Encode(p, now)
		got, err := Decode(s, now)
		if err != nil || got != p {
			t.Errorf("round trip of %+v: got %+v, err %v", p, got, err)
		}
		if strings.ContainsAny(s, "=+/") {
			t.Errorf("cursor %q is not unpadded base64url", s)
		}
	}
}

// raw builds a cursor body of the frozen layout for the refusal cases.
func raw(version byte, ms int64, id int64, name string, extra ...byte) string {
	b := []byte{version}
	b = appendInt64(b, ms)
	b = appendInt64(b, id)
	b = binary.BigEndian.AppendUint16(b, uint16(len(name))) //nolint:gosec // test names are short
	b = append(b, name...)
	b = append(b, extra...)
	return base64.RawURLEncoding.EncodeToString(b)
}

func TestCursor_StrictDecode(t *testing.T) {
	ms := now.UnixMilli()
	good := Encode(Position{Name: "a", ID: 5}, now)
	for name, s := range map[string]string{
		"empty":               "",
		"over 2048 bytes":     strings.Repeat("A", 2049),
		"padding":             good + "=",
		"not base64":          "!!!!",
		"standard alphabet":   strings.NewReplacer("-", "+", "_", "/").Replace(raw(1, ms, 5, strings.Repeat("\xff", 0)+"?>>>")),
		"non-canonical":       nonCanonical(),
		"unknown version":     raw(2, ms, 5, "a"),
		"version zero":        raw(0, ms, 5, "a"),
		"trailing bytes":      raw(1, ms, 5, "a", 0),
		"name over 256 bytes": raw(1, ms, 5, strings.Repeat("n", 257)),
		"invalid UTF-8":       raw(1, ms, 5, "\xff\xfe"),
		"id zero":             raw(1, ms, 0, "a"),
		"id negative":         raw(1, ms, -3, "a"),
		"issued after now":    raw(1, ms+1, 5, "a"),
		"truncated":           good[:len(good)-4],
		"NUL in the name":     raw(1, ms, 5, "a\x00b"),
		"control in the name": raw(1, ms, 5, "a\x1fb"),
		"newline in the name": raw(1, ms, 5, "a\nb"),
		"DEL in the name":     raw(1, ms, 5, "a\x7fb"),
		"negative issue time": raw(1, -1, 5, "a"),
		"minimum issue time":  raw(1, math.MinInt64, 5, "a"),
	} {
		if _, err := Decode(s, now); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if _, err := Decode(good, now); err != nil {
		t.Fatalf("the good cursor is refused: %v", err)
	}
}

// nonCanonical is a valid cursor whose last base64 character carries bits the
// decoder discards.
func nonCanonical() string {
	s := Encode(Position{Name: "a", ID: 5}, now)
	const alpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	last := strings.IndexByte(alpha, s[len(s)-1])
	return s[:len(s)-1] + string(alpha[last^1])
}

func TestCursor_Expiry(t *testing.T) {
	p := Position{Name: "a", ID: 5}
	if _, err := Decode(Encode(p, now.Add(-MaxAge)), now); err != nil {
		t.Errorf("exactly MaxAge old: %v, want it to decode", err)
	}
	if _, err := Decode(Encode(p, now.Add(-MaxAge-time.Millisecond)), now); !errors.Is(err, ErrExpired) {
		t.Errorf("1 ms past MaxAge: %v, want ErrExpired", err)
	}
	for _, ms := range []int64{math.MinInt64, math.MinInt64 + 1, -1} {
		if _, err := Decode(raw(1, ms, 5, "a"), now); !errors.Is(err, ErrInvalid) {
			t.Errorf("issue time %d: %v, want ErrInvalid (never valid, never merely expired)", ms, err)
		}
	}
	if _, err := Decode(raw(1, 0, 5, "a"), time.UnixMilli(MaxAge.Milliseconds())); err != nil {
		t.Errorf("issued at the epoch and exactly MaxAge old: %v, want it to decode", err)
	}
	if errors.Is(ErrExpired, ErrInvalid) || errors.Is(ErrInvalid, ErrExpired) {
		t.Error("ErrInvalid and ErrExpired must be distinct")
	}
}

func FuzzCursorDecode(f *testing.F) {
	f.Add(Encode(Position{Name: "a", ID: 5}, now))
	f.Add(Encode(Position{ID: 1}, now))
	f.Add(encodeAt(Position{Name: "a", ID: 5}, math.MinInt64))
	f.Add(encodeAt(Position{Name: "a", ID: 5}, -1))
	f.Add("")
	f.Add("AAAA")
	f.Fuzz(func(t *testing.T, s string) {
		p, issued, err := decode(s)
		if err != nil {
			return
		}
		if again := encodeAt(p, issued); again != s {
			t.Fatalf("%q decoded to %+v at %d and re-encodes to %q", s, p, issued, again)
		}
		_, _ = Decode(s, now) // never panics
	})
}
