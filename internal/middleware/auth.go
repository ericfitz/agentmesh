package middleware

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

// Authenticator looks a server token's hash up as a principal; a hash that
// names no valid token is tokens.ErrNotFound. *tokens.Store satisfies it.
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
func Bearer(auth Authenticator) func(http.Handler) http.Handler {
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
			if !tokens.WellFormed(raw) {
				problem.Write(w, r, unauthenticated())
				return
			}
			p, err := auth.Lookup(r.Context(), tokens.Hash(raw))
			if errors.Is(err, tokens.ErrNotFound) {
				problem.Write(w, r, unauthenticated())
				return
			}
			if err != nil {
				// Task 19 bounds the lookup; until then any other error is internal.
				problem.Write(w, r, problem.From(err))
				return
			}
			if info := infoFrom(r.Context()); info != nil {
				info.identity = p.Name
			}
			next.ServeHTTP(w, r.WithContext(access.WithPrincipal(r.Context(), p)))
		})
	}
}
