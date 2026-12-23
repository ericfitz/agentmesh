// Package name validates contract name components (glossary-03) and reserved
// names (glossary-11; ADR 0005 Decision 29). It is a leaf package shared across
// store and handler packages so every boundary enforces one rule.
package name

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
