package mcpserver

import (
	"slices"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/ericfitz/agentmesh/internal/bus"
)

// statusEnum returns the status member's Enum of a tool input schema.
func statusEnum(t *testing.T, sc *jsonschema.Schema) []any {
	t.Helper()
	st := sc.Properties["status"]
	if st == nil {
		t.Fatal("schema has no status member")
	}
	return st.Enum
}

// TestTaskStatusSchemasMatchBus: the status enum of the task_update and
// task_list tool schemas equals bus.TaskStatuses member for member; task_update
// also accepts null (its status is a pointer, null means absent).
func TestTaskStatusSchemasMatchBus(t *testing.T) {
	want := make([]any, 0, 4)
	for _, m := range bus.TaskStatuses() {
		want = append(want, m)
	}
	list := statusEnum(t, taskStatusSchema[taskListIn]())
	if !slices.Equal(list, want) {
		t.Errorf("task_list status enum = %v, want %v", list, want)
	}
	upd := statusEnum(t, taskStatusSchema[taskUpdateIn]())
	if !slices.Equal(upd, append(want, nil)) {
		t.Errorf("task_update status enum = %v, want %v and null", upd, want)
	}
}

// TestTaskStatusSchemasValidate: the resolved schemas accept the legal
// statuses, accept null for task_update (absent), and refuse anything else,
// the empty string for task_list included (omission is its no-filter form).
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
	upd, lst := taskStatusSchema[taskUpdateIn](), taskStatusSchema[taskListIn]()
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
