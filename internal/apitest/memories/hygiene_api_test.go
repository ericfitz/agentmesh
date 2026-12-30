//go:build apitest

package memories

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

const feedbackURL = "/v1/memories/feedback"

// longAgo stands for any stored time of the past.
var longAgo = time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)

func setACL(t *testing.T, in *apitest.Instance, ch int64, acl ...access.Entry) {
	t.Helper()
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, ch, acl); err != nil {
		t.Fatal(err)
	}
}

// set writes one column of a memory's head, as the owner.
func set(t *testing.T, in *apitest.Instance, memory int64, column string, value any) {
	t.Helper()
	d := in.Env.DB.Dialect()
	if v, ok := value.(bool); ok {
		value = d.Bool(v)
	}
	if _, err := in.Env.Owner.ExecContext(t.Context(), "UPDATE memories SET "+column+" = "+d.Placeholder(1)+" WHERE id = "+d.Placeholder(2), value, memory); err != nil { //nolint:gosec // a column name of the test
		t.Fatal(err)
	}
}

func prune(t *testing.T, in *apitest.Instance, memory int64) {
	t.Helper()
	set(t, in, memory, "pruned", true)
}

func flag(t *testing.T, in *apitest.Instance, memory int64) {
	t.Helper()
	p := in.Env.DB.Dialect().Placeholder
	if _, err := in.Env.Owner.ExecContext(t.Context(), "UPDATE memories SET flagged_at = "+p(1)+", flagged_served = 0 WHERE id = "+p(2), longAgo, memory); err != nil { //nolint:gosec // dialect placeholders only
		t.Fatal(err)
	}
}

func served(t *testing.T, in *apitest.Instance, memory int64) int {
	t.Helper()
	return apitest.Count(t, in, "SELECT served_count FROM memories WHERE id = %d", memory)
}

func used(t *testing.T, in *apitest.Instance, memory int64) int {
	t.Helper()
	return apitest.Count(t, in, "SELECT used_count FROM memories WHERE id = %d", memory)
}

func flagged(t *testing.T, in *apitest.Instance, memory int64) int {
	t.Helper()
	return apitest.Count(t, in, "SELECT COUNT(*) FROM memories WHERE id = %d AND flagged_at IS NOT NULL", memory)
}

func accessed(t *testing.T, in *apitest.Instance, memory int64) (at time.Time) {
	t.Helper()
	if err := in.Env.Owner.QueryRowContext(t.Context(), fmt.Sprintf("SELECT accessed_at FROM memories WHERE id = %d", memory)).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at.UTC()
}

// pairs is a feedback body: one verdict for each memory.
func pairs(verdict string, memories ...int64) obj {
	out := []obj{}
	for _, m := range memories {
		out = append(out, obj{"memory": m, "verdict": verdict})
	}
	return obj{"feedback": out}
}

func TestRule_memory_30(t *testing.T) {
	in := apitest.StartReal(t)
	a, writer, person := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env, fixture.WithHuman())
	ch := fixture.NewMemoryChannel(t, in.Env, a, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, writer, "write"), apitest.Grant(t, person, "read"))
	memory := id(create(t, in, a, ch, obj{"content": "one"}))

	apitest.Call(t, in, person, 200, "GET", memoryURL(ch, memory), nil)
	apitest.Call(t, in, a, 200, "GET", memoryURL(ch, memory)+"/history", nil)
	apitest.Call(t, in, writer, 403, "GET", memoryURL(ch, memory), nil)
	if n := served(t, in, memory); n != 0 {
		t.Fatalf("not a serve: served %d", n)
	}
	got := apitest.Call(t, in, a, 200, "GET", memoryURL(ch, memory), nil)
	if n := served(t, in, memory); n != 1 {
		t.Errorf("served %d", n)
	}
	for _, member := range []string{"pruned", "served_count", "used_count"} {
		if _, ok := got[member]; ok {
			t.Errorf("an agent received %s", member)
		}
	}
	seen := apitest.Call(t, in, person, 200, "GET", memoryURL(ch, memory), nil)
	if seen["pruned"] != false || seen["served_count"] != float64(1) || seen["used_count"] != float64(0) {
		t.Errorf("a human received %v", seen)
	}
}

