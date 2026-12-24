package reqjson_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/middleware/reqjson"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

func table(t *testing.T) *opmeta.Table {
	t.Helper()
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	tab, err := opmeta.Load(doc)
	if err != nil {
		t.Fatal(err)
	}
	return tab
}

func bodySchema(t *testing.T, id string) *openapi3.Schema {
	t.Helper()
	op, ok := table(t).ByID(id)
	if !ok {
		t.Fatalf("no operation %s", id)
	}
	return op.Spec.RequestBody.Value.Content.Get("application/json").Schema.Value
}

func decode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not JSON: %q: %v", b, err)
	}
	return m
}

func TestCheckNames(t *testing.T) {
	s := bodySchema(t, "createChannel")
	for raw, want := range map[string][]problem.MemberError{
		`{"name":"a","kind":"chat"}`:                                             nil,
		`{"name":"a","kind":"chat","bogus":null}`:                                {{Member: "bogus", Reason: "unknown"}},
		`{"name":"a","zz":"","id":5}`:                                            {{Member: "id", Reason: "unknown"}, {Member: "zz", Reason: "unknown"}},
		`{"acl":[{"permissions":[]},{"group":"admins","x":1,"permissions":[]}]}`: {{Member: "acl[1].x", Reason: "unknown"}},
	} {
		if got := reqjson.CheckNames(s, []byte(raw)); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, want %v", raw, got, want)
		}
	}
	// Map keys are governed by their map schemas, not checked as names.
	if got := reqjson.CheckNames(bodySchema(t, "sendMessage"), []byte(`{"content":"a","metadata":{"anything":"v"}}`)); got != nil {
		t.Errorf("metadata keys checked: %v", got)
	}
}

