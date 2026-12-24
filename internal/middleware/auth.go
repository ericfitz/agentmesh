package middleware

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// The defaults of the bound on token lookups (api-34).
const (
	DefaultAuthLookupWait    = 500 * time.Millisecond
	DefaultAuthLookupTimeout = 5 * time.Second
)

// LookupBound bounds the token lookups of one replica (api-34): at most
// Slots at once, a request waiting at most Wait for a slot, each lookup
// running at most Timeout. Class sorts a lookup's store error; Log takes
// the class of a failed lookup (never the token or its hash).
type LookupBound struct {
	Slots         int
	Wait, Timeout time.Duration
	Class         func(error) dialect.Class
	Log           *slog.Logger
}

// Authenticator looks a server token's hash up as a principal; a hash that
// names no valid token is credential.ErrNotFound. *tokens.Store satisfies it.
type Authenticator interface {
	Lookup(ctx context.Context, hash string) (access.Principal, error)
}

const bearerScheme = "bearer "

func unauthenticated() *problem.Error {
	return problem.New(problem.Unauthenticated, "No valid token was presented.")
}

// Bearer authenticates an operation that takes a server token (api-34,
// identity-23): exactly one Authorization header, the scheme Bearer in any
// case, one space and a well-formed token, looked up by its hash. A
// required bearer that is absent, and any bearer that is malformed (no
// lookup), unknown, expired or revoked, answers unauthenticated; nothing is
// counted. An optional bearer that is absent passes unauthenticated. The
// principal goes into the context and the access log's identity. Every
// other operation passes with its Authorization header unread.
//
// A lookup needs one of b.Slots slots: a request that gets none within
// b.Wait answers unavailable (server busy, retryable). The lookup runs on
// the request's goroutine under b.Timeout, and its slot is released once,
// when Lookup has returned: a client that goes away only cancels the
// context. A request that needs no lookup takes no slot. A client that left
// before or during the lookup is recorded as 499, not as a failure.
func Bearer(auth Authenticator, b LookupBound) func(http.Handler) http.Handler {
	slots := make(chan struct{}, b.Slots)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			op := OpFrom(r.Context())
			if op == nil || op.Bearer == opmeta.BearerNone {
				next.ServeHTTP(w, r)
				return
			}
			values := r.Header.Values("Authorization")
			if len(values) == 0 && op.Bearer == opmeta.BearerOptional {
				next.ServeHTTP(w, r)
				return
			}
			if len(values) != 1 || len(values[0]) < len(bearerScheme) ||
				!strings.EqualFold(values[0][:len(bearerScheme)], bearerScheme) {
				problem.Write(w, r, unauthenticated())
				return
			}
			raw := values[0][len(bearerScheme):]
			if !credential.WellFormed(credential.ServerToken, raw) {
				problem.Write(w, r, unauthenticated())
				return
			}
			if !acquire(r.Context(), slots, b.Wait) {
				if lookupAbandoned(w, r, b, nil) {
					return
				}
				busy := problem.New(problem.Unavailable, problem.DetailServerBusy)
				busy.Retryable = true
				problem.Write(w, r, busy)
				return
			}
			p, timedOut, err := lookup(r.Context(), auth, credential.Hash(raw), b.Timeout, slots)
			if lookupAbandoned(w, r, b, err) {
				return
			}
			if timedOut {
				// The lookup's own deadline, whatever the driver returned:
				// go-ora gives a connection break or ORA-01013 (both Other),
				// and a result that arrives only after the deadline is
				// refused as well, never handed on.
				warnUnavailable(r, b, "token lookup timed out", err)
				problem.Write(w, r, StoreProblem(dialect.LostConnection, false))
				return
			}
			if errors.Is(err, credential.ErrNotFound) {
				problem.Write(w, r, unauthenticated())
				return
			}
			if err != nil {
				problem.Write(w, r, lookupProblem(r, err, b))
				return
			}
			if info := infoFrom(r.Context()); info != nil {
				info.identity = p.Name()
			}
			next.ServeHTTP(w, r.WithContext(access.WithPrincipal(r.Context(), p)))
		})
	}
}

// acquire takes a slot, waiting at most wait; it fails, holding nothing,
// when the wait ends or the request is canceled first. A slot taken for a
// request that is already canceled is given back at once.
func acquire(ctx context.Context, slots chan struct{}, wait time.Duration) bool {
	got := false
	select {
	case slots <- struct{}{}:
		got = true
	default:
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case slots <- struct{}{}:
			got = true
		case <-t.C:
		case <-ctx.Done():
		}
	}
	if got && ctx.Err() != nil {
		<-slots
		return false
	}
	return got
}

// lookup runs one Lookup under timeout and releases the held slot when it
// has returned, whatever its outcome. timedOut is the lookup context's own
// state when Lookup returned, before its cancel.
func lookup(ctx context.Context, auth Authenticator, hash string, timeout time.Duration, slots chan struct{}) (p access.Principal, timedOut bool, err error) {
	defer func() { <-slots }()
	lctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	p, err = auth.Lookup(lctx, hash)
	return p, lctx.Err() != nil, err
}

// lookupAbandoned ends a request whose client left before or during its
// lookup (ClientGone), whatever the lookup returned: nothing runs for it.
func lookupAbandoned(w http.ResponseWriter, r *http.Request, b LookupBound, err error) bool {
	if !ClientGone(w, r) {
		return false
	}
	if b.Log != nil {
		b.Log.LogAttrs(r.Context(), slog.LevelDebug, "token lookup ended: client gone",
			slog.String("request_id", RequestIDFrom(r.Context())),
			slog.String("error_class", b.Class(err).String()))
	}
	return true
}

// lookupProblem answers a failed lookup that did not time out: the store
// classes of a store that cannot answer now are unavailable and retryable; anything
// else is internal, its class logged at error level.
func lookupProblem(r *http.Request, err error, b LookupBound) *problem.Error {
	switch c := b.Class(err); c {
	case dialect.LostConnection, dialect.SessionLimit, dialect.LockTimeout, dialect.Serialization, dialect.Deadlock, dialect.LoginRefused:
		warnUnavailable(r, b, "token lookup unavailable", err)
		return StoreProblem(c, false)
	}
	if b.Log != nil {
		b.Log.LogAttrs(r.Context(), slog.LevelError, "token lookup failed",
			slog.String("request_id", RequestIDFrom(r.Context())),
			slog.String("error_class", b.Class(err).String()))
	}
	return problem.New(problem.Internal, problem.DetailInternal)
}

// warnUnavailable logs why a lookup answers unavailable: the store error's
// class, never its text.
func warnUnavailable(r *http.Request, b LookupBound, msg string, err error) {
	if b.Log != nil {
		b.Log.LogAttrs(r.Context(), slog.LevelWarn, msg,
			slog.String("request_id", RequestIDFrom(r.Context())),
			slog.String("error_class", b.Class(err).String()))
	}
}
