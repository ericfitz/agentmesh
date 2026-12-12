// Package secret holds values, such as passwords, that must never be printed.
package secret

import (
	"log/slog"
	"net/url"
	"sort"
	"strings"
)

const redacted = "[redacted]"

// String holds a secret value. Every way of printing, logging or marshaling it
// gives "[redacted]"; only Reveal returns the value. The value sits behind a
// pointer, so fmt, which cannot call methods on an unexported struct field,
// prints an address and never the value when a String is held in one.
type String struct {
	v *string
}

// New wraps v.
func New(v string) String { return String{v: &v} }

// Reveal returns the value. Call it only where the value is sent to its
// consumer (a driver, a hash), never to build a message.
func (s String) Reveal() string {
	if s.v == nil {
		return ""
	}
	return *s.v
}

// IsZero reports whether the value is empty.
func (s String) IsZero() bool { return s.Reveal() == "" }

// String gives "[redacted]" (fmt's %v and %s).
func (String) String() string { return redacted }

// GoString gives "[redacted]" (fmt's %#v).
func (String) GoString() string { return redacted }

// LogValue gives "[redacted]" (slog).
func (String) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalJSON gives the JSON string "[redacted]".
func (String) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }

// MarshalText gives "[redacted]".
func (String) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// Redact returns err with every non-empty value in values, and its URL query-
// and path-escaped forms, replaced by "[redacted]" in its text. Longer values
// are replaced first, so a whole statement or DSN goes before the password it
// holds. The original error stays reachable through errors.Unwrap for
// classification; its own text is not redacted, so callers never print an
// unwrapped error.
func Redact(err error, values ...string) error {
	if err == nil {
		return nil
	}
	var all []string
	for _, v := range values {
		if v != "" {
			all = append(all, v, url.QueryEscape(v), url.PathEscape(v))
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return len(all[i]) > len(all[j]) })
	text := err.Error()
	for _, v := range all {
		text = strings.ReplaceAll(text, v, redacted)
	}
	return &redactedError{text: text, err: err}
}

type redactedError struct {
	text string
	err  error
}

func (e *redactedError) Error() string { return e.text }
func (e *redactedError) Unwrap() error { return e.err }
