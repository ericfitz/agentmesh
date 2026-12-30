//go:build apitest

package tasks

import (
	"fmt"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"reflect"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

// final is the task member of a deleted task's final message.
func final(task int64, revision int) obj {
	return obj{"id": float64(task), "revision": float64(revision), "deleted": true}
}

func TestRule_task_24_Delete(t *testing.T) {
	in, a, _ := setup(t)
	reader := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	viewer := fixture.NewAgent(t, in.Env)
	list := fixture.NewTaskList(t, in.Env, a, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, viewer, "read"), apitest.Grant(t, reader, "read"))
	apitest.Call(t, in, reader, 200, "PUT", fmt.Sprintf("/v1/channels/%d/subscription", list), obj{})
	session := apitest.Call(t, in, reader, 201, "POST", "/v1/sessions", obj{})["id"].(string)
	task := id(create(t, in, a, list, obj{"subject": "x", "description": "d"}))
	note := id(create(t, in, a, list, obj{"subject": "note", "comment": true, "parent": task}))
	patch(t, in, a, list, task, obj{"subject": "y"})

	refused(t, in, viewer, 403, "forbidden", "", "DELETE", taskURL(list, task), nil)
	key := in.Env.Unique("delete")
	for _, what := range []string{"delete", "replay"} {
		status, raw := in.Do(t, "DELETE", taskURL(list, task), &a, nil, "Idempotency-Key", key)
		if status != 204 || len(raw) != 0 {
			t.Fatalf("%s: HTTP %d, %d bytes", what, status, len(raw))
		}
	}

	// In seq order: the task's, then its comment's. getHistory is newest first.
	first, second := map[string]any(final(task, 3)), map[string]any(final(note, 2))
	check := func(where string, messages []obj, finals ...any) {
		t.Helper()
		var got []any
		for _, m := range messages {
			if m["type"] != "task" {
				t.Errorf("%s message %v", where, m)
			}
			got = append(got, m["task"])
		}
		if !reflect.DeepEqual(got, finals) {
			t.Errorf("%s: %v, want %v", where, got, finals)
		}
	}
	check("getHistory", items(get(t, in, a, fmt.Sprintf("/v1/channels/%d/messages", list))), second, first)
	batch := apitest.Call(t, in, reader, 200, "POST", "/v1/sessions/"+session+"/receive", obj{})
	check("receive", items(obj{"items": batch["messages"]}), first, second)
	if batch["gaps"] != nil {
		t.Errorf("gaps %v", batch["gaps"])
	}
	refused(t, in, a, 404, "not_found", "", "GET", taskURL(list, task), nil)
}

func TestRule_task_23_Missing(t *testing.T) {
	in, a, list := setup(t)
	target := id(create(t, in, a, list, obj{"subject": "target"}))
	task := id(create(t, in, a, list, obj{"subject": "x", "references": []obj{{"type": "blocked_by", "task": target, "channel": list}}}))
	apitest.Call(t, in, a, 204, "DELETE", taskURL(list, target), nil)

	got := get(t, in, a, taskURL(list, task))
	want := []any{map[string]any{"type": "blocked_by", "task": float64(target), "missing": true}}
	if !reflect.DeepEqual(got["references"], want) || got["blocked"] != false {
		t.Errorf("references %v, blocked %v", got["references"], got["blocked"])
	}
}

func TestRule_api_51_DeletedReplay(t *testing.T) {
	in, a, list := setup(t)
	key := []string{"Idempotency-Key", in.Env.Unique("create")}
	task := id(create(t, in, a, list, obj{"subject": "x"}, key...))
	apitest.Call(t, in, a, 204, "DELETE", taskURL(list, task), nil)

	got := create(t, in, a, list, obj{"subject": "x"}, key...)
	if !reflect.DeepEqual(got, obj{"id": float64(task), "revision": float64(1)}) {
		t.Errorf("replay %v", got)
	}
}
