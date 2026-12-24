package oauth

import (
	"context"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/middleware/reqjson"
	"github.com/ericfitz/agentmesh/internal/name"
)

type jsonSchema struct {
	fields map[string]jsonField
}

type jsonField struct {
	maxBytes int         // if > 0 and value is a string, len(s) <= maxBytes
	maxItems int         // if > 0 and value is a JSON array, len(arr) <= maxItems
	object   *jsonSchema // if non-nil and value is a JSON object, check its member names against this schema
	arrayObj *jsonSchema // if non-nil and value is a JSON array, check each JSON object element against this schema
}

// onCheckJSONTree is an optional test hook invoked when checkJSONTree runs.
var onCheckJSONTree func()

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
			"keys": {arrayObj: jwkSchema, maxItems: 10},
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
//   - name.ValidLine on every member name and string value (glossary-01, glossary-02);
//   - no two member names in one JSON object are equal under Unicode case folding
//     (strings.EqualFold), preventing encoding/json case-insensitive shadowing.
func checkJSONTree(v any) bool {
	if onCheckJSONTree != nil {
		onCheckJSONTree()
	}
	switch x := v.(type) {
	case string:
		return name.ValidLine(x)
	case map[string]any:
		seen := make([]string, 0, len(x))
		for k, val := range x {
			if !name.ValidLine(k) || !checkJSONTree(val) {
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
		if val == nil {
			continue
		}
		switch {
		case spec.object != nil:
			sub, isObj := val.(map[string]any)
			if !isObj || !checkJSONSchema(sub, spec.object) {
				return false
			}
		case spec.arrayObj != nil:
			arr, isArr := val.([]any)
			if !isArr || (spec.maxItems > 0 && len(arr) > spec.maxItems) {
				return false
			}
			for _, elem := range arr {
				sub, isObj := elem.(map[string]any)
				if !isObj || !checkJSONSchema(sub, spec.arrayObj) {
					return false
				}
			}
		default:
			switch x := val.(type) {
			case map[string]any, []any:
				return false
			case string:
				if spec.maxBytes > 0 && len(x) > spec.maxBytes {
					return false
				}
			}
		}
	}
	return true
}

// parseJSONObject parses raw as one JSON object of valid UTF-8 with no
// duplicate member name at any depth and nothing after it. Numbers stay
// json.Number. CheckDuplicates stops without an answer at a syntax error or
// past its depth, inputs Decode refuses: the two belong together.
func parseJSONObject(raw []byte) (map[string]any, bool) {
	if !utf8.Valid(raw) || reqjson.CheckDuplicates(raw) != nil {
		return nil, false
	}
	m, err := reqjson.Decode(raw)
	return m, err == nil
}

// checkJSONObject verifies body is valid UTF-8 holding exactly one JSON object
// with no duplicate or case-folded duplicate member names, no trailing tokens,
// valid line strings (glossary-01, glossary-02), and exact allowed member names
// and byte bounds at every object depth. Refusals are 400 invalid_client_metadata.
//
// Schema allowlist checks run before checkJSONTree so an object packed with
// unknown keys is refused on the first offending member after parsing, keeping
// rejection linear in body bytes (~1.4 ms at 64 KiB) instead of running the
// pairwise case-fold loop.
func checkJSONObject(body []byte, schema *jsonSchema) *Error {
	m, ok := parseJSONObject(body)
	if !ok || !checkJSONSchema(m, schema) || !checkJSONTree(m) {
		return InvalidClientMetadata()
	}
	return nil
}

// DecodeBody decodes the registration or client-update body of ctx's request
// into dst. The decoder middleware put it there after checkJSONObject; a
// request that did not pass through the middleware has none and is refused.
func DecodeBody(ctx context.Context, dst any) *Error {
	return decodeChecked(body(ctx), dst)
}

// DecodeJWKS checks a key set from outside a request (the host's --jwks-file)
// as strictly as the jwks member of a registration, and decodes it into dst.
func DecodeJWKS(raw []byte, dst *api.Jwks) *Error {
	if oerr := checkJSONObject(raw, jwksSchema); oerr != nil {
		return oerr
	}
	return decodeChecked(raw, dst)
}

// decodeChecked decodes bytes checkJSONObject has accepted.
func decodeChecked(raw []byte, dst any) *Error {
	if err := json.Unmarshal(raw, dst); err != nil {
		return InvalidClientMetadata()
	}
	return nil
}
