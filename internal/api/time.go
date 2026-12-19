package api

import (
	"encoding/json"
	"errors"
	"time"
)

// TimeLayout is the one wire rendering of a time (api-03): UTC, milliseconds.
const TimeLayout = "2006-01-02T15:04:05.000Z"

// Time is the Go type of every `format: date-time` schema (type-mapping in
// api/oapi-codegen.yaml). It is a defined type, not an embedding, so it
// inherits no time.Time method: a missing method fails loudly instead of
// rendering RFC 3339 with nanoseconds.
type Time time.Time

var errTimeYear = errors.New("time outside years 0001 to 9999 in UTC")

// MarshalJSON renders t as api-03 requires.
func (t Time) MarshalJSON() ([]byte, error) {
	u := time.Time(t).UTC().Truncate(time.Millisecond)
	if y := u.Year(); y < 1 || y > 9999 {
		return nil, errTimeYear
	}
	return json.Marshal(u.Format(TimeLayout))
}

// UnmarshalJSON accepts a JSON string only. Syntax is checked earlier by the
// kin-openapi date-time format in middleware.Validate; this guards the type
// itself, and refuses a time whose UTC year is outside 0001-9999 (it could
// not be rendered back).
func (t *Time) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || b[0] != '"' {
		return errors.New("time must be a JSON string")
	}
	var v time.Time
	if err := v.UnmarshalJSON(b); err != nil {
		return err
	}
	u := v.UTC().Truncate(time.Millisecond)
	if y := u.Year(); y < 1 || y > 9999 {
		return errTimeYear
	}
	*t = Time(u)
	return nil
}
