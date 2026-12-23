package name

import (
	"strings"
	"testing"
)

func TestValidComponent(t *testing.T) {
	good := []string{
		"a",
		"0",
		"agent-1",
		"a._-09z",
		strings.Repeat("a", 63),
	}
	for _, s := range good {
		if !ValidComponent(s) {
			t.Errorf("ValidComponent(%q) = false, want true", s)
		}
	}

	bad := []string{
		"",
		strings.Repeat("a", 64),
		"Agent",
		"a/b",
		"-abc",
		".abc",
		"_abc",
		"a b",
		"café",
		"a\x00b",
		"a\nb",
	}
	for _, s := range bad {
		if ValidComponent(s) {
			t.Errorf("ValidComponent(%q) = true, want false", s)
		}
	}
}

func TestReservedAndValid(t *testing.T) {
	reserved := []string{"everyone", "admins", "humans", "visible_to_owner", "server", "general", "dm"}
	for _, s := range reserved {
		if !ValidComponent(s) {
			t.Errorf("ValidComponent(%q) = false, want true", s)
		}
		if !Reserved(s) {
			t.Errorf("Reserved(%q) = false, want true", s)
		}
		if Valid(s) {
			t.Errorf("Valid(%q) = true, want false", s)
		}
	}
	for _, s := range []string{"agent-1", "everyone2", "visible_to_owner_2", "dm-1"} {
		if Reserved(s) {
			t.Errorf("Reserved(%q) = true, want false", s)
		}
		if !Valid(s) {
			t.Errorf("Valid(%q) = false, want true", s)
		}
	}
}
