// Package name validates contract name components (glossary-03), reserved
// names (glossary-11; ADR 0005 Decision 29), channel names (glossary-04), and
// one-line text fields (glossary-01, glossary-02). It is a leaf package shared
// across store and handler packages so every boundary enforces one rule.
package name

import (
	"strings"
	"unicode/utf8"
)

// ValidLine reports whether s obeys glossary-01 and glossary-02: valid UTF-8,
// no NUL, no C0/C1 control characters, no line/paragraph separators, and no
// bidi embedding, override, isolate, or mark characters. The empty string is a
// valid line.
func ValidLine(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		switch {
		case r <= 0x1F, r >= 0x7F && r <= 0x9F:
			return false
		case r == 0x2028, r == 0x2029: // line / paragraph separator
			return false
		case r >= 0x202A && r <= 0x202E: // bidi embeddings and overrides
			return false
		case r >= 0x2066 && r <= 0x2069: // bidi isolates
			return false
		case r == 0x200E, r == 0x200F, r == 0x061C: // bidi marks
			return false
		}
	}
	return true
}

// ValidComponent reports whether s satisfies glossary-03: 1 to 63 bytes of
// lowercase ASCII letters, digits, '.', '_' and '-', starting with a letter or
// digit.
func ValidComponent(s string) bool {
	if len(s) == 0 || len(s) > 63 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 && !isAlphaNum {
			return false
		}
		if !isAlphaNum && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// Reserved reports whether s is reserved for identities and scopes by
// glossary-11 and ADR 0005 Decision 29.
func Reserved(s string) bool {
	switch s {
	case "everyone", "admins", "humans", "visible_to_owner", "server", "general", "dm":
		return true
	}
	return false
}

// Valid reports whether s is a valid, non-reserved identity or scope name
// (glossary-03, glossary-11).
func Valid(s string) bool {
	return ValidComponent(s) && !Reserved(s)
}

// ValidChannel reports whether s has a channel name's form: 1 to 4 components
// joined by '/', so at most 255 bytes, within glossary-04's 256. It does not
// check reserved names.
func ValidChannel(s string) bool {
	parts := strings.Split(s, "/")
	if len(parts) > 4 {
		return false
	}
	for _, p := range parts {
		if !ValidComponent(p) {
			return false
		}
	}
	return true
}
