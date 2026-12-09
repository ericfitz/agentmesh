package storetest

import (
	"regexp"
	"testing"
)

func TestNewPassword(t *testing.T) {
	form := regexp.MustCompile(`^[A-Za-z0-9]{24}$`)
	upper := regexp.MustCompile(`[A-Z]`)
	lower := regexp.MustCompile(`[a-z]`)
	digit := regexp.MustCompile(`[0-9]`)
	seen := make(map[string]bool, 10000)
	for range 10000 {
		s, err := NewPassword()
		if err != nil {
			t.Fatal(err)
		}
		p := s.Reveal()
		if !form.MatchString(p) || !upper.MatchString(p) || !lower.MatchString(p) || !digit.MatchString(p) {
			t.Fatal("a password lacks the form (24 of [A-Za-z0-9], an upper-case letter, a lower-case letter and a digit)")
		}
		if seen[p] {
			t.Fatal("two passwords are equal")
		}
		seen[p] = true
	}
}
