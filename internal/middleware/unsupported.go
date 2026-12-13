package middleware

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// Unsupported holds the inputs of implemented operations that the server
// does not implement (api-13), checked against the document when built,
// with each answer built once from the table alone.
type Unsupported struct {
	byOp map[string][]unsupportedRule
}

type unsupportedRule struct {
	in, name string
	array    string   // "" for a top-level member; else the array a nested "<array>[].<member>" names
	member   string   // the member of each element, when array is set
	values   []string // empty: the member or parameter itself
	answers  []*problem.Error
}

// NewUnsupported checks list against the operations: each entry's
// operation must be implemented and not an OAuth endpoint, In must be
// "body" or "query", its member or parameter must be one the operation's
// schema defines, and each value one that schema's enum lists (for an array
// member, its items' enum). The first bad entry is refused, named.
//
// A body Name has one nested form, "<array>[].<member>": the body's array
// member and a member of its elements, one level deep. It matches when any
// element's member is present (no Values), or equals or contains (when it is
// an array) one of Values, and the 501 names the input as written.
func NewUnsupported(list []opmeta.Input, implemented map[string]bool, table *opmeta.Table) (*Unsupported, error) {
	u := &Unsupported{byOp: map[string][]unsupportedRule{}}
	for _, in := range list {
		name := fmt.Sprintf("%s %s %s %v", in.Operation, in.In, in.Name, in.Values)
		op, ok := table.ByID(in.Operation)
		if !ok || !implemented[in.Operation] {
			return nil, fmt.Errorf("unsupported input %s: the operation is not implemented", name)
		}
		if op.OAuth {
			return nil, fmt.Errorf("unsupported input %s: an OAuth endpoint", name)
		}
		rule := unsupportedRule{in: in.In, name: in.Name, values: slices.Clone(in.Values)}
		var s *openapi3.Schema
		switch in.In {
		case "body":
			rule.array, rule.member = splitNested(in.Name)
			if rule.array != "" {
				s = nestedMember(op, rule.array, rule.member)
			} else {
				s = bodyMember(op, in.Name)
			}
		case "query":
			for _, p := range op.Spec.Parameters {
				if p.Value != nil && p.Value.In == openapi3.ParameterInQuery && p.Value.Name == in.Name && p.Value.Schema != nil {
					s = p.Value.Schema.Value
				}
			}
		default:
			return nil, fmt.Errorf("unsupported input %s: In must be body or query", name)
		}
		if s == nil {
			return nil, fmt.Errorf("unsupported input %s: the operation defines no such member or parameter", name)
		}
		if len(in.Values) == 0 {
			rule.answers = []*problem.Error{problem.NotImplementedInput(op.Name, in.Name, "")}
		}
		for _, v := range in.Values {
			enum := s.Enum
			if s.Items != nil && s.Items.Value != nil && len(enum) == 0 {
				enum = s.Items.Value.Enum
			}
			if !slices.Contains(enum, any(v)) {
				return nil, fmt.Errorf("unsupported input %s: the value %s is not in the enum", name, v)
			}
			rule.answers = append(rule.answers, problem.NotImplementedInput(op.Name, in.Name, v))
		}
		u.byOp[in.Operation] = append(u.byOp[in.Operation], rule)
	}
	return u, nil
}

// splitNested splits "<array>[].<member>"; array is "" when name is not of
// that form (or either half is empty).
func splitNested(name string) (array, member string) {
	a, m, ok := strings.Cut(name, "[].")
	if !ok || a == "" || m == "" {
		return "", ""
	}
	return a, m
}

// nestedMember is the schema of member in the elements of the body's array
// member array, or nil when the body has no such array or its elements
// define no such member.
func nestedMember(op *opmeta.Op, array, member string) *openapi3.Schema {
	a := bodyMember(op, array)
	if a == nil || !a.Type.Is("array") || a.Items == nil || a.Items.Value == nil {
		return nil
	}
	if r := a.Items.Value.Properties[member]; r != nil {
		return r.Value
	}
	return nil
}

// bodyMember is the schema of a top-level member of op's JSON body, or nil.
func bodyMember(op *opmeta.Op, name string) *openapi3.Schema {
	if op.Spec.RequestBody == nil || op.Spec.RequestBody.Value == nil {
		return nil
	}
	for _, mt := range op.Spec.RequestBody.Value.Content {
		if mt.Schema != nil && mt.Schema.Value != nil {
			if r := mt.Schema.Value.Properties[name]; r != nil {
				return r.Value
			}
		}
	}
	return nil
}

// check returns the answer to the first listed input the request carries,
// judged on the request as sent: a listed member or parameter that is
// present, whatever its value, or a listed value of one. body is nil for a
// request without one.
func (u *Unsupported) check(opID string, query url.Values, body map[string]any) *problem.Error {
	if u == nil {
		return nil
	}
	for _, r := range u.byOp[opID] {
		var present bool
		var sent []string
		switch {
		case r.in == "query":
			sent, present = query[r.name]
		case r.array != "":
			elems, _ := body[r.array].([]any)
			for _, e := range elems {
				m, _ := e.(map[string]any)
				v, ok := m[r.member]
				if ok {
					present = true
					sent = append(sent, scalars(v)...)
				}
			}
		default:
			var v any
			v, present = body[r.name]
			sent = scalars(v)
		}
		if !present {
			continue
		}
		if len(r.values) == 0 {
			return r.answers[0]
		}
		for i, v := range r.values {
			if slices.Contains(sent, v) {
				return r.answers[i]
			}
		}
	}
	return nil
}

// scalars is the strings a body value holds: the string itself, or the
// strings of an array.
func scalars(v any) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	case []any:
		var out []string
		for _, e := range t {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
