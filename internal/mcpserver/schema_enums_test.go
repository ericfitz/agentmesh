package mcpserver

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/ericfitz/agentmesh/internal/bus"
)

// specEnum reads the enum at a path of api/openapi.yaml (map keys, and the
// name of a parameter where the path has "param:<name>").
func specEnum(t *testing.T, doc any, path ...string) []string {
	t.Helper()
	cur := doc
	for _, p := range path {
		switch v := cur.(type) {
		case map[string]any:
			cur = v[p]
		case []any:
			var found any
			for _, e := range v {
				if m, ok := e.(map[string]any); ok && "param:"+m["name"].(string) == p {
					found = m
				}
			}
			cur = found
		}
		if cur == nil {
			t.Fatalf("api/openapi.yaml has nothing at %v (at %q)", path, p)
		}
	}
	raw, ok := cur.([]any)
	if !ok {
		t.Fatalf("api/openapi.yaml %v is %T, not a list", path, cur)
	}
	out := make([]string, len(raw))
	for i, r := range raw {
		out[i] = r.(string)
	}
	return out
}

// TestEnumListsMatchSources pins channelKinds, permissions, fromValues and
// searchModes to their sources of truth (issue #65): the bus constants where
// there are some (the literals in schema.go stay out of TestAccessRuleSites
// initializer scans) and the api/openapi.yaml enums for all four. A value added
// to the source and not to schema.go fails here.
func TestEnumListsMatchSources(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "api", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	schemas := []string{"components", "schemas"}
	spec := func(p ...string) []string { return specEnum(t, doc, append(slices.Clone(schemas), p...)...) }
	cases := []struct {
		name string
		got  []string
		spec []string
		bus  []string
	}{
		{"channelKinds", channelKinds, spec("CreateChannelRequest", "properties", "kind", "enum"),
			[]string{string(bus.KindOrdinary), string(bus.KindMemory), string(bus.KindTasks)}},
		{"permissions", permissions, spec("ACLEntry", "properties", "permissions", "items", "enum"),
			[]string{string(bus.PermRead), string(bus.PermWrite), string(bus.PermAdmin)}},
		{"fromValues", fromValues, spec("SubscribeRequest", "properties", "from", "enum"), nil},
		{"searchModes", searchModes,
			specEnum(t, doc, "paths", "/v1/search", "get", "parameters", "param:mode", "schema", "enum"), nil},
	}
	for _, c := range cases {
		if !slices.Equal(c.got, c.spec) {
			t.Errorf("%s = %v, api/openapi.yaml enum %v", c.name, c.got, c.spec)
		}
		if c.bus != nil && !slices.Equal(c.got, c.bus) {
			t.Errorf("%s = %v, bus constants %v", c.name, c.got, c.bus)
		}
	}
}
