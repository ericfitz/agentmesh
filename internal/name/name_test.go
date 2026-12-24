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

// TestRule_glossary_02_Line: the characters glossary-02 refuses, one by one,
// and the neighbors it allows.
func TestRule_glossary_02_Line(t *testing.T) {
	refused := []rune{0, 1, 9, 10, 13, 0x1f, 0x7f, 0x80, 0x85, 0x9f, 0x2028, 0x2029, 0x202a, 0x202b, 0x202c, 0x202d, 0x202e, 0x2066, 0x2067, 0x2068, 0x2069, 0x200e, 0x200f, 0x061c}
	for _, r := range refused {
		if ValidLine("a" + string(r) + "b") {
			t.Errorf("U+%04X is allowed in a line", r)
		}
	}
	allowed := []rune{' ', '~', 0xa0, 0xa1, 0x200b, 0x200c, 0x200d, 0x2027, 0x202f, 0x2065, 0x206a, 0x061b, 0x061d, 0xfeff, '€', 0x1f469}
	for _, r := range allowed {
		if !ValidLine("a" + string(r) + "b") {
			t.Errorf("U+%04X is refused in a line", r)
		}
	}
	if !ValidLine("") {
		t.Error("the empty line is refused")
	}
	if ValidLine("a\xffb") {
		t.Error("invalid UTF-8 is a line")
	}
}
