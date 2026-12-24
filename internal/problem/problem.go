// Package problem writes the API's errors: RFC 9457 problems (api-10, api-11,
// api-12) and the OAuth endpoints' RFC error bodies.
package problem

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"
)

// Code is a problem code of api-11.
type Code string

// The codes of api-11, in the contract's table order.
const (
	ValidationFailed   Code = "validation"
	Unauthenticated    Code = "unauthenticated"
	Forbidden          Code = "forbidden"
	NotFound           Code = "not_found"
	Conflict           Code = "conflict"
	SessionLapsed      Code = "session_lapsed"
	Replaced           Code = "replaced"
	PayloadTooLarge    Code = "payload_too_large"
	InspectionRejected Code = "inspection_rejected"
	RateLimited        Code = "rate_limited"
	Internal           Code = "internal"
	NotImplemented     Code = "not_implemented"
	Unavailable        Code = "unavailable"
)

// Fixed details (api-12).
const (
	DetailInternal         = "An internal error occurred."
	DetailStoreUnreachable = "store unreachable"
	DetailServerBusy       = "server busy"            // api-34: no token lookup slot within the wait
	DetailCommitUnknown    = "commit outcome unknown" // the store may or may not have committed
)

// unavailableDetails are the approved fixed details of unavailable (api-12);
// any other is answered as DetailStoreUnreachable.
var unavailableDetails = []string{DetailStoreUnreachable, DetailServerBusy, DetailCommitUnknown}

type codeInfo struct {
	status int
	title  string
}

var codes = map[Code]codeInfo{
	ValidationFailed:   {http.StatusBadRequest, "Validation failed"},
	Unauthenticated:    {http.StatusUnauthorized, "Unauthenticated"},
	Forbidden:          {http.StatusForbidden, "Forbidden"},
	NotFound:           {http.StatusNotFound, "Not found"},
	Conflict:           {http.StatusConflict, "Conflict"},
	SessionLapsed:      {http.StatusConflict, "Session lapsed"},
	Replaced:           {http.StatusConflict, "Replaced"},
	PayloadTooLarge:    {http.StatusRequestEntityTooLarge, "Payload too large"},
	InspectionRejected: {http.StatusUnprocessableEntity, "Inspection rejected"},
	RateLimited:        {http.StatusTooManyRequests, "Rate limited"},
	Internal:           {http.StatusInternalServerError, "Internal error"},
	NotImplemented:     {http.StatusNotImplemented, "Not implemented"},
	Unavailable:        {http.StatusServiceUnavailable, "Unavailable"},
}

// Codes returns every code of api-11.
func Codes() []Code {
	out := make([]Code, 0, len(codes))
	for c := range codes {
		out = append(out, c)
	}
	return out
}

// Status returns the HTTP status of a code; a code outside api-11 is 500.
func Status(c Code) int {
	if i, ok := codes[c]; ok {
		return i.status
	}
	return http.StatusInternalServerError
}

// MemberError names one bad member of a validation problem.
type MemberError struct {
	Member string `json:"member"`
	Reason string `json:"reason"`
}

// Error is a problem. Detail must follow api-12: never a host, a connection
// string, a secret or another identity's data.
type Error struct {
	Code       Code
	Detail     string
	Retryable  bool
	Errors     []MemberError
	RetryAfter time.Duration
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Detail }

// New returns a problem. Retryable follows api-11: true for rate_limited and
// internal only; a caller may set it for a retryable unavailable or conflict.
func New(c Code, detail string) *Error {
	return &Error{Code: c, Detail: detail, Retryable: c == RateLimited || c == Internal}
}

// Validation returns a validation problem listing each bad member.
func Validation(errs ...MemberError) *Error {
	e := New(ValidationFailed, "The request is invalid.")
	e.Errors = errs
	return e
}

// NotImplementedOperation refuses an operation the server does not implement (api-13).
func NotImplementedOperation(name string) *Error {
	return New(NotImplemented, "The operation "+name+" is not implemented.")
}

