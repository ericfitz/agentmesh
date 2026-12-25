// Package oauth implements the OAuth 2.0 request layer (RFC 6749, RFC 7009,
// RFC 7591, RFC 7592, RFC 7523) for the four OAuth endpoints: error writing,
// Authorization parsing, strict form and JSON body decoding, and per-client
// failed-attempt rate limiting.
package oauth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
)

var errRevokeNoop = errors.New("oauth: token revocation no-op")

// RevokeNoop signals to the HTTP layer that RFC 7009 revocation was a no-op
// (unknown, expired, or non-server token) and must answer 200 with an empty
// body without logging an error (identity-26).
func RevokeNoop() error { return errRevokeNoop }

// IsRevokeNoop reports whether err is RevokeNoop.
func IsRevokeNoop(err error) bool { return errors.Is(err, errRevokeNoop) }

// Error is an RFC 6749 / 7009 / 7591 OAuth error answer.
type Error struct {
	Status     int
	Code       string
	RetryAfter time.Duration
	// CommitUnknown keeps a 503 on record even when the client has left.
	CommitUnknown bool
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
// through problem.WriteOAuth. A 503 to a client that has left is recorded as
// middleware.ClientGone does, unless the commit's outcome is unknown.
func Write(w http.ResponseWriter, r *http.Request, e *Error) {
	if e == nil || e.Status == 0 || e.Code == "" {
		e = InvalidRequest()
	}
	if e.Status == http.StatusServiceUnavailable && !e.CommitUnknown && middleware.ClientGone(w, r) {
		return
	}
	if e.Status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", challenge(r.Context()))
	}
	problem.WriteOAuth(w, r, e.Status, e.Code, e.RetryAfter)
}

// challenge is the WWW-Authenticate value of a 401 (RFC 6749 section 5.2,
// RFC 7235). The endpoint alone picks it, never the request's credentials or
// the cause, so failures stay alike (identity-21).
func challenge(ctx context.Context) string {
	if op := middleware.OpFrom(ctx); op != nil && (op.ID == "registerClient" || op.ID == "updateClient") {
		return `Bearer realm="agentmesh"`
	}
	return `Basic realm="agentmesh"`
}

// Unavailable maps a class middleware.StoreProblem answers unavailable to 503
// temporarily_unavailable, and returns nil for any other class.
func Unavailable(class dialect.Class) *Error {
	if middleware.StoreProblem(class, false).Code != problem.Unavailable {
		return nil
	}
	return &Error{Status: http.StatusServiceUnavailable, Code: "temporarily_unavailable"}
}

// StoreError maps a retryable store error or store.ErrCommitUnknown on an
// OAuth endpoint to 503 temporarily_unavailable (api-01, ADR 0005 Decision 46).
// Non-retryable errors whose commit outcome is not unknown return nil so the
// caller answers 500 application/problem+json as OpenAPI declares.
//
// When err wraps store.ErrCommitUnknown, StoreError logs one ERROR line with
// request_id, operation and error_class (never driver error text), detaching
// request cancellation so the line survives canceled or expired contexts. Any
// other 503 logs its class at WARN, unless the client has left.
func StoreError(ctx context.Context, db *store.DB, log *slog.Logger, operation string, err error) *Error {
	if err == nil {
		return nil
	}
	class := dialect.Other
	if db != nil {
		class = db.Class(err)
	} else if c, ok := dialect.ClassifyGo(err); ok {
		class = c
	}
	if class == dialect.Other && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		ctx.Err() != nil && ora.CallCanceled(err)) {
		class = dialect.LostConnection
	}
	oerr, level, msg := Unavailable(class), slog.LevelWarn, "oauth store call failed"
	quiet := errors.Is(ctx.Err(), context.Canceled)
	if errors.Is(err, store.ErrCommitUnknown) {
		oerr = &Error{Status: http.StatusServiceUnavailable, Code: "temporarily_unavailable", CommitUnknown: true}
		level, msg, quiet = slog.LevelError, "oauth commit outcome unknown", false
	}
	if oerr != nil && log != nil && !quiet {
		log.LogAttrs(context.WithoutCancel(ctx), level, msg,
			slog.String("request_id", middleware.RequestIDFrom(ctx)),
			slog.String("operation", operation),
			slog.String("error_class", class.String()))
	}
	return oerr
}
