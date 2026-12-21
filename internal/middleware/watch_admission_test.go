package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/opmeta"
)

// Use a one-slot limiter. The inner request tests the actual reservation,
// including a failed arm, cancellation before return, and a deferred release.
func TestWatchAdmission(t *testing.T) {
	wrap := InFlight(1)
	request := func(id string, oauth bool) *http.Request {
		ctx := context.WithValue(t.Context(), opKey{}, &opmeta.Op{ID: id, OAuth: oauth})
		ctx = access.WithPrincipal(ctx, access.Principal{})
		return httptest.NewRequestWithContext(ctx, "POST", "/", nil)
	}
	check := func(want int) {
		t.Helper()
		w := httptest.NewRecorder()
		wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })).ServeHTTP(w, request("closeSession", false))
		if w.Code != want {
			t.Fatalf("close got %d, want %d", w.Code, want)
		}
	}
	for _, id := range []string{"watch", "issueToken", "openSession"} {
		req := request(id, id == "issueToken")
		wrap(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if got := AcquireClient(ctx, 0); got != (id == "issueToken") {
				t.Fatalf("OAuth admission in %s: %v", id, got)
			}
			check(429)
			ReleaseWatch(ctx)
			ReleaseWatch(ctx)
			if id == "watch" {
				check(204)
			} else {
				check(429)
			}
		})).ServeHTTP(httptest.NewRecorder(), req)
		check(204)
	}
	for _, exit := range []string{"failed", "canceled", "panic after arm"} {
		func() {
			req := request("watch", false)
			ctx, cancel := context.WithCancel(req.Context())
			defer cancel()
			defer func() {
				got := recover()
				if got != nil && got != exit || exit == "panic after arm" && got == nil {
					t.Fatalf("watch %s panic: %v", exit, got)
				}
			}()
			wrap(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				if exit == "canceled" {
					cancel()
				}
				check(429)
				if exit == "panic after arm" {
					ReleaseWatch(r.Context())
					check(204)
					panic(exit)
				}
			})).ServeHTTP(httptest.NewRecorder(), req.WithContext(ctx))
		}()
		check(204)
	}
}