func TestRule_memory_32(t *testing.T) {
	in := apitest.StartReal(t)
	a, person := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env, fixture.WithHuman())
	ch := fixture.NewMemoryChannel(t, in.Env, a, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, person, "read"))
	began := time.Now().Add(-time.Minute)
	memory := id(create(t, in, a, ch, obj{"content": "one"}))
	for _, step := range []struct {
		name      string
		do        func()
		refreshes bool
	}{
		{"create", func() {}, true},
		{"edit", func() { edit(t, in, a, ch, memory, obj{"content": "two"}) }, true},
		{"serve", func() { apitest.Call(t, in, a, 200, "GET", memoryURL(ch, memory), nil) }, true},
		{"used", func() { apitest.Call(t, in, a, 200, "POST", feedbackURL, pairs("used", memory)) }, true},
		{"incorrect", func() { apitest.Call(t, in, a, 200, "POST", feedbackURL, pairs("incorrect", memory)) }, false},
		{"a human's read", func() { apitest.Call(t, in, person, 200, "GET", memoryURL(ch, memory), nil) }, false},
		{"history", func() { apitest.Call(t, in, a, 200, "GET", memoryURL(ch, memory)+"/history", nil) }, false},
	} {
		if step.name != "create" {
			set(t, in, memory, "accessed_at", longAgo)
		}
		step.do()
		if at := accessed(t, in, memory); at.After(began) != step.refreshes {
			t.Errorf("after %s accessed_at is %v", step.name, at)
		}
	}
}

func TestRule_memory_30_LockedHead(t *testing.T) {
	in, a, ch := setup(t)
	memory := id(create(t, in, a, ch, obj{"content": "one"}))
	tx, err := in.Env.Owner.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(t.Context(), fmt.Sprintf("SELECT id FROM memories WHERE id = %d FOR UPDATE", memory)); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	apitest.Call(t, in, a, 200, "GET", memoryURL(ch, memory), nil)
	// serveWait is a second; Oracle can take AbortGrace more to give up.
	if d := time.Since(began); d > time.Second+store.AbortGrace+2*time.Second {
		t.Errorf("answered after %v", d)
	}
	if !strings.Contains(in.LogText(), "memory serve not counted") {
		t.Error("the failed serve was not logged")
	}
}

func TestRule_memory_31(t *testing.T) {
	in := apitest.StartReal(t)
	red := fixture.NewScope(t, in.Env, in.Env.Unique("red"))
	blue := fixture.NewScope(t, in.Env, in.Env.Unique("blue"))
	a := fixture.NewAgent(t, in.Env, fixture.WithScope(red))
	other := fixture.NewAgent(t, in.Env, fixture.WithScope(blue))
	ch := fixture.NewMemoryChannel(t, in.Env, a, apitest.Grant(t, a, "read", "write"))
	mine := id(create(t, in, a, ch, obj{"content": "mine"}))
	gone := id(create(t, in, a, ch, obj{"content": "gone"}))
	prune(t, in, gone)
	theirs := id(create(t, in, other, fixture.NewMemoryChannel(t, in.Env, other), obj{"content": "theirs"}))
	list := fixture.NewTaskList(t, in.Env, a)
	var task int64
	for task == 0 || task == mine || task == gone {
		task = id(apitest.Call(t, in, a, 201, "POST", fmt.Sprintf("/v1/channels/%d/tasks", list), obj{"subject": "t"}))
	}

	var first []byte
	for name, memory := range map[string]int64{"a task": task, "another team's": theirs, "pruned": gone, "unknown": absent} {
		raw := refused(t, in, a, 404, "not_found", "feedback[0].memory", "POST", feedbackURL, pairs("used", memory))
		if first == nil {
			first = raw
		} else if !bytes.Equal(first, raw) {
			t.Errorf("%s: the not_found differs: %s", name, apitest.Redact(raw))
		}
	}
	if used(t, in, gone) != 0 || used(t, in, theirs) != 0 {
		t.Error("a refused feedback was counted")
	}
	// Nothing is applied when one pair is bad.
	refused(t, in, a, 404, "not_found", "feedback[1].memory", "POST", feedbackURL, pairs("incorrect", mine, gone))
	if flagged(t, in, mine) != 0 {
		t.Error("a mixed request flagged a memory")
	}
	// Request validation answers an unknown verdict before any id is judged.
	refused(t, in, a, 400, "validation", "feedback[0].verdict", "POST", feedbackURL,
		obj{"feedback": []obj{{"memory": mine, "verdict": "liked"}, {"memory": absent, "verdict": "used"}}})

	// The same key counts once.
	key := []string{"Idempotency-Key", in.Env.Unique("feedback")}
	for range 2 {
		if got := apitest.Call(t, in, a, 200, "POST", feedbackURL, pairs("used", mine, mine), key...); got["applied"] != float64(2) {
			t.Errorf("answer %v", got)
		}
	}
	if n := used(t, in, mine); n != 1 {
		t.Errorf("used %d, want 1", n)
	}

	// A human may name a pruned memory.
	person := fixture.NewAgent(t, in.Env, fixture.WithHuman(), fixture.WithAdmin())
	allowed := fixture.NewMemoryChannel(t, in.Env, a, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, person, "read"))
	hidden := id(create(t, in, a, allowed, obj{"content": "pruned"}))
	prune(t, in, hidden)
	apitest.Call(t, in, person, 200, "POST", feedbackURL, pairs("used", hidden))
	if used(t, in, hidden) != 1 {
		t.Error("a human's feedback on a pruned memory was not counted")
	}
	// An administrator without read is told nothing.
	refused(t, in, person, 404, "not_found", "feedback[0].memory", "POST", feedbackURL, pairs("used", mine))

	// A replay only echoes the request: it is the same whatever became of the
	// memory or of the caller's read since, so it tells nothing of either.
	for name, since := range map[string]func(memory int64){
		"deleted":    func(memory int64) { remove(t, in, a, ch, memory) },
		"pruned":     func(memory int64) { prune(t, in, memory) },
		"unreadable": func(int64) { setACL(t, in, ch, apitest.Grant(t, a, "write")) },
	} {
		setACL(t, in, ch, apitest.Grant(t, a, "read", "write"))
		memory := id(create(t, in, a, ch, obj{"content": name}))
		key := []string{"Idempotency-Key", in.Env.Unique(name)}
		apitest.Call(t, in, a, 200, "POST", feedbackURL, pairs("used", memory), key...)
		since(memory)
		if status, raw := in.Do(t, "POST", feedbackURL, &a, pairs("used", memory), key...); status != 200 || string(raw) != `{"applied":1}`+"\n" {
			t.Errorf("replay, %s: %d %s", name, status, apitest.Redact(raw))
		}
	}
}

