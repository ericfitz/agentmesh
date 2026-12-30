//go:build apitest

package tasks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	storetasks "github.com/ericfitz/agentmesh/internal/store/tasks"
)

// link names a task of a list; list 0 leaves the channel out.
func link(task, list int64) obj {
	o := obj{"task": task}
	if list != 0 {
		o["channel"] = list
	}
	return o
}

func waitsFor(task, list int64) obj {
	o := link(task, list)
	o["type"] = "blocked_by"
	return o
}

func setACL(t *testing.T, in *apitest.Instance, list int64, entries ...access.Entry) {
	t.Helper()
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, list, entries); err != nil {
		t.Fatal(err)
	}
}

func listMessages(t *testing.T, in *apitest.Instance, a fixture.Agent, list int64) []obj {
	t.Helper()
	return items(get(t, in, a, fmt.Sprintf("/v1/channels/%d/messages?limit=200", list)))
}

// problemBody is the problem without its request id and the members of drop. A
// stored refusal replays with a fixed detail (api-52), so a replay drops detail.
func problemBody(t *testing.T, raw []byte, drop ...string) []byte {
	t.Helper()
	var p obj
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	delete(p, "request_id")
	for _, member := range drop {
		delete(p, member)
	}
	out, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// view is the members of a task that derive from dependencies.
func view(task obj) obj {
	out := obj{}
	for _, m := range []string{"references", "blocked", "open_blockers", "blocks"} {
		if v, ok := task[m]; ok {
			out[m] = v
		}
	}
	return out
}

// same requires got, as JSON, to equal want.
func same(t *testing.T, what string, got, want any) {
	t.Helper()
	g, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	w, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(g, w) {
		t.Errorf("%s = %s, want %s", what, g, w)
	}
}

func TestRule_task_21_Targets(t *testing.T) {
	in, a, own := setup(t)
	b := fixture.NewAgent(t, in.Env)
	list := func(entries ...access.Entry) (int64, int64) {
		l := fixture.NewTaskList(t, in.Env, b, append(entries, apitest.Grant(t, b, "read", "write"))...)
		return l, id(create(t, in, b, l, obj{"subject": "target"}))
	}
	hidden, secret := list()
	writeOnly, unreadable := list(apitest.Grant(t, a, "write"))
	readOnly, unwritable := list(apitest.Grant(t, a, "read"))
	open, _ := list(apitest.Grant(t, a, "read", "write"))
	chat := fixture.NewChannel(t, in.Env, a)

	refused(t, in, a, 403, "forbidden", "", "POST", tasksURL(own), obj{"subject": "x", "references": []obj{waitsFor(unreadable, writeOnly)}})
	refused(t, in, a, 403, "forbidden", "", "POST", tasksURL(own), obj{"subject": "x", "blocks": []obj{link(unwritable, readOnly)}})

	var first []byte
	forms := [][2]int64{{secret, hidden}, {absent, hidden}, {secret, absent}, {secret, open}, {secret, 0}, {secret, chat}}
	before := messageCount(t, in, hidden)
	keys := map[string]string{}
	for member, entry := range map[string]func(int64, int64) obj{"references": waitsFor, "blocks": link} {
		for i, f := range forms {
			body := obj{"subject": "x", member: []obj{entry(f[0], f[1])}}
			key := in.Env.Unique("target")
			if i == 0 {
				keys[member] = key
			}
			status, raw := in.Do(t, "POST", tasksURL(own), &a, body, "Idempotency-Key", key)
			if first == nil {
				first = problemBody(t, raw)
			}
			if status != 404 || !bytes.Equal(problemBody(t, raw), first) {
				t.Errorf("%s form %d: HTTP %d %s", member, i, status, apitest.Redact(raw))
			}
		}
	}
	mine := id(create(t, in, a, own, obj{"subject": "mine"}))
	refused(t, in, a, 404, "not_found", "", "PATCH", taskURL(own, mine), obj{"references": []obj{waitsFor(secret, hidden)}})
	if messageCount(t, in, hidden) != before {
		t.Error("a refused request wrote to the target's list")
	}
	// Nothing was stored: the same key succeeds once access is granted.
	setACL(t, in, hidden, apitest.Grant(t, b, "read", "write"), apitest.Grant(t, a, "read", "write"))
	apitest.Call(t, in, a, 201, "POST", tasksURL(own), obj{"subject": "x", "references": []obj{waitsFor(secret, hidden)}}, "Idempotency-Key", keys["references"])
	if messageCount(t, in, hidden) != before {
		t.Error("a reference wrote to the target's list")
	}
	apitest.Call(t, in, a, 201, "POST", tasksURL(own), obj{"subject": "x", "blocks": []obj{link(secret, hidden)}}, "Idempotency-Key", keys["blocks"])

	// A scoped agent does not reach another scope's list that everyone may write.
	one := fixture.NewAgent(t, in.Env, fixture.WithScope(fixture.NewScope(t, in.Env, in.Env.Unique("one"))))
	two := fixture.NewAgent(t, in.Env, fixture.WithScope(fixture.NewScope(t, in.Env, in.Env.Unique("two"))))
	everyone, err := channels.CreationEntry(0, "everyone", []string{"read", "write"})
	if err != nil {
		t.Fatal(err)
	}
	foreign := fixture.NewTaskList(t, in.Env, two, everyone)
	theirs := id(create(t, in, two, foreign, obj{"subject": "theirs"}))
	messages := messageCount(t, in, foreign)
	refused(t, in, one, 404, "not_found", "", "POST", tasksURL(fixture.NewTaskList(t, in.Env, one)),
		obj{"subject": "x", "blocks": []obj{link(theirs, foreign)}})
	if messageCount(t, in, foreign) != messages || apitest.Count(t, in, "SELECT revision FROM tasks WHERE id = %d", theirs) != 1 {
		t.Error("the refused blocks entry changed the other scope's list")
	}

	// An unscoped caller with access to both lists is told why.
	ownMessages := messageCount(t, in, own)
	raw := refused(t, in, a, 400, "validation", "references", "PATCH", taskURL(own, mine),
		obj{"references": []obj{waitsFor(theirs, foreign)}})
	if _, _, errs := in.Problem(t, raw); errs[0]["reason"] != storetasks.ScopeReason {
		t.Errorf("reason %v", errs[0]["reason"])
	}
	if messageCount(t, in, own) != ownMessages || messageCount(t, in, foreign) != messages {
		t.Error("the refused reference wrote a message")
	}
}

func TestRule_task_22_Blocks(t *testing.T) {
	in, a, own := setup(t)
	b := fixture.NewAgent(t, in.Env)
	other := fixture.NewTaskList(t, in.Env, b, apitest.Grant(t, b, "read", "write"), apitest.Grant(t, a, "read", "write"))
	target := id(create(t, in, b, other, obj{"subject": "target"}))
	session := apitest.Call(t, in, a, 201, "POST", "/v1/sessions", obj{})["id"].(string)

	response := create(t, in, a, own, obj{"subject": "x", "blocks": []obj{link(target, other)}}, "Agentmesh-Session", session)
	made := id(response)
	// The write's own response lists the new entry, for a reader of that list.
	same(t, "blocks of the response", response["blocks"], []obj{{"task": target, "channel": other}})
	history := listMessages(t, in, a, other)
	if len(history) != 2 {
		t.Fatalf("history %v", history)
	}
	task, _ := history[0]["task"].(map[string]any)
	if history[0]["sender"] != float64(a.ID) || history[0]["session"] != session || task["id"] != float64(target) || task["revision"] != float64(2) {
		t.Errorf("blocks message %v", history[0])
	}
	same(t, "references of the message", task["references"], []obj{{"type": "blocked_by", "task": made}})

	w := fixture.NewAgent(t, in.Env)
	setACL(t, in, own, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, w, "read", "write"))
	setACL(t, in, other, apitest.Grant(t, b, "read", "write"), apitest.Grant(t, a, "read", "write"), apitest.Grant(t, w, "write"))
	if got := create(t, in, w, own, obj{"subject": "w", "blocks": []obj{link(target, other)}}); got["subject"] != "w" || got["blocks"] != nil {
		t.Errorf("without read on the blocks list: %v", got)
	}

	// The caller loses write after the request was allowed, before it locks.
	mine := id(create(t, in, a, own, obj{"subject": "mine"}))
	answer := in.Held(t, a, "tasks.walk.done", "POST", tasksURL(own),
		obj{"subject": "y", "references": []obj{{"type": "relates_to", "task": mine}}, "blocks": []obj{link(target, other)}})
	setACL(t, in, other, apitest.Grant(t, b, "read", "write"), apitest.Grant(t, a, "read"))
	ownBefore, otherBefore := messageCount(t, in, own), messageCount(t, in, other)
	var p obj
	if err := json.Unmarshal(answer(403), &p); err != nil || p["code"] != "forbidden" {
		t.Errorf("%v %v", p["code"], err)
	}
	if messageCount(t, in, own) != ownBefore || messageCount(t, in, other) != otherBefore {
		t.Error("the refused write left a message")
	}
}

