//go:build apitest

package identity

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

func scopeDo(t *testing.T, in *apitest.Instance, a fixture.Agent, id int64, verb string) (int, []byte) {
	t.Helper()
	return in.Do(t, "POST", fmt.Sprintf("/v1/scopes/%d/%s", id, verb), &a, nil)
}

func scopeOK(t *testing.T, in *apitest.Instance, a fixture.Agent, id int64, verb string) (s api.Scope) {
	t.Helper()
	if status := in.JSON(t, "POST", fmt.Sprintf("/v1/scopes/%d/%s", id, verb), &a, nil, &s); status != 200 || s.Id != id {
		t.Fatalf("%s: %d %+v", verb, status, s)
	}
	return s
}

func scopeRefused(t *testing.T, in *apitest.Instance, status int, raw []byte, want int, code string) {
	t.Helper()
	if got, retryable, _ := in.Problem(t, raw); status != want || got != code || retryable {
		t.Fatalf("%d %s, want %d %s", status, apitest.Redact(raw), want, code)
	}
}

// TestRule_access_34_Lifecycle: open, done, retired; retiring takes the scope's
// agents and channels and nothing else.
func TestRule_access_34_Lifecycle(t *testing.T) {
	in := apitest.StartReal(t)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	name, near := in.Env.Unique("team"), in.Env.Unique("near")
	scope, other := fixture.NewScope(t, in.Env, name), fixture.NewScope(t, in.Env, near)
	a, b := fixture.NewAgent(t, in.Env, fixture.WithScope(scope)), fixture.NewAgent(t, in.Env, fixture.WithScope(scope))
	c := fixture.NewAgent(t, in.Env, fixture.WithScope(other))
	create := func(who fixture.Agent, name string) int64 {
		t.Helper()
		var made api.ChannelReceipt
		if status := in.JSON(t, "POST", "/v1/channels", &who, map[string]any{"name": name, "kind": "chat"}, &made); status != 201 {
			t.Fatalf("create channel: %d", status)
		}
		return made.Id
	}
	ch, kept := create(a, name+"/room"), create(c, near+"/room")

	status, raw := scopeDo(t, in, admin, scope, "retire")
	scopeRefused(t, in, status, raw, 409, "conflict")
	done := scopeOK(t, in, admin, scope, "done")
	if done.State != "done" || done.DoneAt == nil || done.RetiredAt != nil {
		t.Fatalf("done: %+v", done)
	}
	if again := scopeOK(t, in, admin, scope, "done"); !reflect.DeepEqual(again, done) {
		t.Fatalf("done again: %+v, want %+v", again, done)
	}
	status, raw = in.Do(t, "POST", "/v1/identities", &admin, map[string]any{"name": in.Env.Unique("late"), "kind": "agent", "scope": scope})
	scopeRefused(t, in, status, raw, 409, "conflict")
	status, raw = in.Do(t, "POST", "/v1/channels", &a, map[string]any{"name": name + "/late", "kind": "chat"})
	scopeRefused(t, in, status, raw, 409, "conflict")
	path := fmt.Sprintf("/v1/channels/%d", ch)
	if status, raw := in.Do(t, "PATCH", path, &a, map[string]any{"name": name + "/renamed"}); status != 200 {
		t.Fatalf("rename in a done scope: %d %s", status, apitest.Redact(raw))
	}

	retired := scopeOK(t, in, admin, scope, "retire")
	if retired.State != "retired" || retired.RetiredAt == nil || !reflect.DeepEqual(retired.DoneAt, done.DoneAt) {
		t.Fatalf("retired: %+v", retired)
	}
	for _, x := range []fixture.Agent{a, b} {
		if status, _ := in.Do(t, "GET", "/v1/whoami", &x, nil); status != 401 {
			t.Errorf("an agent of the retired scope: %d", status)
		}
	}
	for _, id := range []int64{ch, a.InboxID, b.InboxID} {
		status, raw = in.Do(t, "GET", fmt.Sprintf("/v1/channels/%d", id), &admin, nil)
		scopeRefused(t, in, status, raw, 404, "not_found")
	}
	if status, _ := in.Do(t, "GET", fmt.Sprintf("/v1/channels/%d", kept), &c, nil); status != 200 {
		t.Errorf("another scope's agent and channel: %d", status)
	}
	if again := scopeOK(t, in, admin, scope, "retire"); !reflect.DeepEqual(again, retired) {
		t.Fatalf("retired again: %+v, want %+v", again, retired)
	}
	for _, op := range []string{"mark_scope_done", "retire_scope"} {
		if !strings.Contains(in.LogText(), `"operation":"`+op+`"`) {
			t.Errorf("no audit line for %s", op)
		}
	}
	status, raw = scopeDo(t, in, admin, scope, "done")
	scopeRefused(t, in, status, raw, 409, "conflict")
	status, raw = in.Do(t, "POST", "/v1/scopes", &admin, map[string]any{"name": name})
	scopeRefused(t, in, status, raw, 409, "conflict")
	for _, verb := range []string{"done", "retire"} {
		status, raw = scopeDo(t, in, admin, 1<<53-1, verb)
		scopeRefused(t, in, status, raw, 404, "not_found")
	}
}

