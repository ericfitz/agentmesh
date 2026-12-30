//go:build apitest

package tasks

import (
	"bytes"
	"fmt"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"reflect"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

func TestRule_message_13_Task(t *testing.T) {
	in, a, list := setup(t)
	reader := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	apitest.Call(t, in, reader, 200, "PUT", fmt.Sprintf("/v1/channels/%d/subscription", list), obj{})
	session := apitest.Call(t, in, reader, 201, "POST", "/v1/sessions", obj{})["id"].(string)
	task := id(create(t, in, a, list, obj{
		"subject": "x", "description": "d", "priority": 1, "metadata": obj{"m": "1"}, "context": obj{"c": "2"},
	}))

	batch := apitest.Call(t, in, reader, 200, "POST", "/v1/sessions/"+session+"/receive", obj{})
	token, _ := batch["batch_token"].(string)
	apitest.Call(t, in, reader, 200, "POST", "/v1/sessions/"+session+"/receive", obj{"ack": token})

	// A watch armed before a claim returns when the claim commits.
	woke := make(chan []byte, 1)
	held, release := hook.Pause(t, "delivery.watch.held")
	go func() {
		status, raw, err := in.TryDo(t.Context(), "GET", "/v1/sessions/"+session+"/watch?timeout=20", &reader, nil)
		if status != 200 || err != nil {
			raw = nil
		}
		woke <- raw
	}()
	select {
	case <-held:
	case raw := <-woke:
		t.Fatalf("watch answered before the claim: %s", raw)
	case <-time.After(30 * time.Second):
		t.Fatal("the watch did not arm")
	}
	release()
	claim(t, in, a, list, task)
	select {
	case raw := <-woke:
		if !bytes.Contains(raw, []byte(`"wake"`)) {
			t.Fatalf("watch %s", raw)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the claim did not wake the watch")
	}

	revisions := items(get(t, in, a, taskURL(list, task)+"/history"))
	check := func(where string, m obj, want obj) {
		t.Helper()
		if m["type"] != "task" || m["content"] != nil || m["subject"] != nil || m["metadata"] != nil {
			t.Errorf("%s message %v", where, m)
		}
		// History items carry exactly the stored fields.
		if !reflect.DeepEqual(m["task"], map[string]any(want)) {
			t.Errorf("%s task %v, want %v", where, m["task"], want)
		}
	}
	delivered := items(obj{"items": apitest.Call(t, in, reader, 200, "POST", "/v1/sessions/"+session+"/receive", obj{})["messages"]})
	if len(delivered) != 1 || len(revisions) != 2 {
		t.Fatalf("received %v, history %v", delivered, revisions)
	}
	check("receive", delivered[0], revisions[0])
	history := items(get(t, in, a, fmt.Sprintf("/v1/channels/%d/messages", list)))
	if len(history) != 2 {
		t.Fatalf("history %v", history)
	}
	check("getHistory", history[0], revisions[0])
	check("getHistory", history[1], revisions[1])
}

// A message names no other list: its references are {type, task} only.
func TestRule_message_13_TaskReferences(t *testing.T) {
	in, a, list := setup(t)
	other := fixture.NewTaskList(t, in.Env, a)
	target := id(create(t, in, a, other, obj{"subject": "target"}))
	create(t, in, a, list, obj{"subject": "x", "references": []obj{{"type": "duplicates", "task": target, "channel": other}}})
	history := items(get(t, in, a, fmt.Sprintf("/v1/channels/%d/messages", list)))
	task, _ := history[0]["task"].(map[string]any)
	same(t, "references", task["references"], []obj{{"type": "duplicates", "task": target}})
}

func TestRule_message_13_Deferral(t *testing.T) {
	in, a, list := setup(t)
	task := id(create(t, in, a, list, obj{"subject": "x"}))
	apitest.Call(t, in, a, 200, "POST", taskURL(list, task)+"/defer", obj{"deferred_until": later})

	history := items(get(t, in, a, fmt.Sprintf("/v1/channels/%d/messages", list)))
	if len(history) != 2 {
		t.Fatalf("history %v", history)
	}
	if m, _ := history[0]["task"].(map[string]any); m["deferred_until"] != later || m["deferred"] != false {
		t.Errorf("task %v", m)
	}
}