// answer is a response without the header that tells the time.
func answer(t *testing.T, in *apitest.Instance, a fixture.Agent, method, path, body string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, in.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	req.Header.Set("X-Request-Id", fixedID)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := in.Client.Do(req)
	if err != nil {
		t.Fatal("the request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	header := resp.Header.Clone()
	header.Del("Date")
	return resp.StatusCode, header, string(raw)
}

func TestRule_memory_41(t *testing.T) {
	in, a, ch := setup(t)
	deleted := id(create(t, in, a, ch, obj{"content": "deleted"}))
	remove(t, in, a, ch, deleted)
	pruned := id(create(t, in, a, ch, obj{"content": "pruned"}))
	prune(t, in, pruned)

	ops := []struct{ method, path, body string }{
		{"GET", "", ""},
		{"GET", "/history", ""},
		{"PATCH", "", `{"content":"changed"}`},
		{"PATCH", "", `{"content":"changed","if_revision":7}`},
		{"DELETE", "", ""},
	}
	for _, op := range ops {
		ws, wh, wb := answer(t, in, a, op.method, memoryURL(ch, deleted)+op.path, op.body)
		gs, gh, gb := answer(t, in, a, op.method, memoryURL(ch, pruned)+op.path, op.body)
		if ws != 404 || gs != ws || gb != wb || !reflect.DeepEqual(gh, wh) {
			t.Errorf("%s %s: pruned %d %v %s, deleted %d %v %s", op.method, op.path, gs, gh, gb, ws, wh, wb)
		}
	}
	feedback := func(memory int64) (int, http.Header, string) {
		return answer(t, in, a, "POST", feedbackURL, fmt.Sprintf(`{"feedback":[{"memory":%d,"verdict":"used"}]}`, memory))
	}
	ws, wh, wb := feedback(deleted)
	if gs, gh, gb := feedback(pruned); gs != ws || gb != wb || !reflect.DeepEqual(gh, wh) {
		t.Errorf("feedback: pruned %d %s, deleted %d %s", gs, gb, ws, wb)
	}
	if n := apitest.Count(t, in, "SELECT revision FROM memories WHERE id = %d", pruned); n != 1 || served(t, in, pruned) != 0 || used(t, in, pruned) != 0 {
		t.Error("a refused operation changed the pruned memory")
	}

	person := fixture.NewAgent(t, in.Env, fixture.WithHuman())
	setACL(t, in, ch, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, person, "read", "write"))
	if got := apitest.Call(t, in, person, 200, "GET", memoryURL(ch, pruned), nil); got["pruned"] != true {
		t.Errorf("a human's read %v", got)
	}
	apitest.Call(t, in, person, 200, "GET", memoryURL(ch, pruned)+"/history", nil)
	// An edit by a human leaves it pruned.
	if got := edit(t, in, person, ch, pruned, obj{"content": "fixed"}); got["pruned"] != true {
		t.Errorf("a human's edit %v", got)
	}
	remove(t, in, person, ch, pruned)
}

func TestRule_memory_41_History(t *testing.T) {
	in, a, ch := setup(t)
	oldest := id(create(t, in, a, ch, obj{"content": "oldest"}))
	kept := create(t, in, a, ch, obj{"content": "kept"})
	newest := id(create(t, in, a, ch, obj{"content": "newest"}))
	edit(t, in, a, ch, newest, obj{"content": "newer"})
	prune(t, in, oldest)
	prune(t, in, newest)

	url := fmt.Sprintf("/v1/channels/%d/messages", ch)
	items, _ := apitest.Call(t, in, a, 200, "GET", url, nil)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("an agent received %d messages, want 1", len(items))
	}
	m, _ := items[0].(map[string]any)
	if mem, _ := m["memory"].(map[string]any); mem["id"] != kept["id"] {
		t.Errorf("message %v", m)
	}

	person := fixture.NewAgent(t, in.Env, fixture.WithHuman())
	setACL(t, in, ch, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, person, "read"))
	all, _ := apitest.Call(t, in, person, 200, "GET", url, nil)["items"].([]any)
	if len(all) != 4 {
		t.Errorf("a human received %d messages, want 4", len(all))
	}
}