// cycle holds two lists, a task in each, and the refusal of a self-reference.
func cycle(t *testing.T) (in *apitest.Instance, a fixture.Agent, l1, l2, t1, t2 int64, want []byte) {
	t.Helper()
	in, a, l1 = setup(t)
	l2 = fixture.NewTaskList(t, in.Env, a)
	t1 = id(create(t, in, a, l1, obj{"subject": "one"}))
	t2 = id(create(t, in, a, l2, obj{"subject": "two"}))
	raw := refused(t, in, a, 400, "validation", "references", "PATCH", taskURL(l1, t1), obj{"references": []obj{waitsFor(t1, 0)}})
	_, _, errs := in.Problem(t, raw)
	if errs[0]["reason"] != storetasks.CycleReason {
		t.Fatalf("reason %v", errs[0]["reason"])
	}
	return in, a, l1, l2, t1, t2, problemBody(t, raw)
}

func TestRule_task_21_Cycle(t *testing.T) {
	in, a, l1, l2, t1, t2, want := cycle(t)
	patch(t, in, a, l1, t1, obj{"references": []obj{waitsFor(t2, l2)}})
	for _, r := range []struct {
		path string
		body obj
	}{
		{taskURL(l2, t2), obj{"references": []obj{waitsFor(t1, l1)}}},
		{taskURL(l1, t1), obj{"blocks": []obj{link(t2, l2)}}},
	} {
		key := in.Env.Unique("cycle")
		status, raw := in.Do(t, "PATCH", r.path, &a, r.body, "Idempotency-Key", key)
		if status != 400 || !bytes.Equal(problemBody(t, raw), want) {
			t.Errorf("%v: HTTP %d %s", r.body, status, apitest.Redact(raw))
		}
		status, again := in.Do(t, "PATCH", r.path, &a, r.body, "Idempotency-Key", key)
		if status != 400 || !bytes.Equal(problemBody(t, again, "detail"), problemBody(t, raw, "detail")) {
			t.Errorf("replay of %v: HTTP %d %s", r.body, status, apitest.Redact(again))
		}
	}
}

