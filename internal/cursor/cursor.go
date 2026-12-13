// Package cursor is the list cursor's form (api-40): an opaque string that
// names the last item of a page, the time it was issued and nothing a caller
// can use to reach another identity's data. It imports no database package.
//
// A cursor carries no list or identity binding: whoever holds one can present
// it to any list. Every list query therefore applies its access filter per
// row and treats the position as untrusted input, and callers pass store.Now
// (the database clock) as now.
package cursor

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"time"
	"unicode/utf8"
)

// Position is where the next page starts: after the item with this name and
// id.
type Position struct {
	Name string // empty for a list ordered by id only
	ID   int64
}

// MaxAge is how long a cursor stays valid.
const MaxAge = time.Hour

// ErrInvalid is Decode's answer for a string that is not a cursor of this
// form, or was issued in the future. ErrExpired is its answer for a cursor
// older than MaxAge.
var (
	ErrInvalid = errors.New("cursor: not a valid cursor")
	ErrExpired = errors.New("cursor: the cursor has expired")
)

const (
	version    = 1
	maxString  = 2048
	maxName    = 256
	headerSize = 1 + 8 + 8 + 2
)

func appendInt64(b []byte, v int64) []byte { return binary.BigEndian.AppendUint64(b, uint64(v)) } //nolint:gosec // a bit-for-bit copy

// Encode is the cursor for p, issued at now (to the millisecond): unpadded
// base64url of one version byte, the issue time in Unix milliseconds, the id,
// the name's length and the name's bytes.
func Encode(p Position, now time.Time) string { return encodeAt(p, now.UnixMilli()) }

func encodeAt(p Position, issuedMs int64) string {
	b := make([]byte, 0, headerSize+len(p.Name))
	b = append(b, version)
	b = appendInt64(b, issuedMs)
	b = appendInt64(b, p.ID)
	b = binary.BigEndian.AppendUint16(b, uint16(len(p.Name))) //nolint:gosec // a name over 256 bytes is refused by Decode; the length only needs to round trip for that
	b = append(b, p.Name...)
	return base64.RawURLEncoding.EncodeToString(b)
}

// hasControl reports a byte below 0x20 or 0x7f in name.
func hasControl(name []byte) bool {
	for _, c := range name {
		if c < 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}

// decode parses s without looking at the clock.
func decode(s string) (Position, int64, error) {
	if len(s) > maxString {
		return Position{}, 0, ErrInvalid
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil || base64.RawURLEncoding.EncodeToString(b) != s || len(b) < headerSize || b[0] != version {
		return Position{}, 0, ErrInvalid
	}
	issued := int64(binary.BigEndian.Uint64(b[1:9])) //nolint:gosec // a time in milliseconds
	id := int64(binary.BigEndian.Uint64(b[9:17]))    //nolint:gosec // an id; below 1 is refused
	n := int(binary.BigEndian.Uint16(b[17:19]))
	name := b[19:]
	if id < 1 || n > maxName || len(name) != n || !utf8.Valid(name) || hasControl(name) {
		return Position{}, 0, ErrInvalid
	}
	return Position{Name: string(name), ID: id}, issued, nil
}

// Decode returns the position s names. A string that is not a cursor of the
// form (over 2048 bytes, padding, a non-canonical encoding, an unknown
// version, trailing bytes, a name over 256 bytes or not valid UTF-8, an id
// below 1, a control character in the name) or that was issued before the
// epoch or after now is ErrInvalid; one issued more than
// MaxAge before now is ErrExpired.
func Decode(s string, now time.Time) (Position, error) {
	p, issued, err := decode(s)
	if err != nil {
		return Position{}, err
	}
	nowMs := now.UnixMilli()
	switch {
	case issued < 0 || issued > nowMs:
		return Position{}, ErrInvalid
	case issued < nowMs-MaxAge.Milliseconds():
		return Position{}, ErrExpired
	}
	return p, nil
}