func TestRule_memory_41_Replay(t *testing.T) {
	in, a, ch := setup(t)
	createKey := []string{"Idempotency-Key", in.Env.Unique("create")}
	editKey := []string{"Idempotency-Key", in.Env.Unique("edit")}
	memory := id(create(t, in, a, ch, obj{"content": "one"}, createKey...))
	edit(t, in, a, ch, memory, obj{"content": "two"}, editKey...)
	prune(t, in, memory)
	requireReceipt(t, create(t, in, a, ch, obj{"content": "one"}, createKey...), memory, 1)
	requireReceipt(t, edit(t, in, a, ch, memory, obj{"content": "two"}, editKey...), memory, 2)
}

func TestRule_memory_42(t *testing.T) {
	in := apitest.StartReal(t)
	a, stranger := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	person, reader, writer := fixture.NewAgent(t, in.Env, fixture.WithHuman()), fixture.NewAgent(t, in.Env, fixture.WithHuman()), fixture.NewAgent(t, in.Env, fixture.WithHuman())
	ch := fixture.NewMemoryChannel(t, in.Env, a,
		apitest.Grant(t, a, "read", "write"), apitest.Grant(t, person, "read", "write"), apitest.Grant(t, reader, "read"), apitest.Grant(t, writer, "write"))
	memory := id(create(t, in, a, ch, obj{"content": "one"}))
	restore, clearFlag := memoryURL(ch, memory)+"/restore", memoryURL(ch, memory)+"/clear-flag"
	prune(t, in, memory)
	flag(t, in, memory)
	set(t, in, memory, "accessed_at", longAgo)

	for _, url := range []string{restore, clearFlag} {
		if got := apitest.Call(t, in, a, 403, "POST", url, nil); got["detail"] != "Only a human may do this." {
			t.Errorf("an agent with write: %v", got["detail"])
		}
		if got := apitest.Call(t, in, reader, 403, "POST", url, nil); got["detail"] != "The channel requires the write permission." {
			t.Errorf("a human without write: %v", got["detail"])
		}
		refused(t, in, stranger, 404, "not_found", "", "POST", url, nil)
	}
	if n := apitest.Count(t, in, "SELECT COUNT(*) FROM memories WHERE id = %d AND flagged_at IS NOT NULL AND accessed_at < CURRENT_TIMESTAMP", memory); n != 1 {
		t.Fatal("a refused call changed the memory")
	}

	messages := messageCount(t, in, ch)
	cleared := apitest.Call(t, in, person, 200, "POST", clearFlag, nil)
	if cleared["incorrect"] != false || cleared["pruned"] != true || !accessed(t, in, memory).Equal(longAgo) {
		t.Errorf("cleared %v", cleared)
	}
	refused(t, in, person, 400, "validation", "memory_id", "POST", clearFlag, nil)
	flag(t, in, memory)
	key := []string{"Idempotency-Key", in.Env.Unique("restore")}
	for range 2 {
		got := apitest.Call(t, in, person, 200, "POST", restore, nil, key...)
		if got["pruned"] != false || got["incorrect"] != false || got["revision"] != float64(1) || !accessed(t, in, memory).After(longAgo) {
			t.Errorf("restored %v", got)
		}
	}
	refused(t, in, person, 400, "validation", "memory_id", "POST", restore, nil)
	if n := messageCount(t, in, ch); n != messages {
		t.Errorf("restoring wrote %d messages", n-messages)
	}
	apitest.Call(t, in, a, 200, "GET", memoryURL(ch, memory), nil)

	// Without read the answer is the receipt (access-24).
	prune(t, in, memory)
	requireReceipt(t, apitest.Call(t, in, writer, 200, "POST", restore, nil), memory, 1)
	refused(t, in, person, 404, "not_found", "", "POST", memoryURL(ch, absent)+"/restore", nil)
}

