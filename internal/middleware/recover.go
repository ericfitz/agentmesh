package middleware

import (
	"fmt"
	"log/slog"
	"net/http"

	"github.com/ericfitz/agentmesh/internal/problem"
)

// headerTracker records whether the response's header was written.
type headerTracker struct {
	http.ResponseWriter
	wrote bool
}

func (h *headerTracker) WriteHeader(code int) {
	h.wrote = true
	h.ResponseWriter.WriteHeader(code)
}

func (h *headerTracker) Write(b []byte) (int, error) {
	h.wrote = true
	return h.ResponseWriter.Write(b)
}

func (h *headerTracker) Unwrap() http.ResponseWriter { return h.ResponseWriter }

// Recover answers a panicking handler with internal and keeps serving. The
// panic value is never logged or returned (it may hold request content);
// only its type is logged. http.ErrAbortHandler passes through.
func Recover(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ht := &headerTracker{ResponseWriter: w}
			defer func() {
				v := recover()
				if v == nil {
					return
				}
				if v == http.ErrAbortHandler { //nolint:errorlint // the sentinel is compared by identity, as net/http does
					panic(v)
				}
				log.LogAttrs(r.Context(), slog.LevelError, "panic",
					slog.String("request_id", w.Header().Get(HeaderRequestID)),
					slog.String("panic_type", fmt.Sprintf("%T", v)))
				if ht.wrote {
					// The answer has started: abort it rather than let it look complete.
					panic(http.ErrAbortHandler)
				}
				problem.Write(ht, r, problem.New(problem.Internal, problem.DetailInternal))
			}()
			next.ServeHTTP(ht, r)
		})
	}
}
