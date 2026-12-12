package middleware

import (
	"fmt"
	"net/url"
	"slices"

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
	values   []string // empty: the member or parameter itself
	answers  []*problem.Error
}

// NewUnsupported checks list against the operations: each entry's
// operation must be implemented and not an OAuth endpoint, In must be
// "body" or "query", its member or parameter must be one the operation's
// schema defines, and each value one that schema's enum lists. The first
// bad entry is refused, named.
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
		var s *openapi3.Schema
		switch in.In {
		case "body":
			s = bodyMember(op, in.Name)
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
		rule := unsupportedRule{in: in.In, name: in.Name, values: slices.Clone(in.Values)}
		if len(in.Values) == 0 {
			rule.answers = []*problem.Error{problem.NotImplementedInput(op.Name, in.Name, "")}
		}
		for _, v := range in.Values {
			if !slices.Contains(s.Enum, any(v)) {
				return nil, fmt.Errorf("unsupported input %s: the value %s is not in the enum", name, v)
			}
			rule.answers = append(rule.answers, problem.NotImplementedInput(op.Name, in.Name, v))
		}
		u.byOp[in.Operation] = append(u.byOp[in.Operation], rule)
	}
	return u, nil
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
		switch r.in {
		case "query":
			sent, present = query[r.name]
		case "body":
			var v any
			v, present = body[r.name]
			if s, ok := v.(string); ok {
				sent = []string{s}
			}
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