func TestRule_api_72_GraphRace(t *testing.T) {
	in, a, l1, l2, t1, t2, want := cycle(t)
	key := in.Env.Unique("race")
	body := obj{"references": []obj{waitsFor(t2, l2)}}
	answer := in.Held(t, a, "tasks.walk.done", "PATCH", taskURL(l1, t1), body, "Idempotency-Key", key)
	patch(t, in, a, l2, t2, obj{"references": []obj{waitsFor(t1, l1)}})
	one, two := messageCount(t, in, l1), messageCount(t, in, l2)
	if got := problemBody(t, answer(400)); !bytes.Equal(got, want) {
		t.Errorf("the losing write %s, want %s", got, want)
	}
	status, raw := in.Do(t, "PATCH", taskURL(l1, t1), &a, body, "Idempotency-Key", key)
	if status != 400 || !bytes.Equal(problemBody(t, raw, "detail"), problemBody(t, want, "detail")) {
		t.Errorf("retry: HTTP %d %s", status, apitest.Redact(raw))
	}
	if messageCount(t, in, l1) != one || messageCount(t, in, l2) != two {
		t.Error("the losing write left a message")
	}
}

func TestRule_task_23_33_View(t *testing.T) {
	in, a, own := setup(t)
	b := fixture.NewAgent(t, in.Env)
	setACL(t, in, own, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, b, "read", "write"))
	secret := fixture.NewTaskList(t, in.Env, a, apitest.Grant(t, a, "read", "write"))
	target := id(create(t, in, a, secret, obj{"subject": "target"}))
	made := create(t, in, a, own, obj{"subject": "x", "references": []obj{waitsFor(target, secret)}})
	task := id(made)
	waiting := id(create(t, in, a, secret, obj{"subject": "waiting", "references": []obj{waitsFor(task, own)}}))

	full := obj{
		"references":    []obj{{"type": "blocked_by", "task": target, "channel": secret, "subject": "target", "status": "pending"}},
		"blocked":       true,
		"open_blockers": []obj{{"task": target, "channel": secret}},
		"blocks":        []obj{{"task": waiting, "channel": secret}},
	}
	// The write's own response, before anything waited for the task.
	createdView := obj{"references": full["references"], "blocked": true, "open_blockers": full["open_blockers"]}
	same(t, "create", view(made), createdView)
	same(t, "getTask", view(get(t, in, a, taskURL(own, task))), full)
	same(t, "listTasks", view(items(get(t, in, a, tasksURL(own)))[0]), full)
	blind := obj{"references": []obj{{"type": "blocked_by", "task": target}}, "blocked": true}
	same(t, "getTask without read", view(get(t, in, b, taskURL(own, task))), blind)
	same(t, "listTasks without read", view(items(get(t, in, b, tasksURL(own)))[0]), blind)
	history := items(get(t, in, b, taskURL(own, task)+"/history"))
	same(t, "history without read", view(history[0]), obj{"references": blind["references"]})

	// A removed reference keeps its target's subject in the history.
	patch(t, in, a, own, task, obj{"references": nil})
	history = items(get(t, in, a, taskURL(own, task)+"/history"))
	same(t, "history", view(history[1]), obj{"references": full["references"]})
	same(t, "current history", view(history[0]), obj{})

	// A replay shows what the caller may read now.
	shared := fixture.NewTaskList(t, in.Env, b, apitest.Grant(t, b, "read", "write"), apitest.Grant(t, a, "read"))
	theirs := id(create(t, in, b, shared, obj{"subject": "theirs"}))
	body := obj{"subject": "y", "references": []obj{waitsFor(theirs, shared)}}
	key := []string{"Idempotency-Key", in.Env.Unique("view")}
	first := create(t, in, a, own, body, key...)
	same(t, "replay with read", view(create(t, in, a, own, body, key...)), view(first))
	if first["blocked"] != true {
		t.Errorf("create %v", first)
	}
	setACL(t, in, shared, apitest.Grant(t, b, "read", "write"), apitest.Grant(t, a, "write"))
	// A replay decides the request's targets again.
	refused(t, in, a, 403, "forbidden", "", "POST", tasksURL(own), body)
	// A request that names no target replays with the view the caller has now.
	released := []string{"Idempotency-Key", in.Env.Unique("view")}
	apitest.Call(t, in, a, 200, "PATCH", taskURL(own, id(first)), obj{"subject": "z"}, released...)
	same(t, "replay without read", view(apitest.Call(t, in, a, 200, "PATCH", taskURL(own, id(first)), obj{"subject": "z"}, released...)),
		obj{"references": []obj{{"type": "blocked_by", "task": theirs}}, "blocked": true})
	setACL(t, in, shared, apitest.Grant(t, b, "read", "write"), apitest.Grant(t, a, "read"))
	later := fixture.NewTaskList(t, in.Env, b, apitest.Grant(t, b, "read", "write"), apitest.Grant(t, a, "read"))
	moved := id(create(t, in, b, later, obj{"subject": "later"}))
	update := obj{"references": []obj{waitsFor(moved, later)}}
	updateKey := []string{"Idempotency-Key", in.Env.Unique("view")}
	apitest.Call(t, in, a, 200, "PATCH", taskURL(own, task), update, updateKey...)
	patch(t, in, a, own, task, obj{"references": []obj{waitsFor(theirs, shared)}})
	replayed := apitest.Call(t, in, a, 200, "PATCH", taskURL(own, task), update, updateKey...)
	// An older revision: its own references, and no derived member.
	same(t, "replayed update", view(replayed),
		obj{"references": []obj{{"type": "blocked_by", "task": moved, "channel": later, "subject": "later", "status": "pending"}}})

	// Ready.
	patch(t, in, a, own, task, obj{"references": []obj{waitsFor(target, secret)}})
	ready := func() bool { return slices.Contains(ids(items(get(t, in, a, tasksURL(own)+"?ready=true"))), task) }
	if ready() {
		t.Error("a blocked task is ready")
	}
	claim(t, in, a, secret, target)
	patch(t, in, a, secret, target, obj{"status": "completed"})
	if !ready() {
		t.Error("the task is not ready after its blocker was completed")
	}
}