// TestRule_access_34_Overlap: two retirements at once, while the scope's agents
// send, both succeed and leave one retired scope. A request that waits longer
// than the lock wait for another's locks is answered 503 and repeated, as a
// client does: on a slow engine the first retirement can take that long.
func TestRule_access_34_Overlap(t *testing.T) {
	a, b := apitest.StartRealPair(t)
	admin := fixture.NewAgent(t, a.Env, fixture.WithAdmin())
	scope := fixture.NewScope(t, a.Env, a.Env.Unique("busy"))
	var agents []fixture.Agent
	for range 3 {
		agents = append(agents, fixture.NewAgent(t, a.Env, fixture.WithScope(scope)))
	}
	scopeOK(t, a, admin, scope, "done")
	do := func(in *apitest.Instance, who fixture.Agent, path string, body any) (status int, raw []byte, err error) {
		for range 5 {
			if status, raw, err = in.TryDo(t.Context(), "POST", path, &who, body); err != nil || status != 503 {
				break
			}
			t.Logf("503 from %s, sent again", path)
		}
		return status, raw, err
	}
	var wg sync.WaitGroup
	for _, x := range agents {
		wg.Go(func() {
			for range 5 {
				// 201 before the retirement; refused after it, never a failure.
				status, _, err := do(a, x, fmt.Sprintf("/v1/channels/%d/messages", agents[0].InboxID), map[string]any{"content": "hi"})
				if err != nil || status >= 500 {
					t.Errorf("send during the retirement: %d %v", status, err)
				}
			}
		})
	}
	for _, in := range []*apitest.Instance{a, b} {
		wg.Go(func() {
			status, raw, err := do(in, admin, fmt.Sprintf("/v1/scopes/%d/retire", scope), nil)
			if err != nil || status != 200 {
				t.Errorf("retire: %d %s %v", status, apitest.Redact(raw), err)
			}
		})
	}
	wg.Wait()
	for _, in := range []*apitest.Instance{a, b} {
		for line := range strings.Lines(in.LogText()) {
			if _, class, ok := strings.Cut(line, `"error_class":"`); ok {
				if class, _, _ = strings.Cut(class, `"`); class != "LockTimeout" {
					t.Errorf("a store failure of class %s, want only LockTimeout", class)
				}
			}
		}
	}
	if s := scopeOK(t, a, admin, scope, "retire"); s.State != "retired" {
		t.Errorf("scope %+v", s)
	}
}

// TestRule_access_33_List: creation order, in pages.
func TestRule_access_33_List(t *testing.T) {
	in := apitest.StartReal(t)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	var want []int64
	for range 3 {
		want = append(want, fixture.NewScope(t, in.Env, in.Env.Unique("listed")))
	}
	var got []int64
	last := int64(0)
	for cursor := ""; ; {
		var page api.ScopePage
		if status := in.JSON(t, "GET", "/v1/scopes?limit=2"+cursor, &admin, nil, &page); status != 200 || len(page.Items) > 2 {
			t.Fatalf("list: %d, %d items", status, len(page.Items))
		}
		for _, s := range page.Items {
			if s.Id <= last {
				t.Fatalf("scope %d after %d", s.Id, last)
			}
			if last = s.Id; s.Id >= want[0] {
				got = append(got, s.Id)
			}
		}
		if page.NextCursor == nil {
			break
		}
		cursor = "&cursor=" + *page.NextCursor
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
}
