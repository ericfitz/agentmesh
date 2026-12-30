//go:build apitest

package memories

import (
	"fmt"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"reflect"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

func TestRule_memory_07(t *testing.T) {
	in, a, ch := setup(t)
	first := create(t, in, a, ch, obj{"content": "one", "context": obj{"c": "1"}})
	second := edit(t, in, a, ch, id(first), obj{"content": "two", "context": obj{"c": "2"}})
	url := memoryURL(ch, id(first)) + "/history"

	// accessed_at is the head's on every item (memory-32): the last write's.
	first["accessed_at"] = second["accessed_at"]
	all := apitest.Call(t, in, a, 200, "GET", url, nil)
	if !reflect.DeepEqual(all["items"], []any{map[string]any(second), map[string]any(first)}) || all["next_cursor"] != nil {
		t.Errorf("history %v", all)
	}
	page := apitest.Call(t, in, a, 200, "GET", url+"?limit=1", nil)
	next, _ := page["next_cursor"].(string)
	if !reflect.DeepEqual(page["items"], []any{map[string]any(second)}) || next == "" {
		t.Fatalf("first page %v", page)
	}
	rest := apitest.Call(t, in, a, 200, "GET", url+"?limit=1&cursor="+next, nil)
	if !reflect.DeepEqual(rest["items"], []any{map[string]any(first)}) || rest["next_cursor"] != nil {
		t.Errorf("second page %v", rest)
	}
	refused(t, in, a, 400, "validation", "cursor", "GET", url+"?cursor=bogus", nil)
}

func TestRule_memory_10(t *testing.T) {
	in, a, ch := setup(t)
	made := create(t, in, a, ch, obj{"content": "one", "tags": []string{"t"}})
	edited := edit(t, in, a, ch, id(made), obj{"content": "two"})
	if got := apitest.Call(t, in, a, 200, "GET", memoryURL(ch, id(made)), nil); !reflect.DeepEqual(got, edited) {
		t.Errorf("get %v, want %v", got, edited)
	}
}

func TestRule_message_13_Memory(t *testing.T) {
	in, a, ch := setup(t)
	human := fixture.NewAgent(t, in.Env, fixture.WithAdmin(), fixture.WithHuman())
	apitest.Call(t, in, human, 200, "PUT", fmt.Sprintf("/v1/channels/%d/subscription", ch), obj{})
	session, _ := apitest.Call(t, in, human, 201, "POST", "/v1/sessions", obj{})["id"].(string)

	made := create(t, in, a, ch, obj{"content": "one", "subject": "s", "tags": []string{"t"}, "metadata": obj{"m": "1"}, "context": obj{"c": "2"}})
	stored := obj{}
	for k, v := range made {
		if k != "incorrect" && k != "accessed_at" {
			stored[k] = v
		}
	}

	check := func(where string, list any, want obj) {
		t.Helper()
		messages, _ := list.([]any)
		if len(messages) != 1 {
			t.Fatalf("%s: %d messages", where, len(messages))
		}
		m, _ := messages[0].(map[string]any)
		if m["type"] != "memory" || m["content"] != nil || m["subject"] != nil || m["metadata"] != nil {
			t.Errorf("%s message %v", where, m)
		}
		if !reflect.DeepEqual(m["memory"], map[string]any(want)) {
			t.Errorf("%s memory %v, want %v", where, m["memory"], want)
		}
	}
	history := fmt.Sprintf("/v1/channels/%d/messages", ch)
	receive := "/v1/sessions/" + session + "/receive"
	check("history", apitest.Call(t, in, a, 200, "GET", history, nil)["items"], stored)
	batch := apitest.Call(t, in, human, 200, "POST", receive, obj{})
	check("receive", batch["messages"], stored)

	remove(t, in, a, ch, id(made))
	gone := obj{"id": made["id"], "revision": float64(2), "deleted": true}
	check("history after delete", apitest.Call(t, in, a, 200, "GET", history, nil)["items"], gone)
	check("receive after delete", apitest.Call(t, in, human, 200, "POST", receive, obj{"ack": batch["batch_token"]})["messages"], gone)
}
