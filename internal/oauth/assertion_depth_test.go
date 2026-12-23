package oauth

import (
	"strings"
	"testing"
)

func TestAssertionObject_DepthAndDuplicates(t *testing.T) {
	nested := func(n int) string { return `{"a":` + strings.Repeat("[", n) + strings.Repeat("]", n) + `}` }
	for raw, want := range map[string]bool{
		nested(maxAssertionJSONDepth):     true,
		nested(maxAssertionJSONDepth + 1): false,
		`{"a":{"b":1,"b":2}}`:             false,
		`{"a":1}{}`:                       false,
	} {
		if _, ok := parseAssertionObject([]byte(raw)); ok != want {
			t.Errorf("parseAssertionObject(%s) = %v, want %v", raw, ok, want)
		}
	}
}