func TestRule_task_12_BlockedClaim(t *testing.T) {
	in, a, own := setup(t)
	w := fixture.NewAgent(t, in.Env)
	setACL(t, in, own, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, w, "write"))
	blocker := id(create(t, in, a, own, obj{"subject": "blocker"}))
	task := id(create(t, in, a, own, obj{"subject": "x", "references": []obj{waitsFor(blocker, 0)}}))
	path := taskURL(own, task) + "/claim"
	reader := refused(t, in, a, 409, "conflict", "", "POST", path, obj{})
	writer := refused(t, in, w, 409, "conflict", "", "POST", path, obj{})
	var p obj
	if err := json.Unmarshal(reader, &p); err != nil || p["detail"] != "blocked" || !bytes.Equal(reader, writer) {
		t.Errorf("claim of a blocked task: %s and %s", apitest.Redact(reader), apitest.Redact(writer))
	}
	claim(t, in, a, own, blocker)
	patch(t, in, a, own, blocker, obj{"status": "completed"})
	claim(t, in, w, own, task)
}

func TestRule_task_16_Target(t *testing.T) {
	in, a, own := setup(t)
	b := fixture.NewAgent(t, in.Env)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	worker := fixture.NewAgent(t, in.Env)
	list := func(entries ...access.Entry) int64 {
		return fixture.NewTaskList(t, in.Env, b, append(entries, apitest.Grant(t, b, "read", "write"), apitest.Grant(t, worker, "read", "write"))...)
	}
	open, shut, naming := list(apitest.Grant(t, a, "read", "write")), list(apitest.Grant(t, a, "read")), list(apitest.Grant(t, a, "read", "write"))
	seen := id(create(t, in, b, open, obj{"subject": "seen"}))
	unseen := id(create(t, in, b, shut, obj{"subject": "unseen"}))
	readable := id(create(t, in, a, own, obj{"subject": "readable", "references": []obj{waitsFor(seen, open)}}))
	hidden := id(create(t, in, a, own, obj{"subject": "hidden", "references": []obj{waitsFor(unseen, shut)}}))
	waiter := id(create(t, in, a, naming, obj{"subject": "waiter", "references": []obj{waitsFor(hidden, own)}}))
	setACL(t, in, shut, apitest.Grant(t, b, "read", "write"), apitest.Grant(t, worker, "read", "write"))

	claim(t, in, worker, open, seen)
	claim(t, in, worker, shut, unseen)
	patch(t, in, a, naming, waiter, obj{"owner": worker.ID})
	apitest.Call(t, in, admin, 200, "POST", fmt.Sprintf("/v1/identities/%d/retire", worker.ID), nil)
	opened, shutBefore, named := messageCount(t, in, open), messageCount(t, in, shut), messageCount(t, in, naming)

	got := get(t, in, a, taskURL(own, readable))
	if refs := got["references"].([]any); refs[0].(map[string]any)["status"] != "pending" || messageCount(t, in, open) != opened+1 {
		t.Errorf("readable target %v", got)
	}
	get(t, in, a, taskURL(own, hidden))
	get(t, in, a, tasksURL(own))
	if messageCount(t, in, shut) != shutBefore || messageCount(t, in, naming) != named {
		t.Fatal("a read reclaimed in a list it may not show")
	}

	// The reclaim is written only when a reader of that list reads it.
	create(t, in, a, own, obj{"subject": "after"})
	mine := listMessages(t, in, a, own)
	get(t, in, b, tasksURL(shut))
	get(t, in, b, tasksURL(naming))
	for _, l := range []int64{shut, naming} {
		history := listMessages(t, in, b, l)
		last := history[0] // newest first
		if last["sender_kind"] != "server" || last["seq"].(float64) <= mine[0]["seq"].(float64) {
			t.Errorf("reclaim message %v", last)
		}
	}
}

