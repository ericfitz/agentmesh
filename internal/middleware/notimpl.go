package middleware

import (
	"net/http"

	"github.com/ericfitz/agentmesh/internal/problem"
)

// NotImplemented answers not_implemented (api-13) for an operation outside
// implemented (exact operationIds), judged on the operation alone: the body
// is never read or parsed and no handler runs. It stands after the
// header-only checks and before the body read.
func NotImplemented(implemented map[string]bool) func(http.Handler) http.Handler {
	set := make(map[string]bool, len(implemented))
	for id, ok := range implemented {
		if ok {
			set[id] = true
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			op := OpFrom(r.Context())
			if op == nil {
				// A route with no operation is a server bug, not a feature.
				problem.Write(w, r, problem.New(problem.Internal, problem.DetailInternal))
				return
			}
			if !set[op.ID] {
				problem.Write(w, r, problem.NotImplementedOperation(op.Name))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
