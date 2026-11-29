package mcpserver_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/ericfitz/agentmesh/internal/bus"
)

// registeredSchema returns the input schema of a tool as the running server
// registers it, read through ListTools.
func registeredSchema(t *testing.T, tool string) *jsonschema.Schema {
	t.Helper()
	e := newTestEnv(t)
	r := startServer(t, e, newFakeTable(), "test-client")
	res, err := r.CS.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range res.Tools {
		if tl.Name != tool {
			continue
		}
		raw, err := json.Marshal(tl.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var sc jsonschema.Schema
		if err := json.Unmarshal(raw, &sc); err != nil {
			t.Fatal(err)
		}
		return &sc
	}
	t.Fatalf("tool %s is not registered", tool)
	return nil
}

// statusEnum returns the status member's Enum of a tool input schema.
func statusEnum(t *testing.T, sc *jsonschema.Schema) []any {
	t.Helper()
	st := sc.Properties["status"]
	if st == nil {
		t.Fatal("schema has no status member")
	}
	return st.Enum
}

// TestTaskStatusSchemasMatchBus: the status enum of the registered task_update
// and task_list tools equals bus.TaskStatuses member for member; task_update
// also accepts null (its status is a pointer, null means absent).
func TestTaskStatusSchemasMatchBus(t *testing.T) {
	want := make([]any, 0, 4)
	for _, m := range bus.TaskStatuses() {
		want = append(want, m)
	}
	list := statusEnum(t, registeredSchema(t, "task_list"))
	if !slices.Equal(list, want) {
		t.Errorf("task_list status enum = %v, want %v", list, want)
	}
	upd := statusEnum(t, registeredSchema(t, "task_update"))
	if !slices.Equal(upd, append(want, nil)) {
		t.Errorf("task_update status enum = %v, want %v and null", upd, want)
	}
}

// TestTaskStatusSchemasValidate: the registered, resolved schemas accept the
// legal statuses, accept null for task_update (absent), and refuse anything
// else, the empty string for task_list included (omission is its no-filter
// form).
func TestTaskStatusSchemasValidate(t *testing.T) {
	check := func(name string, sc *jsonschema.Schema, inst map[string]any, ok bool) {
		t.Helper()
		rs, err := sc.Resolve(nil)
		if err != nil {
			t.Fatalf("%s: resolve: %v", name, err)
		}
		if err := rs.Validate(inst); (err == nil) != ok {
			t.Errorf("%s: %v: err = %v, want ok=%v", name, inst, err, ok)
		}
	}
	upd, lst := registeredSchema(t, "task_update"), registeredSchema(t, "task_list")
	for _, m := range bus.TaskStatuses() {
		check("task_update", upd, map[string]any{"task_id": 1, "status": m}, true)
		check("task_list", lst, map[string]any{"channel": "c", "status": m}, true)
	}
	check("task_update", upd, map[string]any{"task_id": 1, "status": nil}, true)
	check("task_update", upd, map[string]any{"task_id": 1, "status": "bogus"}, false)
	check("task_list", lst, map[string]any{"channel": "c", "status": "bogus"}, false)
	check("task_list", lst, map[string]any{"channel": "c", "status": ""}, false)
	check("task_list", lst, map[string]any{"channel": "c"}, true)
}
