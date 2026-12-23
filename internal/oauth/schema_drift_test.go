package oauth

import (
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/api"
)

func jsonSchemaLimits(s *jsonSchema) (maxBytes, maxItems map[string]int) {
	maxBytes = make(map[string]int, len(s.fields))
	maxItems = make(map[string]int, len(s.fields))
	for k, spec := range s.fields {
		maxBytes[k] = spec.maxBytes
		maxItems[k] = spec.maxItems
	}
	return maxBytes, maxItems
}

func TestOAuthAllowlistsMatchOpenAPI(t *testing.T) {
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatalf("api.GetSpec: %v", err)
	}

	regBytes, regItems := jsonSchemaLimits(registerJSONSchema)
	updBytes, updItems := jsonSchemaLimits(updateJSONSchema)
	jwksBytes, jwksItems := jsonSchemaLimits(jwksSchema)
	jwkBytes, jwkItems := jsonSchemaLimits(jwkSchema)

	// JSON schemas and form allowlists must stay in lockstep with both
	// generated Go structs and api/openapi.yaml component properties + bounds.
	cases := []struct {
		kind         string
		name         string
		allowed      map[string]int
		maxItems     map[string]int
		structTyp    reflect.Type
		enumFallback bool
	}{
		{"json", "RegistrationRequest", regBytes, regItems, reflect.TypeFor[api.RegistrationRequest](), false},
		{"json", "ClientUpdateRequest", updBytes, updItems, reflect.TypeFor[api.ClientUpdateRequest](), false},
		{"json", "Jwks", jwksBytes, jwksItems, reflect.TypeFor[api.Jwks](), false},
		{"json", "Jwk", jwkBytes, jwkItems, reflect.TypeFor[api.Jwk](), false},
		{"form", "TokenRequest", tokenFormAllowed, nil, reflect.TypeFor[api.TokenRequest](), true},
		{"form", "RevocationRequest", revokeFormAllowed, nil, reflect.TypeFor[api.RevocationRequest](), true},
	}
	for _, tc := range cases {
		t.Run(tc.kind+"/"+tc.name, func(t *testing.T) {
			ref := doc.Components.Schemas[tc.name]
			if ref == nil || ref.Value == nil {
				t.Fatalf("OpenAPI schema %q missing", tc.name)
			}
			specProps := ref.Value.Properties
			structFields := structFieldTypes(tc.structTyp)

			if !maps.EqualFunc(tc.allowed, structFields, func(int, reflect.Type) bool { return true }) {
				t.Fatalf("%s allowlist keys diverge from generated struct tags", tc.name)
			}
			if len(tc.allowed) != len(specProps) {
				t.Fatalf("%s allowlist count = %d, OpenAPI property count = %d", tc.name, len(tc.allowed), len(specProps))
			}
			for propName, propRef := range specProps {
				gotMax, ok := tc.allowed[propName]
				if !ok {
					t.Errorf("OpenAPI property %q missing from %s allowlist", propName, tc.name)
					continue
				}
				if propRef == nil || propRef.Value == nil {
					t.Fatalf("OpenAPI property %s.%s has nil schema", tc.name, propName)
				}
				if tc.maxItems != nil {
					gotItems := tc.maxItems[propName]
					if propRef.Value.MaxItems != nil {
						if gotItems < 0 || uint64(gotItems) != *propRef.Value.MaxItems {
							t.Errorf("%s.%s maxItems = %d, OpenAPI maxItems = %d", tc.name, propName, gotItems, *propRef.Value.MaxItems)
						}
					} else if gotItems != 0 {
						t.Errorf("%s.%s maxItems = %d, OpenAPI declares no maxItems", tc.name, propName, gotItems)
					}
				}
				if propRef.Value.MaxLength != nil {
					if gotMax < 0 || uint64(gotMax) != *propRef.Value.MaxLength {
						t.Errorf("%s.%s maxBytes = %d, OpenAPI maxLength = %d", tc.name, propName, gotMax, *propRef.Value.MaxLength)
					}
					continue
				}
				if !tc.enumFallback {
					if gotMax != 0 {
						t.Errorf("%s.%s maxBytes = %d, OpenAPI declares no maxLength", tc.name, propName, gotMax)
					}
					continue
				}
				// Form enum-only fields without maxLength must declare a nonempty
				// string enum and carry a positive cap >= every enum value.
				if gotMax <= 0 {
					t.Errorf("%s.%s form maxBytes = %d, want > 0", tc.name, propName, gotMax)
				}
				stringEnums := 0
				for _, ev := range propRef.Value.Enum {
					if s, ok := ev.(string); ok {
						stringEnums++
						if len(s) > gotMax {
							t.Errorf("%s.%s enum value %q (len %d) exceeds form maxBytes %d", tc.name, propName, s, len(s), gotMax)
						}
					}
				}
				if stringEnums == 0 {
					t.Errorf("%s.%s declares neither maxLength nor string enum values", tc.name, propName)
				}
			}
		})
	}
}

