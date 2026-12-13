package opmeta

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// ADR 0005 facts about the OpenAPI document (Task C.1 of the part 2 plan).

func operationByID(t *testing.T, doc *openapi3.T, id string) *openapi3.Operation {
	t.Helper()
	for _, item := range doc.Paths.Map() {
		for _, op := range item.Operations() {
			// The embedded document capitalizes the first letter (SnakeName handles both).
			if strings.EqualFold(op.OperationID, id) {
				return op
			}
		}
	}
	t.Fatalf("no operation %s", id)
	return nil
}

func TestSpec_SignInIssuersOptional(t *testing.T) {
	info := loadSpec(t).Components.Schemas["Info"].Value
	features := info.Properties["features"].Value
	if _, ok := features.Properties["sign_in_issuers"]; !ok {
		t.Fatal("Info.features has no sign_in_issuers member")
	}
	if slices.Contains(features.Required, "sign_in_issuers") {
		t.Error("Info.features requires sign_in_issuers (ADR 0005 Ambiguity 10)")
	}
}

func TestSpec_MetadataExample(t *testing.T) {
	schema := loadSpec(t).Components.Schemas["AuthorizationServerMetadata"].Value
	ex, ok := schema.Example.(map[string]any)
	if !ok {
		t.Fatalf("schema example is %T", schema.Example)
	}
	got := fmt.Sprint(ex["grant_types_supported"])
	if got != "[client_credentials]" {
		t.Errorf("grant_types_supported example %s, want [client_credentials] (ADR 0005 Decision 9)", got)
	}
	// The path example must agree with the schema example.
	op := operationByID(t, loadSpec(t), "getAuthorizationServerMetadata")
	pex := op.Responses.Status(200).Value.Content.Get("application/json").Example
	m, ok := pex.(map[string]any)
	if !ok {
		t.Fatalf("response example is %T", pex)
	}
	if got := fmt.Sprint(m["grant_types_supported"]); got != "[client_credentials]" {
		t.Errorf("response example grant_types_supported %s, want [client_credentials]", got)
	}
}

func TestSpec_LivenessHostRefusal(t *testing.T) {
	op := operationByID(t, loadSpec(t), "getLiveness")
	if op.Responses.Status(400) == nil {
		t.Error("getLiveness declares no 400 response (api-35, ADR 0005 Decision 15)")
	}
}

func TestSpec_RevokeDescription(t *testing.T) {
	desc := operationByID(t, loadSpec(t), "revokeToken").Description
	for _, bad := range []string{"registration access tokens needs client authentication", "Revoking credentials"} {
		if strings.Contains(desc, bad) {
			t.Errorf("revokeToken description still contains %q (identity-26, ADR 0005 Decision 2)", bad)
		}
	}
	for _, want := range []string{"server token", "invalid_client", "changes nothing", "spent"} {
		if !strings.Contains(desc, want) {
			t.Errorf("revokeToken description lacks %q", want)
		}
	}
}

func TestSpec_TokenDescriptionRetry(t *testing.T) {
	desc := operationByID(t, loadSpec(t), "issueToken").Description
	if !strings.Contains(desc, "new assertion") {
		t.Error("issueToken description does not say a retry signs a new assertion (ADR 0005 Decision 26)")
	}
}

var compactJWS = regexp.MustCompile(`^eyJ[A-Za-z0-9_-]*\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*$`)