func TestRule_task_60_BlocksReceipt(t *testing.T) {
	in, a, own := setup(t)
	w := fixture.NewAgent(t, in.Env)
	setACL(t, in, own, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, w, "write"))
	one := id(create(t, in, a, own, obj{"subject": "one"}))
	two := id(create(t, in, a, own, obj{"subject": "two"}))
	got := create(t, in, w, own, obj{"subject": "x", "references": []obj{waitsFor(one, 0)}, "blocks": []obj{link(two, 0)}})
	if len(got) != 2 || id(got) == 0 || revision(got) != 1 {
		t.Errorf("receipt %v", got)
	}
}

func TestRule_api_04_References(t *testing.T) {
	in, a, own := setup(t)
	other := id(create(t, in, a, own, obj{"subject": "other"}))
	bare := create(t, in, a, own, obj{"subject": "x", "references": []obj{}, "blocks": []obj{}})
	same(t, "empty on create", view(bare), obj{"blocked": false})
	task := id(bare)
	ref := []obj{{"type": "relates_to", "task": other}}
	want := []obj{{"type": "relates_to", "task": other, "channel": own, "subject": "other", "status": "pending"}}
	for _, empty := range []any{[]obj{}, nil} {
		added := patch(t, in, a, own, task, obj{"references": ref})
		same(t, "added", view(added), obj{"references": want, "blocked": false})
		for _, unchanged := range []obj{{"blocks": empty}, {"subject": "x"}} {
			if got := patch(t, in, a, own, task, unchanged); revision(got) != revision(added) || !reflect.DeepEqual(view(got), view(added)) {
				t.Errorf("%v changed the task: %v", unchanged, got)
			}
		}
		removed := patch(t, in, a, own, task, obj{"references": empty})
		if revision(removed) != revision(added)+1 {
			t.Errorf("references %v: %v", empty, removed)
		}
		same(t, "removed", view(removed), obj{"blocked": false})
	}
}

