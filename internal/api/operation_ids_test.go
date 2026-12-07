package api

import (
	"reflect"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// TestOperationIDTable checks the generated runtime table against the contract
// and against the generated routes: every operation maps by method and path to
// its exact operationId, and its generated method is that id with the first
// letter in upper case.
func TestOperationIDTable(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatalf("load api/openapi.yaml: %v", err)
	}
	routes := generatedRoutes(t)
	iface := reflect.TypeFor[StrictServerInterface]()
	count := 0
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			count++
			id, ok := OperationID(method, path)
			if !ok || id != op.OperationID {
				t.Errorf("OperationID(%s, %s) = %q, %v; want %q", method, path, id, ok, op.OperationID)
				continue
			}
			want := strings.ToUpper(id[:1]) + id[1:]
			if got := routes[method+" "+path]; got != want {
				t.Errorf("%s %s: generated route method %q, want %q", method, path, got, want)
			}
			if _, ok := iface.MethodByName(want); !ok {
				t.Errorf("StrictServerInterface has no method %s", want)
			}
		}
	}
	ids := OperationIDs()
	if count != 70 || len(ids) != 70 || len(routes) != 70 {
		t.Errorf("operations %d, table %d, routes %d; want 70 each", count, len(ids), len(routes))
	}
	if _, ok := OperationID("POST", "/v1/no-such-path"); ok {
		t.Error("unknown path accepted")
	}
	if _, ok := OperationID("post", "/v1/channels"); ok {
		t.Error("lower-case method accepted")
	}
	ids[0] = "mutated"
	if OperationIDs()[0] == "mutated" {
		t.Error("OperationIDs returns shared storage")
	}
}
