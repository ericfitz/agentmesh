//go:build apitest

package tasks

import (
	"reflect"
	"testing"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

const later = "2099-01-01T00:00:00.000Z"

func TestRule_task_50_Defer(t *testing.T) {
	in, a, list := setup(t)
	task := id(create(t, in, a, list, obj{"subject": "x"}))
	url := taskURL(list, task)

	got := apitest.Call(t, in, a, 200, "POST", url+"/defer", obj{"deferred_until": later})
	if got["deferred_until"] != later || got["deferred"] != false || got["ready"] != false {
		t.Errorf("defer by time: %v", got)
	}
	got = apitest.Call(t, in, a, 200, "POST", url+"/defer", obj{"deferred": true})
	if got["deferred_until"] != nil || got["deferred"] != true {
		t.Errorf("defer indefinitely: %v", got)
	}
	refused(t, in, a, 400, "validation", "deferred", "POST", url+"/defer", obj{"deferred": true, "deferred_until": later})
	got = apitest.Call(t, in, a, 200, "POST", url+"/undefer", nil)
	if got["deferred_until"] != nil || got["deferred"] != false || got["ready"] != true {
		t.Errorf("undefer: %v", got)
	}
	made := create(t, in, a, list, obj{"subject": "y", "deferred_until": later})
	if made["deferred_until"] != later || made["deferred"] != false {
		t.Errorf("create deferred: %v", made)
	}

	// #191: the last instant of year 9999 round-trips over HTTP for both
	// deferred_until and leased_until without server time arithmetic.
	const maxTime = "9999-12-31T23:59:59.999Z"
	got = apitest.Call(t, in, a, 200, "POST", url+"/defer", obj{"deferred_until": maxTime})
	if got["deferred_until"] != maxTime {
		t.Errorf("max deferred_until: %v", got["deferred_until"])
	}
	apitest.Call(t, in, a, 200, "POST", url+"/undefer", nil)
	got = apitest.Call(t, in, a, 200, "POST", url+"/claim", obj{"leased_until": maxTime})
	if got["leased_until"] != maxTime {
		t.Errorf("max leased_until: %v", got["leased_until"])
	}
	if read := get(t, in, a, url); read["leased_until"] != maxTime || read["status"] != "in_progress" {
		t.Errorf("read after max leased_until: %v", read)
	}

	reader := fixture.NewAgent(t, in.Env)
	shared := fixture.NewTaskList(t, in.Env, a, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, reader, "read"))
	other := id(create(t, in, a, shared, obj{"subject": "z"}))
	for op, body := range map[string]obj{"/defer": {"deferred": true}, "/undefer": {}} {
		refused(t, in, reader, 403, "forbidden", "", "POST", taskURL(shared, other)+op, body)
	}
}

func TestRule_task_52_Listing(t *testing.T) {
	in, a, list := setup(t)
	parent := id(create(t, in, a, list, obj{"subject": "p"}))
	child := id(create(t, in, a, list, obj{"subject": "c", "parent": parent}))
	open := id(create(t, in, a, list, obj{"subject": "o"}))
	create(t, in, a, list, obj{"subject": "note", "comment": true, "parent": open})
	apitest.Call(t, in, a, 200, "POST", taskURL(list, parent)+"/defer", obj{"deferred": true})

	listed := func(query string, leftOut float64, want ...int64) {
		t.Helper()
		page := get(t, in, a, tasksURL(list)+query)
		var got []int64
		for _, it := range items(page) {
			got = append(got, id(it))
		}
		if !reflect.DeepEqual(got, want) || page["deferred_left_out"] != leftOut {
			t.Errorf("%q: %v, left out %v; want %v, %v", query, got, page["deferred_left_out"], want, leftOut)
		}
	}
	listed("", 2, open)
	listed("?include_deferred=true", 0, parent, child, open)
	if page := get(t, in, a, taskURL(list, open)+"/comments"); len(items(page)) != 1 || page["deferred_left_out"] != nil {
		t.Errorf("comments %v", page)
	}
}
