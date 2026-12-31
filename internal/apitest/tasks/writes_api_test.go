//go:build apitest

package tasks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

type obj = map[string]any

const absent = int64(987654321)

// fixedID makes two problems of the same cause byte-identical.
const fixedID = "65c0c702-d695-48ec-9379-f56f41948602"

func tasksURL(list int64) string { return fmt.Sprintf("/v1/channels/%d/tasks", list) }

func taskURL(list, task int64) string { return fmt.Sprintf("%s/%d", tasksURL(list), task) }

func setup(t *testing.T, mods ...func(*config.Config)) (*apitest.Instance, fixture.Agent, int64) {
	t.Helper()
	in := apitest.StartReal(t, mods...)
	a := fixture.NewAgent(t, in.Env)
	return in, a, fixture.NewTaskList(t, in.Env, a)
}

// call sends one write and requires status want; the answer is the decoded body.
func create(t *testing.T, in *apitest.Instance, a fixture.Agent, list int64, body obj, hdr ...string) obj {
	t.Helper()
	return apitest.Call(t, in, a, 201, "POST", tasksURL(list), body, hdr...)
}

func patch(t *testing.T, in *apitest.Instance, a fixture.Agent, list, task int64, body any) obj {
	t.Helper()
	return apitest.Call(t, in, a, 200, "PATCH", taskURL(list, task), body)
}

func claim(t *testing.T, in *apitest.Instance, a fixture.Agent, list, task int64, hdr ...string) obj {
	t.Helper()
	return apitest.Call(t, in, a, 200, "POST", taskURL(list, task)+"/claim", obj{}, hdr...)
}

func id(o obj) int64 { n, _ := o["id"].(float64); return int64(n) }

func revision(o obj) int { n, _ := o["revision"].(float64); return int(n) }

// refused requires a problem of the status and code that names member ("" names none).
func refused(t *testing.T, in *apitest.Instance, a fixture.Agent, status int, code, member, method, path string, body any) []byte {
	t.Helper()
	got, raw := in.Do(t, method, path, &a, body, "X-Request-Id", fixedID)
	if got != status {
		t.Fatalf("%s HTTP %d %s, want %d", method, got, apitest.Redact(raw), status)
	}
	c, _, errs := in.Problem(t, raw)
	if c != code || (member != "" && (len(errs) != 1 || errs[0]["member"] != member)) {
		t.Fatalf("%s %s %v, want %s naming %q", method, c, errs, code, member)
	}
	return raw
}

func messageCount(t *testing.T, in *apitest.Instance, list int64) int {
	t.Helper()
	return apitest.Count(t, in, "SELECT COUNT(*) FROM messages WHERE channel_id = %d", list)
}

func TestRule_task_18(t *testing.T) {
	in, a, list := setup(t)
	chat := fixture.NewChannel(t, in.Env, a)
	refused(t, in, a, 400, "validation", "channel_id", "POST", tasksURL(chat), obj{"subject": "x"})
	hidden := fixture.NewTaskList(t, in.Env, fixture.NewAgent(t, in.Env), []access.Entry{}...)
	refused(t, in, a, 404, "not_found", "", "POST", tasksURL(hidden), obj{"subject": "x"})
	other := id(create(t, in, a, fixture.NewTaskList(t, in.Env, a), obj{"subject": "elsewhere"}))
	var first []byte
	for _, task := range []int64{other, absent} {
		for _, r := range []struct {
			method, path string
			body         obj
		}{
			{"PATCH", taskURL(list, task), obj{"subject": "y"}},
			{"POST", taskURL(list, task) + "/claim", obj{}},
			{"POST", taskURL(list, task) + "/release", obj{}},
		} {
			raw := refused(t, in, a, 404, "not_found", "", r.method, r.path, r.body)
			if first == nil {
				first = raw
			} else if !bytes.Equal(first, raw) {
				t.Errorf("%s %s: the not_found differs", r.method, apitest.Redact(raw))
			}
		}
	}
}

