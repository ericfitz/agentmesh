package reqjson

import (
	"bytes"
	"encoding/json"
	"slices"

	"github.com/getkin/kin-openapi/openapi3"
)

// Normalize applies api-04 to raw, a JSON object of schema s whose names
// are already checked: a member whose value is "" becomes null, and an
// empty array becomes null unless its path is in keepEmpty (member paths
// with "[]" for array items: "acl", "entries[].permissions"). Then, outside
// a merge patch, a null member is removed. In a merge patch (mergePatch) a
// null member is kept, except inside an array's items, which replace whole.
// Map members (metadata, context) are not descended.
func Normalize(s *openapi3.Schema, raw []byte, mergePatch bool, keepEmpty []string) ([]byte, error) {
	m, err := Decode(raw)
	if err != nil {
		return nil, err
	}
	normalizeObject(s, m, "", mergePatch, keepEmpty)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func normalizeObject(s *openapi3.Schema, m map[string]any, path string, keepNull bool, keepEmpty []string) {
	if s == nil || isMap(s) {
		return
	}
	for k, v := range m {
		p := prop(s, k)
		member := join(path, k)
		switch x := v.(type) {
		case string:
			if x == "" {
				v = nil
			}
		case []any:
			if len(x) == 0 && !slices.Contains(keepEmpty, member) {
				v = nil
			}
			for _, e := range x {
				if o, ok := e.(map[string]any); ok {
					normalizeObject(items(p), o, member+"[]", false, keepEmpty)
				}
			}
		case map[string]any:
			normalizeObject(p, x, member, keepNull, keepEmpty)
		}
		if v == nil && !keepNull {
			delete(m, k)
			continue
		}
		m[k] = v
	}
}