// NotImplementedInput refuses a member of an operation (its snake_case name,
// api-06), or an enumerated value of a member, that belongs to an
// unimplemented feature (api-13). value is empty for a member.
func NotImplementedInput(operation, member, value string) *Error {
	if value == "" {
		return New(NotImplemented, "The member "+member+" of "+operation+" is not implemented.")
	}
	return New(NotImplemented, "The value "+value+" of "+member+" is not implemented.")
}

// StoreUnavailable is the fixed, retryable answer to a store outage (api-12).
func StoreUnavailable() *Error {
	e := New(Unavailable, DetailStoreUnreachable)
	e.Retryable = true
	return e
}

// From returns err as a problem: a *Error (wrapped or not) passes through;
// anything else is internal with the fixed detail, its text never returned.
func From(err error) *Error {
	if e, ok := errors.AsType[*Error](err); ok && e != nil {
		return e
	}
	return New(Internal, DetailInternal)
}

type body struct {
	Type      string        `json:"type"`
	Title     string        `json:"title"`
	Status    int           `json:"status"`
	Code      Code          `json:"code"`
	Detail    string        `json:"detail"`
	Retryable bool          `json:"retryable"`
	RequestID string        `json:"request_id,omitempty"`
	Errors    []MemberError `json:"errors,omitempty"`
}

// Write answers e as application/problem+json. internal always carries
// DetailInternal and unavailable only an approved fixed detail (api-12),
// and neither carries member errors, whatever e holds. The request id is read from
// the response's X-Request-Id header, which the request-id middleware sets
// before anything else runs.
func Write(w http.ResponseWriter, r *http.Request, e *Error) {
	if e == nil {
		e = New(Internal, DetailInternal)
	}
	info, ok := codes[e.Code]
	if !ok {
		e = New(Internal, DetailInternal)
		info = codes[Internal]
	}
	record(r.Context(), e.Code)
	detail, members := e.Detail, e.Errors
	switch e.Code {
	case Internal:
		detail, members = DetailInternal, nil
	case Unavailable:
		members = nil
		if !slices.Contains(unavailableDetails, detail) {
			detail = DetailStoreUnreachable
		}
	}
	b, err := json.Marshal(body{
		Type:      "urn:agentmesh:problem:" + string(e.Code),
		Title:     info.title,
		Status:    info.status,
		Code:      e.Code,
		Detail:    detail,
		Retryable: e.Retryable,
		RequestID: w.Header().Get("X-Request-Id"),
		Errors:    members,
	})
	if err != nil {
		b = []byte(`{"type":"urn:agentmesh:problem:internal","title":"Internal error","status":500,"code":"internal","detail":"An internal error occurred.","retryable":true}`)
		info.status = http.StatusInternalServerError
	}
	h := w.Header()
	h.Set("Content-Type", "application/problem+json")
	setRetryAfter(h, e.RetryAfter)
	w.WriteHeader(info.status)
	_, _ = w.Write(b)
}

// WriteOAuth answers an OAuth endpoint's RFC 6749 error body. Cache-Control:
// no-store comes from middleware.NoStore, which wraps every caller (api-74). The OAuth
// error code becomes the access log's code.
func WriteOAuth(w http.ResponseWriter, r *http.Request, status int, code string, retryAfter time.Duration) {
	record(r.Context(), Code(code))
	b, _ := json.Marshal(struct {
		Error string `json:"error"`
	}{code})
	h := w.Header()
	h.Set("Content-Type", "application/json")
	setRetryAfter(h, retryAfter)
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func setRetryAfter(h http.Header, d time.Duration) {
	if d > 0 {
		h.Set("Retry-After", strconv.FormatInt(int64(math.Ceil(d.Seconds())), 10))
	}
}

type sinkKey struct{}

type sink struct{ code Code }

// TrackCode returns a context in which Write records the code it answered,
// for the access log (log-02).
func TrackCode(ctx context.Context) context.Context {
	return context.WithValue(ctx, sinkKey{}, &sink{})
}

// WrittenCode returns the code Write answered under a TrackCode context, or "".
func WrittenCode(ctx context.Context) Code {
	if s, ok := ctx.Value(sinkKey{}).(*sink); ok {
		return s.code
	}
	return ""
}

func record(ctx context.Context, c Code) {
	if s, ok := ctx.Value(sinkKey{}).(*sink); ok {
		s.code = c
	}
}
