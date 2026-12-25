// Package secret holds values, such as passwords, that must never be printed.
package secret

import (
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os"
	"sort"
	"strings"
)

const (
	redacted      = "[redacted]"
	maxSecretFile = 64 << 10 // 64 KiB cap for a secret file
)

// Errors returned by ReadLine; none carries the file's content.
var (
	ErrReadFailed = errors.New("secret: file cannot be read")
	ErrEmpty      = errors.New("secret: file is empty")
	ErrMultiLine  = errors.New("secret: file must hold one line")
	ErrTooOpen    = errors.New("secret: file must be accessible to its owner only (use mode 0600 or 0400)")
)

// CheckMode refuses a secret file its group or others can access in any way.
func CheckMode(fi os.FileInfo) error {
	if fi.Mode().Perm()&0o077 != 0 {
		return ErrTooOpen
	}
	return nil
}

// ReadFile reads a regular secret file. A missing, non-regular (e.g. FIFO or
// directory), unreadable or oversized file, and one whose mode CheckMode
// refuses, is an error whose text never contains the file's bytes. The file is
// opened once, so the bytes read are those of the file whose mode was checked.
// Symlinks to regular files are followed (mounted secrets are commonly
// symlinks).
func ReadFile(path string) ([]byte, error) {
	// Stat before Open so naming a FIFO never blocks startup waiting for a writer.
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, ErrReadFailed
	}
	f, err := os.Open(path) //nolint:gosec // the operator names the secret file
	if err != nil {
		return nil, ErrReadFailed
	}
	defer func() { _ = f.Close() }()
	fi2, err := f.Stat()
	if err != nil || !fi2.Mode().IsRegular() {
		return nil, ErrReadFailed
	}
	if err := CheckMode(fi2); err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, maxSecretFile+1))
	if err != nil || len(b) > maxSecretFile {
		return nil, ErrReadFailed
	}
	return b, nil
}

// ReadLine reads a one-line secret file with ReadFile: one trailing LF or CRLF
// is removed; an empty value or a second line (any remaining CR or LF) is an
// error, which never contains the file's bytes either.
func ReadLine(path string) (String, error) {
	b, err := ReadFile(path)
	if err != nil {
		return String{}, err
	}
	s := string(b)
	switch {
	case strings.HasSuffix(s, "\r\n"):
		s = s[:len(s)-2]
	case strings.HasSuffix(s, "\n"):
		s = s[:len(s)-1]
	}
	switch {
	case s == "":
		return String{}, ErrEmpty
	case strings.ContainsAny(s, "\r\n"):
		return String{}, ErrMultiLine
	}
	return New(s), nil
}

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
