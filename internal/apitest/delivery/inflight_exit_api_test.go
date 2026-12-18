//go:build apitest

package delivery

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/opmeta"
)

// Exercise the real transaction defers inside a one-slot admission. Each
// following request must enter with no connection left by its predecessor.
func TestInFlightTransactionExit(t *testing.T) {
	in := apitest.StartReal(t)
	mux := http.NewServeMux()
	const route = "POST /probe"
	routes := map[string]*opmeta.Op{route: {ID: "openSession", Method: "POST"}}
	var cancel context.CancelFunc
	attempts := 0
	mux.HandleFunc(route, func(_ http.ResponseWriter, r *http.Request) {
		attempts++
		if got := in.Store.SQL().Stats().InUse; got != 0 {
			t.Fatalf("enter with %d connections in use", got)
		}
		err := in.Store.InTx(r.Context(), func(_ *sql.Tx) error {
			switch attempts {
			case 1:
				panic("probe")
			case 2:
				cancel()
				return r.Context().Err()
			}
			return nil
		})
		if (attempts == 2) != (err != nil) {
			t.Fatalf("attempt %d unexpected transaction result", attempts)
		}
	})
	h := middleware.Operation(mux, routes)(middleware.InFlight(1)(mux))
	for i := 1; i <= 3; i++ {
		func() {
			var ctx context.Context
			ctx, cancel = context.WithCancel(t.Context())
			defer cancel()
			ctx = access.WithPrincipal(ctx, access.Principal{})
			defer func() {
				if v := recover(); (i == 1 && v != "probe") || (i != 1 && v != nil) {
					t.Fatalf("unexpected panic state on attempt %d", i)
				}
			}()
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "POST", "/probe", nil))
		}()
		if attempts != i || in.Store.SQL().Stats().InUse != 0 {
			t.Fatalf("attempt %d leaked slot or connection", i)
		}
	}
}