func TestRule_task_11(t *testing.T) {
	in := apitest.StartReal(t)
	scope := fixture.NewScope(t, in.Env, in.Env.Unique("mine"))
	a := fixture.NewAgent(t, in.Env, fixture.WithScope(scope))
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	list := fixture.NewTaskList(t, in.Env, a)
	retired := fixture.NewAgent(t, in.Env, fixture.WithScope(scope))
	apitest.Call(t, in, admin, 200, "POST", fmt.Sprintf("/v1/identities/%d/retire", retired.ID), nil)
	unseen := fixture.NewAgent(t, in.Env, fixture.WithScope(fixture.NewScope(t, in.Env, in.Env.Unique("theirs"))))
	server := int64(apitest.Count(t, in, "SELECT id FROM identities WHERE kind = 'server'"))
	task := id(create(t, in, a, list, obj{"subject": "x", "owner": a.ID}))

	var first []byte
	for _, owner := range []int64{retired.ID, server, absent, unseen.ID} {
		for _, r := range []struct{ method, path string }{{"POST", tasksURL(list)}, {"PATCH", taskURL(list, task)}} {
			body := obj{"owner": owner}
			if r.method == "POST" {
				body["subject"] = "x"
			}
			raw := refused(t, in, a, 400, "validation", "owner", r.method, r.path, body)
			if first == nil {
				first = raw
			} else if !bytes.Equal(first, raw) {
				t.Errorf("owner %d by %s: the validation differs", owner, r.method)
			}
		}
	}
	refused(t, in, a, 400, "validation", "owner", "PATCH", taskURL(list, id(create(t, in, a, list, obj{"subject": "y"}))), obj{"status": "in_progress"})
	// The check is made also when the owner named is the task's owner already:
	// an administrator named one that a cannot see.
	patch(t, in, admin, list, task, obj{"owner": unseen.ID})
	if raw := refused(t, in, a, 400, "validation", "owner", "PATCH", taskURL(list, task), obj{"owner": unseen.ID}); !bytes.Equal(first, raw) {
		t.Error("the unchanged owner's validation differs")
	}
}

func TestRule_task_12_api_72(t *testing.T) {
	in, a, _ := setup(t)
	b, writer := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	list := fixture.NewTaskList(t, in.Env, a, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, b, "read", "write"), apitest.Grant(t, writer, "write"))
	task := id(create(t, in, a, list, obj{"subject": "x"}))
	path := taskURL(list, task) + "/claim"
	claim(t, in, a, list, task)
	reader := refused(t, in, b, 409, "conflict", "", "POST", path, obj{})
	blind := refused(t, in, writer, 409, "conflict", "", "POST", path, obj{})
	var p obj
	if err := json.Unmarshal(reader, &p); err != nil || p["detail"] != "not_pending" || p["retryable"] != false {
		t.Errorf("conflict %v", p)
	}
	if !bytes.Equal(reader, blind) {
		t.Error("the conflict differs for a caller without read")
	}
	// A write reclaims an abandoned task first: no read comes between.
	patch(t, in, a, list, task, obj{"leased_until": time.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")})
	expireLease(t, in, task)
	if got := claim(t, in, b, list, task); got["owner"] != float64(b.ID) {
		t.Errorf("claim of an abandoned task %v", got)
	}
}

func TestRule_task_60_access_24(t *testing.T) {
	in, a, _ := setup(t)
	writer := fixture.NewAgent(t, in.Env)
	list := fixture.NewTaskList(t, in.Env, a, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, writer, "write"))
	receipt := func(o obj, rev int) {
		t.Helper()
		if len(o) != 2 || id(o) <= 0 || revision(o) != rev {
			t.Fatalf("receipt members %v, want id and revision %d", slices.Collect(maps.Keys(o)), rev)
		}
	}
	made := create(t, in, writer, list, obj{"subject": "x"})
	receipt(made, 1)
	task := id(made)
	receipt(patch(t, in, writer, list, task, obj{"subject": "y"}), 2)
	receipt(patch(t, in, writer, list, task, obj{}), 2)
	receipt(claim(t, in, writer, list, task), 3)
	receipt(apitest.Call(t, in, writer, 200, "POST", taskURL(list, task)+"/release", nil), 4)

	create(t, in, a, list, obj{"subject": "c", "comment": true, "parent": task})
	full := patch(t, in, a, list, task, obj{})
	if full["ready"] != true || full["depth"] != float64(1) || full["comment_count"] != float64(1) || full["blocked"] != false ||
		full["deferred"] != false || full["subject"] != "y" || full["status"] != "pending" || full["updated_by"] != float64(writer.ID) {
		t.Errorf("task for a reader %v", full)
	}
}

