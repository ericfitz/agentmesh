package middleware

import (
	"reflect"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/ericfitz/agentmesh/internal/problem"
)

// A root-level body error has no member path: it is named "(body)".
func TestBodyErrors_Root(t *testing.T) {
	s := &openapi3.Schema{Type: &openapi3.Types{"object"}}
	got := bodyErrors(s, map[string]any{}, &openapi3.SchemaError{SchemaField: "type"})
	if want := []problem.MemberError{{Member: MemberBody, Reason: "wrong_type"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
}