func TestUseCase_WrongMemory(t *testing.T) {
	in := apitest.StartReal(t)
	author, other := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	ch := fixture.NewMemoryChannel(t, in.Env, author, apitest.Grant(t, author, "read", "write"), apitest.Grant(t, other, "read"))
	memory := id(create(t, in, author, ch, obj{"content": "Deploy from the laptop."}))

	apitest.Call(t, in, other, 200, "POST", feedbackURL, pairs("incorrect", memory))
	if got := apitest.Call(t, in, other, 200, "GET", memoryURL(ch, memory), nil); got["incorrect"] != true {
		t.Errorf("after the flag %v", got)
	}
	items, _ := apitest.Call(t, in, other, 200, "GET", memoryURL(ch, memory)+"/history", nil)["items"].([]any)
	if first, _ := items[0].(map[string]any); first["incorrect"] != true {
		t.Errorf("history after the flag %v", first)
	}
	if got := edit(t, in, author, ch, memory, obj{"content": "Deploy from CI."}); got["incorrect"] != false {
		t.Errorf("after the edit %v", got)
	}
	if got := apitest.Call(t, in, other, 200, "GET", memoryURL(ch, memory), nil); got["incorrect"] != false {
		t.Errorf("read after the edit %v", got)
	}
	log := in.LogText()
	if !strings.Contains(log, "memory feedback") || !strings.Contains(log, fmt.Sprintf("%d:incorrect", memory)) || strings.Contains(log, "laptop") {
		t.Error("the feedback log line is wrong")
	}
}

// TestMemoryFeedback_DeleteBetweenCheckAndUpdate: a memory deleted between
// judge and Feedback answers structured not_found naming the vanished pair and
// rolls back the whole batch (#262).
func TestMemoryFeedback_DeleteBetweenCheckAndUpdate(t *testing.T) {
	in := apitest.StartReal(t)
	a, b := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	ch := fixture.NewMemoryChannel(t, in.Env, a, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, b, "read", "write"))
	first := id(create(t, in, a, ch, obj{"content": "keep"}))
	second := id(create(t, in, a, ch, obj{"content": "delete me"}))

	reached, release := hook.Pause(t, "memories.feedback.before_update")
	type result struct {
		status int
		body   obj
	}
	done := make(chan result, 1)
	go func() {
		st, raw := in.Do(t, "POST", feedbackURL, &a, pairs("used", first, second))
		var body obj
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("decode feedback response: %v", err)
		}
		done <- result{st, body}
	}()
	select {
	case <-reached:
	case got := <-done:
		t.Fatalf("feedback finished before hook: %d %v", got.status, got.body)
	case <-time.After(30 * time.Second):
		t.Fatal("feedback did not reach hook")
	}
	apitest.Call(t, in, b, 204, "DELETE", memoryURL(ch, second), nil)
	release()

	got := <-done
	if got.status != 404 || got.body["code"] != "not_found" {
		t.Fatalf("status %d body %v, want 404 not_found", got.status, got.body)
	}
	errs, _ := got.body["errors"].([]any)
	if len(errs) != 1 {
		t.Fatalf("errors %v, want 1 entry naming feedback[1].memory", got.body["errors"])
	}
	entry, _ := errs[0].(map[string]any)
	if entry["member"] != "feedback[1].memory" || entry["reason"] != "not_found" {
		t.Fatalf("error entry %v, want feedback[1].memory not_found", entry)
	}
	if n := used(t, in, first); n != 0 {
		t.Fatalf("first memory used_count = %d, want 0 (rollback)", n)
	}
}