func TestRule_task_61_api_04(t *testing.T) {
	in, a, list := setup(t)
	parent := id(create(t, in, a, list, obj{"subject": "p"}))
	task := id(create(t, in, a, list, obj{"subject": "x", "metadata": obj{"keep": "1", "drop": "2"}}))
	until := time.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
	values := obj{"description": "d", "owner": a.ID, "priority": 2, "parent": parent, "leased_until": until}
	body := maps.Clone(values)
	body["status"] = "in_progress"
	got := patch(t, in, a, list, task, body)
	present := func(o obj, want bool) {
		t.Helper()
		for k := range values {
			if _, ok := o[k]; ok != want {
				t.Errorf("%s present %v, want %v", k, ok, want)
			}
		}
	}
	present(got, true)
	// Absent keeps each value.
	present(patch(t, in, a, list, task, obj{"subject": "z"}), true)
	for _, member := range []string{"subject", "status"} {
		refused(t, in, a, 400, "validation", member, "PATCH", taskURL(list, task), obj{member: nil})
	}
	// A year the server cannot render in UTC is refused, not a failure.
	refused(t, in, a, 400, "validation", "", "PATCH", taskURL(list, task), obj{"leased_until": "9999-12-31T23:00:00-05:00"})

	// null removes: an in_progress task needs its owner, so it goes back first.
	cleared := maps.Clone(values)
	for k := range cleared {
		cleared[k] = nil
	}
	cleared["status"] = "pending"
	present(patch(t, in, a, list, task, cleared), false)
	refused(t, in, a, 400, "validation", "", "POST", taskURL(list, task)+"/claim", obj{"leased_until": "9999-12-31T23:00:00-05:00"})

	merged := patch(t, in, a, list, task, obj{"metadata": obj{"drop": nil, "add": "3"}})
	if m, _ := merged["metadata"].(obj); !maps.Equal(m, obj{"keep": "1", "add": "3"}) {
		t.Errorf("merged metadata %v", merged["metadata"])
	}
	removed := patch(t, in, a, list, task, obj{"metadata": nil})
	if _, ok := removed["metadata"]; ok {
		t.Error("metadata: null kept the metadata")
	}
	messages := messageCount(t, in, list)
	if same := patch(t, in, a, list, task, obj{}); revision(same) != revision(removed) || messageCount(t, in, list) != messages {
		t.Errorf("{} wrote revision %d", revision(same))
	}
}

func TestRule_glossary_06_Tasks(t *testing.T) {
	in, a, list := setup(t)
	empty := func(o obj, members ...string) {
		t.Helper()
		for _, m := range members {
			if v, ok := o[m]; ok {
				t.Errorf("%s is %v, want absent", m, v)
			}
		}
	}
	made := create(t, in, a, list, obj{"subject": "x", "description": "", "metadata": obj{"k": ""}, "context": obj{"c": ""}})
	empty(made, "description", "metadata", "context", "owner", "priority", "parent")
	task := id(made)
	patch(t, in, a, list, task, obj{"description": "d", "metadata": obj{"k": "v"}})
	empty(patch(t, in, a, list, task, obj{"description": "", "metadata": obj{"k": ""}}), "description", "metadata")
}

