package middleware

import (
	"context"
	"net/http"
	"path"

	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

type opKey struct{}

// OpFrom returns the request's operation, or nil outside the chain.
func OpFrom(ctx context.Context) *opmeta.Op {
	op, _ := ctx.Value(opKey{}).(*opmeta.Op)
	return op
}

// Operation finds the request's operation before anything is parsed, with
// mux.Handler and the pattern it reports; routes maps each pattern
// ("GET /v1/info") to its operation. A path that is not clean, a pattern
// that names no operation, or a method other than the operation's (HEAD on
// a GET pattern) answers not_found: never a redirect and never plain text.
func Operation(mux *http.ServeMux, routes map[string]*opmeta.Op) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var op *opmeta.Op
			if r.URL.Path != "" && r.URL.Path == path.Clean(r.URL.Path) {
				if _, pattern := mux.Handler(r); pattern != "" {
					op = routes[pattern]
				}
			}
			if op == nil || op.Method != r.Method {
				problem.Write(w, r, problem.New(problem.NotFound, "No operation matches the request."))
				return
			}
			if info := infoFrom(r.Context()); info != nil {
				info.op = op
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), opKey{}, op)))
		})
	}
}
