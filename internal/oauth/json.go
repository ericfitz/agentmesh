package oauth

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/ericfitz/agentmesh/internal/middleware/reqjson"
)

type jsonSchema struct {
	fields map[string]jsonField
}

type jsonField struct {
	maxBytes int         // if > 0 and value is a string, len(s) <= maxBytes
	object   *jsonSchema // if non-nil and value is a JSON object, check its member names against this schema
	arrayObj *jsonSchema // if non-nil and value is a JSON array, check each JSON object element against this schema
}

var (
	jwkSchema = &jsonSchema{
		fields: map[string]jsonField{
			"kty": {},
			"crv": {},
			"alg": {},
			"kid": {maxBytes: 128},
			"x":   {maxBytes: 128},
			"y":   {maxBytes: 128},
		},
	}
	jwksSchema = &jsonSchema{
		fields: map[string]jsonField{
			"keys": {arrayObj: jwkSchema},
		},
	}
	registerJSONSchema = &jsonSchema{
		fields: map[string]jsonField{
			"client_name":                {maxBytes: 63},
			"token_endpoint_auth_method": {},
			"jwks":                       {object: jwksSchema},
		},
	}
	updateJSONSchema = &jsonSchema{
		fields: map[string]jsonField{
			"client_id":                  {maxBytes: 63},
			"client_name":                {maxBytes: 63},
			"token_endpoint_auth_method": {},
			"jwks":                       {object: jwksSchema},
		},
	}
)

// checkJSONTree walks every JSON value recursively and enforces:
//   - ValidLine on every member name and string value (glossary-01, glossary-02);
//   - no two member names in one JSON object are equal under Unicode case folding
//     (strings.EqualFold), preventing encoding/json case-insensitive shadowing.
func checkJSONTree(v any) bool {
	switch x := v.(type) {
	case string:
		return ValidLine(x)
	case map[string]any:
		seen := make([]string, 0, len(x))
		for k, val := range x {
			if !ValidLine(k) || !checkJSONTree(val) {
				return false
			}
			for _, prev := range seen {
				if strings.EqualFold(prev, k) {
					return false
				}
			}
			seen = append(seen, k)
		}
	case []any:
		for _, elem := range x {
			if !checkJSONTree(elem) {
				return false
			}
		}
	}
	return true
}

func checkJSONSchema(m map[string]any, s *jsonSchema) bool {
	for k, val := range m {
		spec, ok := s.fields[k]
		if !ok {
			return false
		}
		if spec.maxBytes > 0 {
			if str, isStr := val.(string); isStr && len(str) > spec.maxBytes {
				return false
			}
		}
		if spec.object != nil {
			if sub, isObj := val.(map[string]any); isObj {
				if !checkJSONSchema(sub, spec.object) {
					return false
				}
			}
		}
		if spec.arrayObj != nil {
			if arr, isArr := val.([]any); isArr {
				for _, elem := range arr {
					if sub, isObj := elem.(map[string]any); isObj {
						if !checkJSONSchema(sub, spec.arrayObj) {
							return false
						}
					}
				}
			}
		}
	}
	return true
}

func structFieldTypes(t reflect.Type) map[string]reflect.Type {
	out := make(map[string]reflect.Type, t.NumField())
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" {
			if f.Anonymous {
				ft := f.Type
				if ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if ft.Kind() == reflect.Struct {
					for k, v := range structFieldTypes(ft) {
						out[k] = v
					}
					continue
				}
			}
			name = f.Name
		}
		out[name] = f.Type
	}
	return out
}

// checkStructKeys verifies that every JSON object member name matches the exact
// (case-sensitive) json tag name of a field on the corresponding Go struct at
// every depth, refusing ASCII/Unicode case variants that encoding/json would
// otherwise bind silently even with DisallowUnknownFields.
func checkStructKeys(v any, t reflect.Type) bool {
	if v == nil || t == nil {
		return true
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct:
		m, ok := v.(map[string]any)
		if !ok {
			return true
		}
		fields := structFieldTypes(t)
		for k, val := range m {
			ft, ok := fields[k]
			if !ok {
				return false
			}
			if !checkStructKeys(val, ft) {
				return false
			}
		}
	case reflect.Slice, reflect.Array:
		arr, ok := v.([]any)
		if !ok {
			return true
		}
		for _, elem := range arr {
			if !checkStructKeys(elem, t.Elem()) {
				return false
			}
		}
	case reflect.Map:
		m, ok := v.(map[string]any)
		if !ok {
			return true
		}
		for _, val := range m {
			if !checkStructKeys(val, t.Elem()) {
				return false
			}
		}
	}
	return true
}

// checkJSONObject verifies body is valid UTF-8 holding exactly one JSON object
// with no duplicate or case-folded duplicate member names, no trailing tokens,
// valid line strings (glossary-01, glossary-02), and (when schema is non-nil)
// exact allowed member names and byte bounds at every object depth. Refusals
// are 400 invalid_client_metadata.
func checkJSONObject(body []byte, schema *jsonSchema) (map[string]any, *Error) {
	if len(body) == 0 || !utf8.Valid(body) {
		return nil, InvalidClientMetadata()
	}
	if errs := reqjson.CheckDuplicates(body); errs != nil {
		return nil, InvalidClientMetadata()
	}
	m, err := reqjson.Decode(body)
	if err != nil || m == nil {
		return nil, InvalidClientMetadata()
	}
	if !checkJSONTree(m) {
		return nil, InvalidClientMetadata()
	}
	if schema != nil {
		if !checkJSONSchema(m, schema) {
			return nil, InvalidClientMetadata()
		}
	} else {
		for _, field := range []string{"client_name", "client_id"} {
			if s, ok := m[field].(string); ok && len(s) > 63 {
				return nil, InvalidClientMetadata()
			}
		}
	}
	return m, nil
}

// DecodeJSON strictly decodes a registration or client-update JSON object body
// into dst. Unknown members, case-variant member names, exact or case-folded
// duplicate members, trailing values, non-object JSON, invalid UTF-8, NULs, and
// control/bidi characters are refused with 400 invalid_client_metadata.
func DecodeJSON(body []byte, dst any) *Error {
	m, oerr := checkJSONObject(body, nil)
	if oerr != nil {
		return oerr
	}
	if !checkStructKeys(m, reflect.TypeOf(dst)) {
		return InvalidClientMetadata()
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return InvalidClientMetadata()
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return InvalidClientMetadata()
	}
	return nil
}