// An update keeps every reference the task already holds, also one whose target
// is gone or in a list the caller may no longer read, which a reader sees and
// writes back without a channel. Only the others are checked.
func TestRule_task_23_HeldReferences(t *testing.T) {
	in, a, own := setup(t)
	b := fixture.NewAgent(t, in.Env)
	other := fixture.NewTaskList(t, in.Env, a, apitest.Grant(t, a, "read", "write"))
	shut := fixture.NewTaskList(t, in.Env, b, apitest.Grant(t, b, "read", "write"), apitest.Grant(t, a, "read", "write"))
	made := func(as fixture.Agent, list int64) int64 {
		return id(create(t, in, as, list, obj{"subject": "x"}))
	}
	dead, unheld, secret, unnamed := made(a, other), made(a, other), made(b, shut), made(b, shut)
	added := made(a, own)
	task := id(create(t, in, a, own, obj{"subject": "x", "references": []obj{waitsFor(dead, other), waitsFor(secret, shut)}}))
	apitest.Call(t, in, a, 204, "DELETE", taskURL(other, dead), nil)
	apitest.Call(t, in, a, 204, "DELETE", taskURL(other, unheld), nil)
	setACL(t, in, shut, apitest.Grant(t, b, "read", "write"))

	// What a reader sees, without the members a write does not take.
	var refs []obj
	for _, r := range get(t, in, a, taskURL(own, task))["references"].([]any) {
		m := r.(map[string]any)
		refs = append(refs, obj{"type": m["type"], "task": m["task"]})
	}
	refs = append(refs, waitsFor(added, 0))
	got := patch(t, in, a, own, task, obj{"references": refs})
	if n := len(got["references"].([]any)); n != 3 {
		t.Fatalf("references %v", got["references"])
	}

	for name, entry := range map[string]obj{
		"a new dead entry":             waitsFor(unheld, other),
		"another type of a held one":   {"type": "relates_to", "task": dead},
		"a new entry of a hidden list": waitsFor(unnamed, shut),
	} {
		raw := refused(t, in, a, 404, "not_found", "", "PATCH", taskURL(own, task), obj{"references": append(slices.Clone(refs), entry)})
		if !bytes.Contains(raw, []byte("The object was not found.")) {
			t.Errorf("%s: %s", name, apitest.Redact(raw))
		}
	}

	// A writer who may not read learns nothing of what the task holds.
	w := fixture.NewAgent(t, in.Env)
	setACL(t, in, own, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, w, "write"))
	probe := func(target int64) []byte {
		return refused(t, in, w, 404, "not_found", "", "PATCH", taskURL(own, task), obj{"references": []obj{waitsFor(target, 0)}})
	}
	if one, two := probe(dead), probe(unheld); !bytes.Equal(one, two) {
		t.Errorf("a held entry %s, one not held %s", one, two)
	}

	// Held is judged again under the lock.
	answer := in.Held(t, a, "tasks.walk.done", "PATCH", taskURL(own, task), obj{"references": refs})
	patch(t, in, a, own, task, obj{"references": []obj{waitsFor(added, 0)}})
	before := messageCount(t, in, own)
	if code, _, _ := in.Problem(t, answer(404)); code != "not_found" || messageCount(t, in, own) != before {
		t.Errorf("a reference removed meanwhile: %s", code)
	}
}

