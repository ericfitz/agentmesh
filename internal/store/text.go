package store

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// MaxTextBytes is the byte bound of a text column (the large-text logical
// type): the Postgres column has a CHECK on it; Oracle's CLOB has none (its
// length function counts characters), so CheckText is the bound on both.
const MaxTextBytes = 65536

// The refusals of CheckText. None of them carries the value.
var (
	// ErrTextEmpty: "" is never stored; callers bind NULL (Oracle stores ""
	// as NULL, and a column that must hold text rejects it on both engines).
	ErrTextEmpty = errors.New("store: text is empty")
	// ErrTextTooLong: more than MaxTextBytes bytes.
	ErrTextTooLong = errors.New("store: text is over the byte bound")
	// ErrTextInvalid: not valid UTF-8, or holds a NUL, which neither engine
	// stores in a text column (Postgres refuses it with an error that is not
	// a constraint violation).
	ErrTextInvalid = errors.New("store: text is not valid UTF-8 without NUL")
)

// CheckText reports whether s may be bound to a text column: 1 to
// MaxTextBytes bytes of valid UTF-8 without a NUL. The error never holds s.
func CheckText(s string) error {
	switch {
	case s == "":
		return ErrTextEmpty
	case len(s) > MaxTextBytes:
		return fmt.Errorf("%w (%d bytes, at most %d)", ErrTextTooLong, len(s), MaxTextBytes)
	case !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0:
		return ErrTextInvalid
	}
	return nil
}
