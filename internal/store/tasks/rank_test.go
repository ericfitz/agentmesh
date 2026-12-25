package tasks

import (
	"strings"
	"testing"
)

// between fails the test unless Between gives a rank of the alphabet, of at
// most 64 bytes, strictly between lo and hi.
func between(t *testing.T, lo, hi string) string {
	t.Helper()
	r, ok := Between(lo, hi)
	if !ok || r <= lo || (hi != "" && r >= hi) || len(r) > 64 || strings.Trim(r, digits) != "" {
		t.Fatalf("Between(%q, %q) = %q, %v", lo, hi, r, ok)
	}
	return r
}

func TestRank_Between(t *testing.T) {
	for _, c := range [][2]string{
		{"", ""}, {"V0000000", ""}, {"", "V0000000"}, // empty group, append, prepend
		{"a", "b"}, {"V0000000", "V0000001"}, // adjacent
		{"A1", "C9"}, {"a", "a5"}, {"Uzzzzzzz", "V"}, // equal and different length
		{"zzzzzzzz", ""}, {"", "00000001"}, // no step left in the head
	} {
		between(t, c[0], c[1])
	}
	for _, c := range [][2]string{{"a", "a"}, {"b", "a"}, {"a", "a0"}, {"", "0"}} {
		if r, ok := Between(c[0], c[1]); ok {
			t.Errorf("Between(%q, %q) = %q, want none", c[0], c[1], r)
		}
	}
}

func TestRank_ManyAppends(t *testing.T) {
	first := between(t, "", "")
	last := first
	for range 5000 {
		last = between(t, last, "")
	}
	for range 5000 {
		first = between(t, "", first)
	}
	lo := between(t, "", "")
	hi := between(t, lo, "")
	for range 300 {
		lo = between(t, lo, hi)
	}
}

func TestRank_Exhausted(t *testing.T) {
	lo := between(t, "", "")
	hi := between(t, lo, "")
	for range 1000 {
		r, ok := Between(lo, hi)
		if !ok {
			return
		}
		if r <= lo || r >= hi || len(r) > 64 {
			t.Fatalf("Between(%q, %q) = %q", lo, hi, r)
		}
		hi = r
	}
	t.Fatal("ranks never ran out")
}
