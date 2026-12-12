package middleware

import (
	"strings"
	"testing"
)

func TestValidRequestID(t *testing.T) {
	for id, want := range map[string]bool{
		"3f2a9c1e-7b4d-4e8a-9c2f-5d6e7f8a9b0c": true,
		"00000000-0000-0000-0000-000000000000": true,
		"3F2A9C1E-7B4D-4E8A-9C2F-5D6E7F8A9B0C": false,
		"3f2a9c1e7b4d4e8a9c2f5d6e7f8a9b0c":     false,
		"3f2a9c1e-7b4d-4e8a-9c2f-5d6e7f8a9b0":  false,
		"3f2a9c1e_7b4d-4e8a-9c2f-5d6e7f8a9b0c": false,
		"req-7f3a":                             false,
		"":                                     false,
	} {
		if got := validRequestID(id); got != want {
			t.Errorf("validRequestID(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestNewRequestID(t *testing.T) {
	a, b := newRequestID(), newRequestID()
	if a == b || !validRequestID(a) || a[14] != '4' || !strings.ContainsRune("89ab", rune(a[19])) {
		t.Errorf("ids %q %q", a, b)
	}
}
