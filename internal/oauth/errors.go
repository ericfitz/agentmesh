// Package oauth implements the OAuth 2.0 request layer (RFC 6749, RFC 7009,
// RFC 7591, RFC 7592, RFC 7523) for the four OAuth endpoints: error writing,
// Authorization parsing, strict form and JSON body decoding, and per-client
// failed-attempt rate limiting.
package oauth

import (
	"net/http"
	"time"

	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// Error is an RFC 6749 / 7009 / 7591 OAuth error answer.
type Error struct {
	Status     int
	Code       string
	RetryAfter time.Duration
}

// Error implements error without revealing any request secrets.
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Code
}

// InvalidRequest returns a 400 invalid_request OAuth error.
func InvalidRequest() *Error {
	return &Error{Status: http.StatusBadRequest, Code: "invalid_request"}
}

// UnsupportedGrantType returns a 400 unsupported_grant_type OAuth error.
func UnsupportedGrantType() *Error {
	return &Error{Status: http.StatusBadRequest, Code: "unsupported_grant_type"}
}

// InvalidClient returns a 401 invalid_client OAuth error.
func InvalidClient() *Error {
	return &Error{Status: http.StatusUnauthorized, Code: "invalid_client"}
}

// InvalidClientMetadata returns a 400 invalid_client_metadata OAuth error.
func InvalidClientMetadata() *Error {
	return &Error{Status: http.StatusBadRequest, Code: "invalid_client_metadata"}
}

// ConflictMetadata returns a 409 invalid_client_metadata OAuth error (e.g., taken client_name, identity-12).
func ConflictMetadata() *Error {
	return &Error{Status: http.StatusConflict, Code: "invalid_client_metadata"}
}

// TooManyRequests returns a 429 temporarily_unavailable OAuth error with Retry-After.
func TooManyRequests(retryAfter time.Duration) *Error {
	return &Error{Status: http.StatusTooManyRequests, Code: "temporarily_unavailable", RetryAfter: retryAfter}
}

// Write writes e as an RFC 6749 JSON error body with Cache-Control: no-store
// through problem.WriteOAuth.
func Write(w http.ResponseWriter, r *http.Request, e *Error) {
	if e == nil || e.Status == 0 || e.Code == "" {
		e = InvalidRequest()
	}
	problem.WriteOAuth(w, r, e.Status, e.Code, e.RetryAfter)
}

// Unavailable maps a retryable store error class to 503 temporarily_unavailable,
// and returns nil for any non-retryable class.
func Unavailable(class dialect.Class) *Error {
	switch class {
	case dialect.LockTimeout, dialect.LostConnection, dialect.SessionLimit, dialect.Serialization, dialect.Deadlock:
		return &Error{Status: http.StatusServiceUnavailable, Code: "temporarily_unavailable"}
	default:
		return nil
	}
}
