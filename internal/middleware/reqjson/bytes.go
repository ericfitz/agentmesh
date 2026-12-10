package reqjson

import (
	"strconv"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/ericfitz/agentmesh/internal/problem"
)

// ByteBounds lists every string of body whose length in bytes exceeds its
// schema's maxLength (api-08; the document states each byte bound as the
// maxLength of its string). A map's keys (propertyNames) and values are
// bounded too, and named by the map member. A body that is not a JSON
// object yields nothing.
func ByteBounds(s *openapi3.Schema, body []byte) []problem.MemberError {
	m, err := Decode(body)
	if err != nil {
		return nil
	}
	var out []problem.MemberError
	byteBounds(s, m, "", false, &out)
	return Sorted(out)
}

func overBound(s *openapi3.Schema, v string) bool {
	return s != nil && s.MaxLength != nil && uint64(len(v)) > *s.MaxLength
}

// byteBounds walks v; inMap names every error by path, the map member.
func byteBounds(s *openapi3.Schema, v any, path string, inMap bool, out *[]problem.MemberError) {
	if s == nil {
		return
	}
	switch v := v.(type) {
	case string:
		if overBound(s, v) {
			*out = append(*out, problem.MemberError{Member: path, Reason: ReasonTooLong})
		}
	case map[string]any:
		if isMap(s) {
			var names, values *openapi3.Schema
			if s.PropertyNames != nil {
				names = s.PropertyNames.Value
			}
			if s.AdditionalProperties.Schema != nil {
				values = s.AdditionalProperties.Schema.Value
			}
			for k, x := range v {
				if overBound(names, k) {
					*out = append(*out, problem.MemberError{Member: path, Reason: ReasonTooLong})
				}
				byteBounds(values, x, path, true, out)
			}
			return
		}
		for k, x := range v {
			p := path
			if !inMap {
				p = join(path, k)
			}
			byteBounds(prop(s, k), x, p, inMap, out)
		}
	case []any:
		for i, x := range v {
			p := path
			if !inMap {
				p = path + "[" + strconv.Itoa(i) + "]"
			}
			byteBounds(items(s), x, p, inMap, out)
		}
	}
}