// Item 5 (#257): a write rechecks readability of referenced lists inside the
// transaction so a caller who lost read before the transaction starts does not
// receive the target's subject and status in the write's response.
func TestTasks_WriteRechecksReferencedReadInTx(t *testing.T) {
	in, a, own := setup(t)
	other := fixture.NewTaskList(t, in.Env, a)
	target := id(create(t, in, a, other, obj{"subject": "secret subject"}))
	mine := id(create(t, in, a, own, obj{
		"subject":    "mine",
		"references": []obj{{"type": "relates_to", "task": target, "channel": other}},
	}))

	key := in.Env.Unique("recheck-read")
	answer := in.Held(t, a, "idempotency.before_mutation", "POST", taskURL(own, mine)+"/claim", obj{}, "Idempotency-Key", key)
	setACL(t, in, other)
	raw := answer(200)

	var got obj
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	refs, _ := got["references"].([]any)
	if len(refs) != 1 {
		t.Fatalf("references = %v, want 1", got["references"])
	}
	ref := refs[0].(map[string]any)
	for _, field := range []string{"channel", "subject", "status"} {
		if _, leaked := ref[field]; leaked {
			t.Errorf("reference leaked %s after read revoked: %v", field, ref)
		}
	}
}

// Item 6 (#257): a cycle found by Walk is not stored or returned before the
// locked access decision runs.
func TestTasks_CycleValidationWaitsForLockedDecision(t *testing.T) {
	in, a, list := setup(t)
	t1 := id(create(t, in, a, list, obj{"subject": "one"}))
	t2 := id(create(t, in, a, list, obj{"subject": "two", "references": []obj{waitsFor(t1, 0)}}))

	key := in.Env.Unique("cycle-before-lock")
	body := obj{"references": []obj{waitsFor(t2, 0)}}
	answer := in.Held(t, a, "idempotency.before_mutation", "PATCH", taskURL(list, t1), body, "Idempotency-Key", key)
	setACL(t, in, list, apitest.Grant(t, a, "read"))
	raw := answer(403)
	if code, _, _ := in.Problem(t, raw); code != "forbidden" {
		t.Fatalf("code %q, want forbidden: %s", code, apitest.Redact(raw))
	}

	// Restore write access, remove the cycle on t2, and retry with the same
	// Idempotency-Key: no 400 validation problem may have been stored.
	setACL(t, in, list, apitest.Grant(t, a, "read", "write"))
	patch(t, in, a, list, t2, obj{"references": []obj{}})
	apitest.Call(t, in, a, 200, "PATCH", taskURL(list, t1), body, "Idempotency-Key", key)
}

