package api

import (
	"context"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

func TestSpecLoads(t *testing.T) {
	doc, err := GetSwagger()
	if err != nil {
		t.Fatalf("GetSwagger: %v", err)
	}
	if err := doc.Validate(context.Background()); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// routeRE matches one route registration of the generated std-http handler:
// m.HandleFunc(http.MethodGet+" "+options.BaseURL+"/v1/x", wrapper.Name)
var routeRE = regexp.MustCompile(`m\.HandleFunc\(http\.Method(\w+)\+" "\+options\.BaseURL\+"([^"]+)", wrapper\.(\w+)\)`)

// generatedRoutes maps "METHOD path" to the generated method name, read from api.gen.go.
func generatedRoutes(t *testing.T) map[string]string {
	t.Helper()
	src, err := os.ReadFile("api.gen.go")
	if err != nil {
		t.Fatalf("read api.gen.go: %v", err)
	}
	routes := map[string]string{}
	for _, m := range routeRE.FindAllStringSubmatch(string(src), -1) {
		key := strings.ToUpper(m[1]) + " " + m[2]
		if prev, dup := routes[key]; dup {
			t.Errorf("route %s registered twice (%s, %s)", key, prev, m[3])
		}
		routes[key] = m[3]
	}
	return routes
}

// TestEveryOperationGenerated maps each operation of the document, by path and
// method, to exactly one generated method, and keys the result by the
// operationId exactly as the contract writes it. The contract is read from
// api/openapi.yaml: the embedded spec (GetSwagger) carries the generator's
// rewritten, upper-case operationIds, not the contract's.
func TestEveryOperationGenerated(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatalf("load api/openapi.yaml: %v", err)
	}
	iface := reflect.TypeFor[StrictServerInterface]()
	routes := generatedRoutes(t)

	byOperationID := map[string]string{}
	methodOwner := map[string]string{}
	seen := map[string]bool{}
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			key := strings.ToUpper(method) + " " + path
			seen[key] = true
			id := op.OperationID
			if id == "" {
				t.Errorf("%s has no operationId", key)
				continue
			}
			name, ok := routes[key]
			if !ok {
				t.Errorf("%s (%s): no generated route", key, id)
				continue
			}
			if _, ok := iface.MethodByName(name); !ok {
				t.Errorf("%s (%s): StrictServerInterface has no method %s", key, id, name)
			}
			if owner, dup := methodOwner[name]; dup {
				t.Errorf("method %s serves both %s and %s", name, owner, id)
			}
			methodOwner[name] = id
			if _, dup := byOperationID[id]; dup {
				t.Errorf("operationId %s used twice", id)
			}
			byOperationID[id] = name
		}
	}
	for key, name := range routes {
		if !seen[key] {
			t.Errorf("generated route %s (%s) is not in the document", key, name)
		}
	}
	if len(byOperationID) != 70 {
		t.Errorf("operations = %d, want 70", len(byOperationID))
	}
	if iface.NumMethod() != 70 {
		t.Errorf("StrictServerInterface has %d methods, want 70", iface.NumMethod())
	}
	// The keys are the contract's operationIds as written, not the generated names.
	if got := byOperationID["createChannel"]; got != "CreateChannel" {
		t.Errorf(`byOperationID["createChannel"] = %q, want "CreateChannel"`, got)
	}
}