func TestNormalize(t *testing.T) {
	send := bodySchema(t, "sendMessage")
	out, err := reqjson.Normalize(send, []byte(`{"content":"a","subject":"","metadata":null,"tags":[],"origin":{"system":"s","external_id":""}}`), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := decode(t, out), map[string]any{"content": "a", "origin": map[string]any{"system": "s"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("create: %v, want %v", got, want)
	}
	ch := bodySchema(t, "createChannel")
	out, _ = reqjson.Normalize(ch, []byte(`{"name":"a","kind":"chat","acl":[]}`), false, []string{"acl"})
	if got := decode(t, out); !reflect.DeepEqual(got["acl"], []any{}) {
		t.Errorf("acl [] kept: %v", got)
	}
	out, _ = reqjson.Normalize(ch, []byte(`{"name":"a","kind":"chat","acl":null}`), false, []string{"acl"})
	if _, ok := decode(t, out)["acl"]; ok {
		t.Errorf("acl null not removed: %s", out)
	}
	acl := bodySchema(t, "changeAcl")
	out, _ = reqjson.Normalize(acl, []byte(`{"entries":[{"identity":7,"permissions":[]}]}`), false, []string{"entries[].permissions"})
	if got := string(out); !strings.Contains(got, `"permissions":[]`) {
		t.Errorf("entries[].permissions [] not kept: %s", got)
	}
	upd := bodySchema(t, "updateTask")
	out, _ = reqjson.Normalize(upd, []byte(`{"priority":null,"description":"","references":[],"metadata":{"k":null,"e":""},"owner":9007199254740991}`), true, nil)
	want := map[string]any{"priority": nil, "description": nil, "references": nil, "metadata": map[string]any{"k": nil, "e": ""}, "owner": float64(9007199254740991)}
	if got := decode(t, out); !reflect.DeepEqual(got, want) {
		t.Errorf("update: %v, want %v", got, want)
	}
	if !strings.Contains(string(out), "9007199254740991") {
		t.Errorf("number changed: %s", out)
	}
	if _, err := reqjson.Normalize(upd, []byte(`[1]`), true, nil); err == nil {
		t.Error("a non-object normalized")
	}
}

func TestRule_api_08(t *testing.T) {
	s := bodySchema(t, "sendMessage") // subject: maxLength 200
	if got := reqjson.ByteBounds(s, []byte(`{"content":"a","subject":"`+strings.Repeat("é", 200)+`"}`)); !reflect.DeepEqual(got, []problem.MemberError{{Member: "subject", Reason: "too_long"}}) {
		t.Errorf("200 two-byte characters: %v", got)
	}
	if got := reqjson.ByteBounds(s, []byte(`{"content":"a","subject":"`+strings.Repeat("a", 200)+`"}`)); got != nil {
		t.Errorf("200 ASCII bytes: %v", got)
	}
	// A map value is bounded too, and named by its map member.
	if got := reqjson.ByteBounds(s, []byte(`{"content":"a","metadata":{"k":"`+strings.Repeat("é", 1024)+`"}}`)); !reflect.DeepEqual(got, []problem.MemberError{{Member: "metadata", Reason: "too_long"}}) {
		t.Errorf("metadata value: %v", got)
	}
	ch := bodySchema(t, "createChannel")
	if got := reqjson.ByteBounds(ch, []byte(`{"name":"a","kind":"chat","acl":[{"group":"everyone","permissions":["read"]}]}`)); got != nil {
		t.Errorf("valid acl: %v", got)
	}
}

func TestRule_api_04(t *testing.T) {
	t.Run("merge", func(t *testing.T) {
		stored := map[string]any{"a": "1", "b": "2", "m": map[string]any{"x": "1", "y": "2"}, "l": []any{"p", "q"}}
		snapshot := map[string]any{"a": "1", "b": "2", "m": map[string]any{"x": "1", "y": "2"}, "l": []any{"p", "q"}}
		got, changed := reqjson.Merge(stored, map[string]any{"b": nil, "m": map[string]any{"x": nil, "z": "3"}, "l": []any{"r"}})
		want := map[string]any{"a": "1", "m": map[string]any{"y": "2", "z": "3"}, "l": []any{"r"}}
		if !changed || !reflect.DeepEqual(got, want) {
			t.Errorf("Merge = %v, %v; want %v, true", got, changed, want)
		}
		if !reflect.DeepEqual(stored, snapshot) {
			t.Errorf("stored changed: %v", stored)
		}
		if _, changed := reqjson.Merge(stored, map[string]any{"a": "1", "zz": nil, "m": map[string]any{"x": "1"}}); changed {
			t.Error("a patch that changes nothing reported a change")
		}
		if got, _ := reqjson.Merge(stored, map[string]any{"l": []any{}}); got["l"] != nil {
			t.Errorf("an empty array did not remove: %v", got)
		}
	})
}

// TestReqjson_Shapes fails on a request-body construct the walkers do not
// handle: an open object, or a composition (oneOf, anyOf, allOf) over
// objects or arrays. Every non-OAuth JSON body is an object.
func TestReqjson_Shapes(t *testing.T) {
	var walk func(p string, sr *openapi3.SchemaRef, depth int)
	walk = func(p string, sr *openapi3.SchemaRef, depth int) {
		if sr == nil || sr.Value == nil || depth > 16 {
			return
		}
		s := sr.Value
		for _, xs := range []openapi3.SchemaRefs{s.OneOf, s.AnyOf, s.AllOf} {
			for _, x := range xs {
				if x.Value != nil && (x.Value.Type.Includes("object") || x.Value.Type.Includes("array") || len(x.Value.Properties) > 0) {
					t.Errorf("%s: a composition over objects or arrays", p)
				}
			}
		}
		if len(s.Properties) > 0 && s.AdditionalProperties.Schema == nil && (s.AdditionalProperties.Has == nil || *s.AdditionalProperties.Has) {
			t.Errorf("%s: an open object", p)
		}
		for k, x := range s.Properties {
			walk(p+"."+k, x, depth+1)
		}
		walk(p+"[]", s.Items, depth+1)
		walk(p+"{}", s.AdditionalProperties.Schema, depth+1)
	}
	for _, op := range table(t).All() {
		if op.OAuth || op.Spec.RequestBody == nil {
			continue
		}
		for ct, mt := range op.Spec.RequestBody.Value.Content {
			if !mt.Schema.Value.Type.Is("object") {
				t.Errorf("%s %s: body is not an object", op.ID, ct)
			}
			if len(mt.Schema.Value.Properties) == 0 {
				t.Errorf("%s %s: the body root has no properties", op.ID, ct)
			}
			walk(op.ID+" "+ct, mt.Schema, 0)
		}
	}
}
