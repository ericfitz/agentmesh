// Package reqjson checks and normalizes JSON request bodies against their
// OpenAPI schemas: member names (api-05, api-07), normalization (api-04),
// byte bounds (api-08) and JSON Merge Patch (api-04).
//
// A member is named by its path: "acl[1].group". The walkers descend
// through an object's properties and an array's items; a map (an object
// schema without properties, such as metadata and context) is governed by its
// own schema and is not descended for names or normalization.
package reqjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/ericfitz/agentmesh/internal/problem"
)

// Reasons of a member error.
const (
	ReasonUnknown = "unknown"
	ReasonTooLong = "too_long"
)

// Decode decodes raw as one JSON object, numbers kept as json.Number. A
// literal null, any other JSON value and trailing data are refused.
func Decode(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("reqjson: data after the JSON value")
	}
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return nil, errors.New("reqjson: not a JSON object")
	}
	return m, nil
}

func isMap(s *openapi3.Schema) bool {
	return s != nil && len(s.Properties) == 0 && s.Type.Includes("object")
}

func prop(s *openapi3.Schema, name string) *openapi3.Schema {
	if s == nil {
		return nil
	}
	if r := s.Properties[name]; r != nil {
		return r.Value
	}
	return nil
}

func items(s *openapi3.Schema) *openapi3.Schema {
	if s == nil || s.Items == nil {
		return nil
	}
	return s.Items.Value
}

func join(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

// MemberPath names the value at pointer (JSON pointer tokens) inside a body
// of schema s: properties are joined with ".", array items as "[i]", and the
// path stops at a map member or at a token the schema does not define.
func MemberPath(s *openapi3.Schema, pointer []string) string {
	path := ""
	for _, tok := range pointer {
		switch {
		case isMap(s):
			return path
		case len(s.Properties) > 0:
			p := prop(s, tok)
			if p == nil {
				return path
			}
			path, s = join(path, tok), p
		case s.Items != nil:
			if _, err := strconv.Atoi(tok); err != nil {
				return path
			}
			path, s = path+"["+tok+"]", items(s)
		default:
			return path
		}
		if s == nil {
			return path
		}
	}
	return path
}

// CheckNames lists every member of raw, as sent, that its object's schema
// does not define, sorted by path. Server-managed members are simply ones
// the schema does not define (api-07). A body that is not a JSON object
// yields nothing: that is the body check's to refuse.
func CheckNames(s *openapi3.Schema, raw []byte) []problem.MemberError {
	m, err := Decode(raw)
	if err != nil {
		return nil
	}
	var out []problem.MemberError
	checkNames(s, m, "", &out)
	return Sorted(out)
}

func checkNames(s *openapi3.Schema, v any, path string, out *[]problem.MemberError) {
	if s == nil {
		return
	}
	switch v := v.(type) {
	case map[string]any:
		if isMap(s) {
			return
		}
		for k, x := range v {
			p := prop(s, k)
			if p == nil {
				*out = append(*out, problem.MemberError{Member: join(path, k), Reason: ReasonUnknown})
				continue
			}
			checkNames(p, x, join(path, k), out)
		}
	case []any:
		for i, x := range v {
			checkNames(items(s), x, path+"["+strconv.Itoa(i)+"]", out)
		}
	}
}

// Sorted returns errs sorted by member and reason, without duplicates; nil
// when empty.
func Sorted(errs []problem.MemberError) []problem.MemberError {
	if len(errs) == 0 {
		return nil
	}
	slices.SortFunc(errs, func(a, b problem.MemberError) int {
		if c := strings.Compare(a.Member, b.Member); c != 0 {
			return c
		}
		return strings.Compare(a.Reason, b.Reason)
	})
	return slices.Compact(errs)
}
