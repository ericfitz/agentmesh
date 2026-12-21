package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/opmeta"
)

func TestInFlight(t *testing.T) {
	for _, pool := range []int{1, 2, 3, 4, 20} {
		limit := 2
		if pool < 4 {
			limit = 1
		}
		wrap := InFlight(pool / 2)
		request := func(ctx context.Context, id string) *http.Request {
			ctx = context.WithValue(ctx, opKey{}, &opmeta.Op{ID: id})
			ctx = access.WithPrincipal(ctx, access.Principal{})
			return httptest.NewRequestWithContext(ctx, "POST", "/", nil)
		}
		for _, holder := range []string{"openSession", "getHistory", "watch"} {
			entered := make(chan struct{}, limit)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			hold := wrap(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				entered <- struct{}{}
				<-r.Context().Done()
			}))
			done := make(chan struct{}, limit)
			for range limit {
				go func() { hold.ServeHTTP(httptest.NewRecorder(), request(ctx, holder)); done <- struct{}{} }()
			}
			for range limit {
				select {
				case <-entered:
				case <-done:
					t.Fatalf("pool %d %s: refused too early", pool, holder)
				}
			}
			check := func(id string, want int) {
				t.Helper()
				w := httptest.NewRecorder()
				wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })).ServeHTTP(w, request(t.Context(), id))
				if w.Code != want || (want == 429 && w.Header().Get("Retry-After") != "1") {
					t.Fatalf("pool %d %s/%s: HTTP %d retry %q", pool, holder, id, w.Code, w.Header().Get("Retry-After"))
				}
			}
			check("closeSession", 429)
			check("getHistory", 429)
			check("getWhoami", 204)
			cancel()
			for range limit {
				<-done
			}
			for range limit {
				func() {
					defer func() {
						if recover() != "probe" {
							t.Fatalf("%s panic did not propagate", holder)
						}
					}()
					wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("probe") })).ServeHTTP(httptest.NewRecorder(), request(t.Context(), holder))
				}()
			}
			check("openSession", 204)
			check("getHistory", 204)
		}
	}
}