func TestRule_api_30_StoredBytes(t *testing.T) {
	in, a, list := setup(t, func(c *config.Config) { c.MaxRequestBytes, c.RateWriteBytesPerMinute = 16384, 16384 })
	task := id(create(t, in, a, list, obj{"subject": "x", "description": strings.Repeat("d", 6000)}))
	key := []string{"Idempotency-Key", in.Env.Unique("claim")}
	claim(t, in, a, list, task, key...)
	for range 3 {
		claim(t, in, a, list, task, key...) // a replay writes nothing and pays nothing
	}
	if same := patch(t, in, a, list, task, obj{}); revision(same) != 2 {
		t.Fatalf("no-change update answered revision %d", revision(same))
	}
	// Fits only if neither was charged the task's stored size.
	create(t, in, a, list, obj{"subject": "y", "description": strings.Repeat("d", 3000)})
	// The bucket refills by the clock, 6000 bytes in 22 s, and the steps above can
	// take that long: spend it until under 3000 bytes are left.
	for range 10 {
		if in.JSON(t, "POST", tasksURL(list), &a, obj{"subject": "z", "description": strings.Repeat("d", 3000)}, nil) != 201 {
			break
		}
	}
	messages := messageCount(t, in, list)
	refusedKey := in.Env.Unique("release")
	req, err := http.NewRequestWithContext(t.Context(), "POST", in.URL+taskURL(list, task)+"/release", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", refusedKey)
	resp, err := in.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Errorf("over the limit: HTTP %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if n := apitest.Count(t, in, "SELECT COUNT(*) FROM idem_receipts WHERE idem_key = '%s'", refusedKey); n != 0 {
		t.Errorf("%d receipts for a refused charge", n)
	}
	if got := messageCount(t, in, list); got != messages {
		t.Errorf("messages %d, want %d", got, messages)
	}
	if n := apitest.Count(t, in, "SELECT revision FROM tasks WHERE id = %d", task); n != 2 {
		t.Errorf("revision %d after a refused write", n)
	}
}

func TestRule_api_51_TaskReplay(t *testing.T) {
	in, a, _ := setup(t)
	b := fixture.NewAgent(t, in.Env)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	list := fixture.NewTaskList(t, in.Env, a, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, b, "read", "write"))
	key := func() []string { return []string{"Idempotency-Key", in.Env.Unique("replay")} }

	createKey := key()
	made := create(t, in, a, list, obj{"subject": "x"}, createKey...)
	messages := messageCount(t, in, list)
	again := create(t, in, a, list, obj{"subject": "x"}, createKey...)
	if id(again) != id(made) || revision(again) != 1 || again["subject"] != "x" || messageCount(t, in, list) != messages {
		t.Fatalf("replay %v", again)
	}

	// A stored conflict replays, also when the write would now succeed.
	claim(t, in, b, list, id(made))
	conflictKey := key()
	path := taskURL(list, id(made)) + "/claim"
	apitest.Call(t, in, a, 409, "POST", path, obj{}, conflictKey...)
	apitest.Call(t, in, a, 200, "POST", taskURL(list, id(made))+"/release", obj{})
	if res := apitest.Call(t, in, a, 409, "POST", path, obj{}, conflictKey...); res["code"] != "conflict" {
		t.Errorf("replayed %v", res["code"])
	}

	// An assignment whose owner retired since returns its first result.
	owner := fixture.NewAgent(t, in.Env)
	assignKey := key()
	assign := obj{"owner": owner.ID}
	first := apitest.Call(t, in, a, 200, "PATCH", taskURL(list, id(made)), assign, assignKey...)
	apitest.Call(t, in, admin, 200, "POST", fmt.Sprintf("/v1/identities/%d/retire", owner.ID), nil)
	second := apitest.Call(t, in, a, 200, "PATCH", taskURL(list, id(made)), assign, assignKey...)
	if revision(second) != revision(first) || second["owner"] != float64(owner.ID) {
		t.Errorf("replayed assignment %v", second)
	}

	// Without read the replay is the receipt.
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, list, []access.Entry{apitest.Grant(t, a, "write")}); err != nil {
		t.Fatal(err)
	}
	if blind := create(t, in, a, list, obj{"subject": "x"}, createKey...); len(blind) != 2 || id(blind) != id(made) || revision(blind) != 1 {
		t.Errorf("replay without read %v", blind)
	}
}