func packedUnknownKeysObject(n int) []byte {
	var b strings.Builder
	b.Grow(n * 12)
	b.WriteByte('{')
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"k%d":1`, i)
	}
	b.WriteByte('}')
	return []byte(b.String())
}

func TestCheckJSONObject_AcceptsValidRegistrationAndUpdate(t *testing.T) {
	const jwk = `{"kty":"OKP","crv":"Ed25519","alg":"EdDSA","kid":"key-1","x":"11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo"}`
	tenKeys := strings.Repeat(jwk+",", 9) + jwk
	regBody := []byte(`{"client_name":"agent-1","token_endpoint_auth_method":"private_key_jwt","jwks":{"keys":[` + tenKeys + `]}}`)
	if oerr := checkJSONObject(regBody, registerJSONSchema); oerr != nil {
		t.Fatalf("checkJSONObject(valid register, 10 keys) = %+v, want nil", oerr)
	}
	updBody := []byte(`{"client_id":"agent-1","client_name":"agent-1","token_endpoint_auth_method":"private_key_jwt","jwks":{"keys":[` + jwk + `]}}`)
	if oerr := checkJSONObject(updBody, updateJSONSchema); oerr != nil {
		t.Fatalf("checkJSONObject(valid update) = %+v, want nil", oerr)
	}
}

func TestCheckJSONSchema_RejectsBeforeTreeScan(t *testing.T) {
	var treeCalls int
	prev := onCheckJSONTree
	onCheckJSONTree = func() { treeCalls++ }
	t.Cleanup(func() { onCheckJSONTree = prev })

	packed := string(packedUnknownKeysObject(500))
	cases := map[string]string{
		"top-level packed unknown keys":   packed,
		"object in scalar client_name":    `{"client_name":` + packed + `}`,
		"array in scalar client_name":     `{"client_name":["a","b"]}`,
		"array in object jwks":            `{"client_name":"a","jwks":["bad"]}`,
		"object in array jwks.keys":       `{"client_name":"a","jwks":{"keys":{"a":1}}}`,
		"scalar in array jwks.keys":       `{"client_name":"a","jwks":{"keys":["bad"]}}`,
		"packed unknown keys in jwks.key": `{"client_name":"a","jwks":{"keys":[` + packed + `]}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			treeCalls = 0
			if oerr := checkJSONObject([]byte(body), registerJSONSchema); oerr == nil || oerr.Status != http.StatusBadRequest || oerr.Code != "invalid_client_metadata" {
				t.Fatalf("checkJSONObject(%s) = %+v, want 400 invalid_client_metadata", name, oerr)
			}
			if treeCalls != 0 {
				t.Fatalf("checkJSONObject(%s) invoked checkJSONTree %d times before schema rejection", name, treeCalls)
			}
			var dst api.RegistrationRequest
			if oerr := DecodeJSON([]byte(body), &dst); oerr == nil || oerr.Status != http.StatusBadRequest || oerr.Code != "invalid_client_metadata" {
				t.Fatalf("DecodeJSON(%s) = %+v, want 400 invalid_client_metadata", name, oerr)
			}
			if treeCalls != 0 {
				t.Fatalf("DecodeJSON(%s) invoked checkJSONTree %d times before struct-key rejection", name, treeCalls)
			}
		})
	}

	t.Run("jwks.keys over maxItems", func(t *testing.T) {
		treeCalls = 0
		eleven := `{"client_name":"a","jwks":{"keys":[` + strings.Repeat("{},", 10) + `{}]}}`
		if oerr := checkJSONObject([]byte(eleven), registerJSONSchema); oerr == nil || oerr.Status != http.StatusBadRequest || oerr.Code != "invalid_client_metadata" {
			t.Fatalf("checkJSONObject(11 keys) = %+v, want 400 invalid_client_metadata", oerr)
		}
		if treeCalls != 0 {
			t.Fatalf("checkJSONObject(11 keys) invoked checkJSONTree %d times before maxItems rejection", treeCalls)
		}
	})
}

func BenchmarkCheckJSONObject_PackedUnknownKeys(b *testing.B) {
	// ~64 KiB body packed with short unknown keys (~5,000 members).
	topLevel := packedUnknownKeysObject(5000)
	nestedScalar := []byte(`{"client_name":` + string(topLevel) + `}`)
	b.Run("top_level_checkJSONObject", func(b *testing.B) {
		for b.Loop() {
			if err := checkJSONObject(topLevel, registerJSONSchema); err == nil {
				b.Fatal("expected refusal")
			}
		}
	})
	b.Run("nested_scalar_checkJSONObject", func(b *testing.B) {
		for b.Loop() {
			if err := checkJSONObject(nestedScalar, registerJSONSchema); err == nil {
				b.Fatal("expected refusal")
			}
		}
	})
	b.Run("top_level_DecodeJSON", func(b *testing.B) {
		for b.Loop() {
			var dst api.RegistrationRequest
			if err := DecodeJSON(topLevel, &dst); err == nil {
				b.Fatal("expected refusal")
			}
		}
	})
}