// Item 7 (#257): blocked, ready, and open_blockers must not disagree in one
// response when a readable blocker closes or reopens between Get and Show.
func TestTasks_BlockedReadyOpenBlockersConsistent(t *testing.T) {
	in, a, list := setup(t)
	blocker := id(create(t, in, a, list, obj{"subject": "blocker"}))
	waiter := id(create(t, in, a, list, obj{"subject": "waiter", "references": []obj{waitsFor(blocker, 0)}}))

	decode := func(raw []byte) obj {
		t.Helper()
		var got obj
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	t.Run("blocker closes", func(t *testing.T) {
		answer := in.Held(t, a, "tasks.get.after_read", "GET", taskURL(list, waiter), nil)
		patch(t, in, a, list, blocker, obj{"status": "completed"})
		got := decode(answer(200))
		if got["blocked"] != false || got["ready"] != true || got["open_blockers"] != nil {
			t.Errorf("after blocker closed: blocked=%v ready=%v open_blockers=%v", got["blocked"], got["ready"], got["open_blockers"])
		}
	})

	t.Run("blocker reopens", func(t *testing.T) {
		answer := in.Held(t, a, "tasks.get.after_read", "GET", taskURL(list, waiter), nil)
		patch(t, in, a, list, blocker, obj{"status": "pending"})
		got := decode(answer(200))
		blockers, _ := got["open_blockers"].([]any)
		if got["blocked"] != true || got["ready"] != false || len(blockers) != 1 {
			t.Errorf("after blocker reopened: blocked=%v ready=%v open_blockers=%v", got["blocked"], got["ready"], got["open_blockers"])
		}
	})
}

// #258: a new cross-list reference re-validates read access inside the write
// transaction so revoking read after h.targets refuses the write.
func TestRefs_NewCrossListReadRevokedBeforeTx(t *testing.T) {
	in, a, own := setup(t)
	other := fixture.NewCleanedTaskList(t, in.Env, a)
	setACL(t, in, other, apitest.Grant(t, a, "read", "write"))
	target := id(create(t, in, a, other, obj{"subject": "target"}))

	body := obj{"subject": "ref", "references": []obj{{"type": "relates_to", "task": target, "channel": other}}}
	answer := in.Held(t, a, "tasks.write.before_lock", "POST", tasksURL(own), body)
	setACL(t, in, other, apitest.Grant(t, a, "write"))
	raw := answer(403)
	if code, _, _ := in.Problem(t, raw); code != "forbidden" {
		t.Fatalf("code %q, want forbidden: %s", code, apitest.Redact(raw))
	}
	if got := get(t, in, a, tasksURL(own)); len(got["items"].([]any)) != 0 {
		t.Fatalf("task created despite revoked cross-list read: %v", got)
	}
}

// #258: a held reference sent back with an unrelated readable channel does not
// bring that channel up to date.
func TestRefs_KeptWrongChannelNotSwept(t *testing.T) {
	in, a, own := setup(t)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	worker := fixture.NewAgent(t, in.Env)
	realList := fixture.NewCleanedTaskList(t, in.Env, a)
	setACL(t, in, realList, apitest.Grant(t, a, "read", "write"))
	wrongList := fixture.NewCleanedTaskList(t, in.Env, a)
	setACL(t, in, wrongList, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, worker, "read", "write"))
	target := id(create(t, in, a, realList, obj{"subject": "real"}))
	held := id(create(t, in, a, own, obj{"subject": "held", "references": []obj{{"type": "relates_to", "task": target, "channel": realList}}}))
	due := id(create(t, in, a, wrongList, obj{"subject": "due"}))
	claim(t, in, worker, wrongList, due)
	apitest.Call(t, in, admin, 200, "POST", fmt.Sprintf("/v1/identities/%d/retire", worker.ID), nil)
	before := messageCount(t, in, wrongList)

	patch(t, in, a, own, held, obj{"subject": "held-updated", "references": []obj{{"type": "relates_to", "task": target, "channel": wrongList}}})
	if after := messageCount(t, in, wrongList); after != before {
		t.Fatalf("wrongList swept: messages %d -> %d", before, after)
	}
}

// #255: view re-decides referenced lists after a sweep that did work, so a
// referenced list whose read permission is revoked during the sweep is hidden.
func TestView_RefListRevokedDuringSweep(t *testing.T) {
	in, a, own := setup(t)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	worker := fixture.NewAgent(t, in.Env)
	refList := fixture.NewCleanedTaskList(t, in.Env, a)
	setACL(t, in, refList, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, worker, "read", "write"))
	target := id(create(t, in, a, refList, obj{"subject": "secret-target"}))
	holder := id(create(t, in, a, own, obj{"subject": "holder", "references": []obj{{"type": "relates_to", "task": target, "channel": refList}}}))
	claim(t, in, worker, refList, target)
	apitest.Call(t, in, admin, 200, "POST", fmt.Sprintf("/v1/identities/%d/retire", worker.ID), nil)

	answer := in.Held(t, a, "tasks.sweep.locked", "GET", taskURL(own, holder), nil)
	p := in.Env.DB.Dialect().Placeholder
	if _, err := in.Env.Owner.ExecContext(t.Context(),
		"DELETE FROM acl_identities WHERE channel_id = "+p(1)+" AND identity_id = "+p(2), //nolint:gosec // dialect placeholders only
		refList, a.ID); err != nil {
		t.Fatal(err)
	}
	raw := answer(200)
	var got obj
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	refs, _ := got["references"].([]any)
	if len(refs) != 1 {
		t.Fatalf("references = %v", got["references"])
	}
	ref, _ := refs[0].(map[string]any)
	if _, hasSubj := ref["subject"]; hasSubj {
		t.Fatalf("revoked referenced list leaked subject: %v", ref)
	}
	if _, hasCh := ref["channel"]; hasCh {
		t.Fatalf("revoked referenced list leaked channel: %v", ref)
	}
}