// A refused claim says the same word when it is replayed (task-12, api-52).
func TestRule_task_12_api_52_ReplayedWord(t *testing.T) {
	in, a, list := setup(t)
	blocker := id(create(t, in, a, list, obj{"subject": "blocker"}))
	for word, body := range map[string]obj{
		"not_pending": {"subject": "x"}, // claimed below
		"owned":       {"subject": "x", "owner": fixture.NewAgent(t, in.Env).ID},
		"blocked":     {"subject": "x", "references": []obj{waitsFor(blocker, 0)}},
		"deferred":    {"subject": "x", "deferred": true},
		"comment":     {"subject": "x", "comment": true, "parent": blocker},
	} {
		task := id(create(t, in, a, list, body))
		if word == "not_pending" {
			claim(t, in, a, list, task)
		}
		path := taskURL(list, task) + "/claim"
		key := in.Env.Unique(word)
		var answers [2][]byte
		for i := range answers {
			status, raw := in.Do(t, "POST", path, &a, obj{}, "Idempotency-Key", key)
			if status != 409 {
				t.Fatalf("%s: HTTP %d %s", word, status, apitest.Redact(raw))
			}
			_, _, errs := in.Problem(t, raw)
			if len(errs) != 1 || errs[0]["reason"] != word {
				t.Errorf("%s: errors %v", word, errs)
			}
			answers[i] = problemBody(t, raw)
		}
		if !bytes.Equal(answers[0], answers[1]) {
			t.Errorf("%s: replayed %s, first %s", word, answers[1], answers[0])
		}
	}
}

// Item 1 (#255): tasks write authorizer checks channel access before the
// session header, matching send_message and kit.Session's contract.
func TestTasks_AuthorizeChannelBeforeSession(t *testing.T) {
	in, a, list := setup(t)
	sid := fixture.OpenSession(t, in.Env, a)
	key := in.Env.Unique("auth-before-session")
	body := obj{"subject": "once"}
	hdr := []string{"Idempotency-Key", key, "Agentmesh-Session", sid}
	create(t, in, a, list, body, hdr...)

	answer := in.Held(t, a, "idempotency.before_claim", "POST", tasksURL(list), body, hdr...)
	setACL(t, in, list, apitest.Grant(t, a, "read"))
	if st, raw := in.Do(t, "DELETE", "/v1/sessions/"+sid, &a, nil); st != 204 {
		t.Fatalf("close session HTTP %d %s", st, apitest.Redact(raw))
	}
	raw := answer(403)
	if code, _, _ := in.Problem(t, raw); code != "forbidden" {
		t.Fatalf("code %q, want forbidden: %s", code, apitest.Redact(raw))
	}
}

// TestRule_task_19_VisibleSubject: a subject nobody can see is refused on a
// task, a comment and an update; other writing systems and emoji are not.
func TestRule_task_19_VisibleSubject(t *testing.T) {
	in, a, list := setup(t)
	task := id(create(t, in, a, list, obj{"subject": "日本語"}))
	create(t, in, a, list, obj{"subject": "\U0001F469\u200D\U0001F4BB"})
	for _, blank := range []string{" ", "\u00a0\u3000", "\u200b\u200d\ufeff", "\u3164", "\u2800", "\u0301", "\U0001D159\uFFFC"} {
		refused(t, in, a, 400, "validation", "subject", "POST", tasksURL(list), obj{"subject": blank})
		refused(t, in, a, 400, "validation", "subject", "POST", tasksURL(list), obj{"comment": true, "parent": task, "subject": blank})
		refused(t, in, a, 400, "validation", "subject", "PATCH", taskURL(list, task), obj{"subject": blank})
	}
}