func isSecretExample(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	for _, p := range []string{"amsec_", "amreg_", "amenr_", "amtok_", "amres_"} {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return compactJWS.MatchString(s)
}

func isMarked(s *openapi3.Schema) bool {
	v, ok := s.Extensions["x-secret"]
	return ok && v == true
}

// walk visits every schema reachable from s once, calling fn with the schema
// and the path that reached it.
func walk(s *openapi3.SchemaRef, path string, seen map[*openapi3.Schema]bool, fn func(*openapi3.Schema, string)) {
	if s == nil || s.Value == nil || seen[s.Value] {
		return
	}
	seen[s.Value] = true
	fn(s.Value, path)
	for name, p := range s.Value.Properties {
		walk(p, path+"."+name, seen, fn)
	}
	walk(s.Value.Items, path+"[]", seen, fn)
	for _, group := range []openapi3.SchemaRefs{s.Value.AllOf, s.Value.OneOf, s.Value.AnyOf} {
		for _, p := range group {
			walk(p, path, seen, fn)
		}
	}
	if ap := s.Value.AdditionalProperties.Schema; ap != nil {
		walk(ap, path+"{}", seen, fn)
	}
}

// secretMemberNames are the string members whose value is a secret (the Global
// Constraints' list), whatever their example shows.
var secretMemberNames = []string{"client_secret", "registration_access_token", "access_token", "token",
	"client_assertion", "subject_token", "enrollment_token", "resume_token"}

// documentRoots returns every schema of the document with a label: the
// component schemas, and every inline schema of a path (parameters, request
// and response bodies).
func documentRoots(doc *openapi3.T) map[string]*openapi3.SchemaRef {
	roots := map[string]*openapi3.SchemaRef{}
	for name, ref := range doc.Components.Schemas {
		roots["components."+name] = ref
	}
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			label := method + " " + path
			for _, prm := range append(append(openapi3.Parameters{}, item.Parameters...), op.Parameters...) {
				if prm.Value != nil {
					roots[label+" parameter "+prm.Value.Name] = prm.Value.Schema
				}
			}
			if op.RequestBody != nil && op.RequestBody.Value != nil {
				for mime, mt := range op.RequestBody.Value.Content {
					roots[label+" request "+mime] = mt.Schema
				}
			}
			for status, resp := range op.Responses.Map() {
				if resp.Value == nil {
					continue
				}
				for mime, mt := range resp.Value.Content {
					roots[label+" response "+status+" "+mime] = mt.Schema
				}
			}
		}
	}
	for name, resp := range doc.Components.Responses {
		if resp.Value == nil {
			continue
		}
		for mime, mt := range resp.Value.Content {
			roots["components.responses."+name+" "+mime] = mt.Schema
		}
	}
	return roots
}

func TestSpec_SecretMembersMarked(t *testing.T) {
	doc := loadSpec(t)
	// Every member of the whole document is marked when its example is a
	// secret, or when it is a string member named like one.
	for label, ref := range documentRoots(doc) {
		walk(ref, label, map[*openapi3.Schema]bool{}, func(s *openapi3.Schema, path string) {
			if len(s.Properties) > 0 || s.Items != nil {
				return // an object or array holds the secret, it is not one
			}
			if strings.HasPrefix(fmt.Sprint(s.Example), "rsm_") {
				t.Errorf("%s: example %v begins with rsm_; use amres_", path, s.Example)
			}
			if isSecretExample(s.Example) && !isMarked(s) {
				t.Errorf("%s: example looks like a secret but has no x-secret: true", path)
			}
		})
		walkNamed(ref, label, map[*openapi3.Schema]bool{}, func(name string, s *openapi3.Schema, path string) {
			if s.Type.Is("string") && slices.Contains(secretMemberNames, name) && !isMarked(s) {
				t.Errorf("%s: member %s is a secret but has no x-secret: true", path, name)
			}
		})
	}
	// Each operation that carries a secret reaches a marked member.
	for _, id := range []string{"registerClient", "updateClient", "issueToken", "revokeToken",
		"createIdentity", "resetCredential", "createEnrollmentToken", "openSession"} {
		op := operationByID(t, doc, id)
		reached := false
		see := func(ref *openapi3.SchemaRef) {
			walk(ref, id, map[*openapi3.Schema]bool{}, func(s *openapi3.Schema, _ string) {
				if isMarked(s) {
					reached = true
				}
			})
		}
		if op.RequestBody != nil && op.RequestBody.Value != nil {
			for _, mt := range op.RequestBody.Value.Content {
				see(mt.Schema)
			}
		}
		for _, resp := range op.Responses.Map() {
			if resp.Value == nil {
				continue
			}
			for _, mt := range resp.Value.Content {
				see(mt.Schema)
			}
		}
		if !reached {
			t.Errorf("%s reaches no schema member marked x-secret: true", id)
		}
	}
}

// walkNamed visits every property of every schema reachable from ref once,
// with the property's name.
func walkNamed(ref *openapi3.SchemaRef, path string, seen map[*openapi3.Schema]bool, fn func(string, *openapi3.Schema, string)) {
	walk(ref, path, seen, func(s *openapi3.Schema, p string) {
		for name, prop := range s.Properties {
			if prop.Value != nil {
				fn(name, prop.Value, p+"."+name)
			}
		}
	})
}
