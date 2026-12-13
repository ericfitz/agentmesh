package store

import (
	"errors"
	"strings"
	"testing"
)

func TestText_MaxTextBytes(t *testing.T) {
	if MaxTextBytes != 65536 {
		t.Fatalf("MaxTextBytes = %d, want 65536", MaxTextBytes)
	}
}

// TestText_GoBound: the byte bound of a text column is enforced in Go (the
// database cannot do it on Oracle): 65536 bytes pass, 65537 and "" do not.
func TestText_GoBound(t *testing.T) {
	euro := strings.Repeat("€", 21845) // 65535 bytes
	for name, c := range map[string]struct {
		s    string
		want error
	}{
		"one byte":              {"a", nil},
		"exactly the bound":     {strings.Repeat("a", MaxTextBytes), nil},
		"multi-byte at 65535":   {euro, nil},
		"multi-byte to 65536":   {euro + "a", nil},
		"line breaks":           {"a\r\nb\nc", nil},
		"four-byte character":   {"😀", nil},
		"one byte over":         {strings.Repeat("a", MaxTextBytes+1), ErrTextTooLong},
		"multi-byte over":       {euro + "ab", ErrTextTooLong},
		"four-byte over":        {strings.Repeat("a", MaxTextBytes-3) + "😀", ErrTextTooLong},
		"empty":                 {"", ErrTextEmpty},
		"NUL byte":              {"a\x00b", ErrTextInvalid},
		"invalid UTF-8":         {"a\xffb", ErrTextInvalid},
		"truncated UTF-8":       {"a\xe2\x82", ErrTextInvalid},
		"surrogate half":        {"a\xed\xa0\x80", ErrTextInvalid},
		"over and invalid":      {strings.Repeat("\xff", MaxTextBytes+1), ErrTextTooLong},
		"only a NUL":            {"\x00", ErrTextInvalid},
		"valid at the boundary": {strings.Repeat("a", MaxTextBytes-4) + "😀", nil},
	} {
		t.Run(name, func(t *testing.T) {
			err := CheckText(c.s)
			if c.want == nil {
				if err != nil {
					t.Fatalf("CheckText = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("CheckText = %v, want %v", err, c.want)
			}
			if strings.Contains(err.Error(), "\xff") || len(err.Error()) > 200 {
				t.Fatalf("the error carries the value: %q", err)
			}
		})
	}
}
