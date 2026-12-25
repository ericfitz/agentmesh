package middleware_test

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/opmeta"
)

// api-04: the handler can tell a member sent as null (or "") in a merge patch
// from an absent one.
func TestRule_api_04_PatchNulls(t *testing.T) {
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	table, err := opmeta.Load(doc)
	if err != nil {
		t.Fatal(err)
	}
	unsupported, err := middleware.NewUnsupported(nil, nil, table)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	routes := map[string]*opmeta.Op{}
	for _, op := range table.All() {
		mux.HandleFunc(op.Method+" "+op.Path, func(http.ResponseWriter, *http.Request) {})
		routes[op.Method+" "+op.Path] = op
	}
	var got []string
	ran := false
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ran, got = true, middleware.PatchNulls(r.Context())
	})
	h := middleware.BodyGuard(middleware.Operation(mux, routes)(middleware.Validate(doc, table, unsupported)(next)))

	for _, c := range []struct {
		method, path, body string
		want               []string
	}{
		{"PATCH", "/v1/channels/1/tasks/2", `{"description":null,"metadata":null,"priority":3}`, []string{"description", "metadata"}},
		{"PATCH", "/v1/channels/1/tasks/2", `{"description":""}`, []string{"description"}},
		{"POST", "/v1/channels/1/tasks", `{"subject":"s","description":null}`, nil},
	} {
		ran, got = false, nil
		r := httptest.NewRequestWithContext(t.Context(), c.method, c.path, strings.NewReader(c.body))
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if !ran || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %s: ran %v, PatchNulls %v, want %v (%d %s)", c.method, c.body, ran, got, c.want, rec.Code, rec.Body)
		}
	}
}
