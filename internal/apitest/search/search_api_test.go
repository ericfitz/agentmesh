//go:build apitest

package search

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

type obj = map[string]any

const path = "/v1/search"

// send writes one item and returns its id (seq for a message).
func send(t *testing.T, in *apitest.Instance, a fixture.Agent, url string, body obj) int64 {
	t.Helper()
	var out struct{ ID, Seq int64 }
	if status := in.JSON(t, "POST", url, &a, body, &out); status != 201 {
		t.Fatalf("write HTTP %d", status)
	}
	return max(out.ID, out.Seq)
}

func channelURL(ch int64, what string) string { return fmt.Sprintf("/v1/channels/%d/%s", ch, what) }

func search(t *testing.T, in *apitest.Instance, a fixture.Agent, body obj) api.SearchPage {
	t.Helper()
	var out api.SearchPage
	if status := in.JSON(t, "POST", path, &a, body, &out); status != 200 {
		t.Fatalf("search %v HTTP %d", body, status)
	}
	return out
}

// await polls until the search finds n items: Oracle keeps its text index up
// in the background.
func await(t *testing.T, in *apitest.Instance, a fixture.Agent, body obj, n int) api.SearchPage {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		out := search(t, in, a, body)
		if len(out.Items) >= n {
			if len(out.Items) != n {
				t.Fatalf("search %v: %d hits, want %d", body, len(out.Items), n)
			}
			return out
		}
		if time.Now().After(deadline) {
			t.Fatalf("search %v: %d hits, want %d", body, len(out.Items), n)
		}
	}
}

func refused(t *testing.T, in *apitest.Instance, a fixture.Agent, status int, code, member string, body obj) {
	t.Helper()
	got, raw := in.Do(t, "POST", path, &a, body)
	if got != status {
		t.Fatalf("search %v HTTP %d %s, want %d", body, got, apitest.Redact(raw), status)
	}
	c, _, errs := in.Problem(t, raw)
	if c != code || (member != "" && (len(errs) != 1 || errs[0]["member"] != member)) {
		t.Errorf("search %v: %s %v, want %s naming %q", body, c, errs, code, member)
	}
}

func seqs(p api.SearchPage) []int64 {
	out := []int64{}
	for _, h := range p.Items {
		out = append(out, h.Seq)
	}
	return out
}

func setup(t *testing.T, mods ...func(*config.Config)) (*apitest.Instance, fixture.Agent) {
	t.Helper()
	in := apitest.StartReal(t, mods...)
	return in, fixture.NewAgent(t, in.Env)
}

// word is a word no other item holds.
func word(in *apitest.Instance) string { return "q" + strings.TrimPrefix(in.Env.Unique("w"), "w_") }

func TestRule_search_10(t *testing.T) {
	in, a := setup(t)
	ch := fixture.NewChannel(t, in.Env, a)
	list := fixture.NewTaskList(t, in.Env, a)
	w := word(in)
	for range 21 {
		send(t, in, a, channelURL(ch, "messages"), obj{"content": w})
	}
	// The defaults: 20 hits, by relevance, so no cursor.
	if out := await(t, in, a, obj{"query": w}, 20); out.NextCursor != nil || out.SemanticPending != nil {
		t.Errorf("cursor %v, semantic_pending %v", out.NextCursor, out.SemanticPending)
	}
	// Comments and deferred tasks are left out unless asked.
	other := word(in)
	task := send(t, in, a, channelURL(list, "tasks"), obj{"subject": other})
	comment := send(t, in, a, channelURL(list, "tasks"), obj{"subject": other, "parent": task, "comment": true})
	deferred := send(t, in, a, channelURL(list, "tasks"), obj{"subject": other})
	if status, raw := in.Do(t, "POST", channelURL(list, "tasks/")+strconv.FormatInt(deferred, 10)+"/defer", &a, obj{"deferred": true}); status != 200 {
		t.Fatalf("defer HTTP %d %s", status, apitest.Redact(raw))
	}
	await(t, in, a, obj{"query": other, "include_comments": true, "include_deferred": true}, 3)
	if out := search(t, in, a, obj{"query": other}); len(out.Items) != 1 || out.Items[0].Task == nil || *out.Items[0].Task != task {
		t.Errorf("default task hits %+v", out.Items)
	}
	// Each flag alone adds its own item and not the other's.
	for flag, more := range map[string]int64{"include_comments": comment, "include_deferred": deferred} {
		var got []int64
		for _, h := range search(t, in, a, obj{"query": other, flag: true}).Items {
			got = append(got, *h.Task)
		}
		slices.Sort(got)
		if !slices.Equal(got, []int64{task, more}) {
			t.Errorf("%s: tasks %v, want %d and %d", flag, got, task, more)
		}
	}
	// Kinds, channels, sender and the times narrow.
	await(t, in, a, obj{"query": w, "kinds": []string{"chat"}, "channels": []int64{ch}, "sender": a.ID, "limit": 50,
		"since": "2000-01-01T00:00:00Z", "until": "9000-01-01T00:00:00Z"}, 21)
	for _, filter := range []obj{{"kinds": []string{"memory", "task"}}, {"channels": []int64{list}},
		{"sender": a.ID + 1_000_000}, {"since": "9000-01-01T00:00:00Z"}, {"until": "2000-01-01T00:00:00Z"}} {
		filter["query"] = w
		if out := search(t, in, a, filter); len(out.Items) != 0 {
			t.Errorf("%v: %d hits", filter, len(out.Items))
		}
	}
	many := make([]int64, 101)
	for i := range many {
		many[i] = int64(i + 1)
	}
	for member, body := range map[string]obj{
		"limit":    {"query": w, "limit": 51},
		"channels": {"query": w, "channels": many},
		"tags":     {"tags": slices.Repeat([]string{"a"}, 11)},
		"tags[0]":  {"tags": []string{"a\x00"}},
		"since":    {"query": w, "since": "yesterday"},
		"until":    {"query": w, "until": "2026-01-01"},
		"query":    {"query": strings.Repeat("a", 1025)},
	} {
		refused(t, in, a, 400, "validation", member, body)
	}
}

func TestRule_search_11(t *testing.T) {
	in, a := setup(t)
	notes := fixture.NewMemoryChannel(t, in.Env, a)
	tag := word(in)
	first := send(t, in, a, channelURL(notes, "memories"), obj{"content": "one", "tags": []string{tag}})
	second := send(t, in, a, channelURL(notes, "memories"), obj{"content": "two", "tags": []string{tag}})
	// Tags alone: newest first, whatever the mode; an empty query is none.
	for _, body := range []obj{{"tags": []string{tag}}, {"tags": []string{tag}, "mode": "semantic"},
		{"tags": []string{tag}, "mode": "hybrid", "query": "", "order": "newest"}} {
		out := search(t, in, a, body)
		if len(out.Items) != 2 || *out.Items[0].Memory != second || *out.Items[1].Memory != first || out.Items[0].Score != 0 {
			t.Errorf("%v: %+v", body, out.Items)
		}
	}
	for _, body := range []obj{{}, {"query": ""}, {"tags": []string{}}, {"kinds": []string{"memory"}}} {
		refused(t, in, a, 400, "validation", "query", body)
	}
	refused(t, in, a, 400, "validation", "kinds[0]", obj{"query": "release", "kinds": []string{"notice"}})
	refused(t, in, a, 400, "validation", "mode", obj{"query": "release", "mode": "fuzzy"})
	for _, mode := range []string{"semantic", "hybrid"} {
		status, raw := in.Do(t, "POST", path, &a, obj{"query": "release", "mode": mode})
		if detail := "The value " + mode + " of mode is not implemented."; status != 501 || !bytes.Contains(raw, []byte(detail)) {
			t.Errorf("%s: HTTP %d %s, want 501 %q", mode, status, apitest.Redact(raw), detail)
		}
	}
}

func TestRule_search_13(t *testing.T) {
	in, a := setup(t)
	ch := fixture.NewChannel(t, in.Env, a)
	notes := fixture.NewMemoryChannel(t, in.Env, a)
	list := fixture.NewTaskList(t, in.Env, a)
	w := word(in)
	long := strings.Repeat("filler ", 100) + w + strings.Repeat(" trailing", 100)
	seq := send(t, in, a, channelURL(ch, "messages"), obj{"content": long})
	memory := send(t, in, a, channelURL(notes, "memories"), obj{"subject": w, "content": "the memory body"})
	task := send(t, in, a, channelURL(list, "tasks"), obj{"subject": "a task", "description": "the task " + w})
	out := await(t, in, a, obj{"query": w}, 3)
	for _, h := range out.Items {
		if h.Sender != a.ID || time.Time(h.Time).IsZero() || h.Score <= 0 || h.Seq <= 0 || len(h.Snippet) > 300 {
			t.Errorf("hit %+v", h)
		}
		switch h.Kind {
		case api.SearchHitKindChat:
			if h.Channel != ch || h.Seq != seq || h.Task != nil || h.Memory != nil || h.Incorrect != nil || !strings.Contains(h.Snippet, w) {
				t.Errorf("chat hit %+v", h)
			}
		case api.SearchHitKindMemory:
			if h.Channel != notes || h.Memory == nil || *h.Memory != memory || h.Task != nil || h.Incorrect == nil || *h.Incorrect || h.Snippet != w {
				t.Errorf("memory hit %+v", h)
			}
		case api.SearchHitKindTask:
			if h.Channel != list || h.Task == nil || *h.Task != task || h.Memory != nil || h.Incorrect != nil || h.Snippet != "the task "+w {
				t.Errorf("task hit %+v", h)
			}
		}
	}
}

func TestRule_search_14(t *testing.T) {
	in, a := setup(t)
	ch := fixture.NewChannel(t, in.Env, a)
	w := word(in)
	seq := send(t, in, a, channelURL(ch, "messages"), obj{"content": "release the " + w + " gateway"})
	other := send(t, in, a, channelURL(ch, "messages"), obj{"content": w + " gateway, then release"})
	await(t, in, a, obj{"query": w}, 2)
	for query, want := range map[string][]int64{
		`"release the ` + w + `"`:         {seq},
		w[:len(w)-2] + "* then":           {other},
		w + " AND gateway":                {},
		w + " " + strings.Repeat("a", 65): {},
	} {
		if got := seqs(search(t, in, a, obj{"query": query})); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", query, got, want)
		}
	}
	for _, query := range []string{"ab*", "!!", "  ", strings.Repeat("a ", 33), strings.Repeat("a", 65) + " ab*"} {
		refused(t, in, a, 400, "validation", "query", obj{"query": query})
	}
}

func TestRule_search_17(t *testing.T) {
	in, a := setup(t)
	ch := fixture.NewChannel(t, in.Env, a)
	w := word(in)
	often := send(t, in, a, channelURL(ch, "messages"), obj{"content": strings.Repeat(w+" ", 5)})
	once := send(t, in, a, channelURL(ch, "messages"), obj{"content": w})
	for _, c := range []struct {
		body obj
		want []int64
	}{
		{obj{"query": w}, []int64{often, once}},
		{obj{"query": w, "order": "relevance"}, []int64{often, once}},
		{obj{"query": w, "order": "newest"}, []int64{once, often}},
	} {
		if got := seqs(await(t, in, a, c.body, 2)); !slices.Equal(got, c.want) {
			t.Errorf("%v: %v, want %v", c.body, got, c.want)
		}
	}
	refused(t, in, a, 400, "validation", "order", obj{"tags": []string{"a"}, "order": "relevance"})
}

func TestRule_search_18(t *testing.T) {
	in, a := setup(t)
	ch := fixture.NewChannel(t, in.Env, a)
	w := word(in)
	var sent []int64
	for range 3 {
		sent = append(sent, send(t, in, a, channelURL(ch, "messages"), obj{"content": w}))
	}
	await(t, in, a, obj{"query": w}, 3)
	if out := search(t, in, a, obj{"query": w, "limit": 2}); len(out.Items) != 2 || out.NextCursor != nil {
		t.Errorf("relevance: %d hits, cursor %v", len(out.Items), out.NextCursor)
	}
	body := obj{"query": w, "order": "newest", "limit": 2}
	first := search(t, in, a, body)
	if first.NextCursor == nil || !slices.Equal(seqs(first), []int64{sent[2], sent[1]}) {
		t.Fatalf("first page %v %v", seqs(first), first.NextCursor)
	}
	body["cursor"] = *first.NextCursor
	if second := search(t, in, a, body); second.NextCursor != nil || !slices.Equal(seqs(second), sent[:1]) {
		t.Errorf("second page %v %v", seqs(second), second.NextCursor)
	}
	for _, c := range []obj{{"query": w, "cursor": *first.NextCursor}, {"query": w, "order": "relevance", "cursor": *first.NextCursor},
		{"query": w, "order": "newest", "cursor": "nonsense"}} {
		refused(t, in, a, 400, "validation", "cursor", c)
	}
}

func TestRule_search_20_API(t *testing.T) {
	in := apitest.StartReal(t)
	w := word(in)
	team := func() (fixture.Agent, int64, []int64) {
		a := fixture.NewAgent(t, in.Env, fixture.WithScope(fixture.NewScope(t, in.Env, in.Env.Unique("team"))))
		ch := fixture.NewChannel(t, in.Env, a)
		notes := fixture.NewMemoryChannel(t, in.Env, a)
		seq := send(t, in, a, channelURL(ch, "messages"), obj{"content": w})
		send(t, in, a, channelURL(notes, "memories"), obj{"content": w, "tags": []string{"shared"}})
		return a, ch, []int64{seq}
	}
	one, oneCh, oneSeq := team()
	two, twoCh, twoSeq := team()
	for _, c := range []struct {
		a    fixture.Agent
		ch   int64
		want []int64
	}{{one, oneCh, oneSeq}, {two, twoCh, twoSeq}} {
		await(t, in, c.a, obj{"query": w}, 2)
		if got := seqs(search(t, in, c.a, obj{"query": w, "kinds": []string{"chat"}})); !slices.Equal(got, c.want) {
			t.Errorf("own chat %v, want %v", got, c.want)
		}
		if out := search(t, in, c.a, obj{"tags": []string{"shared"}}); len(out.Items) != 1 {
			t.Errorf("tagged: %d hits", len(out.Items))
		}
	}
	// Another team's channel answers as an unknown one does.
	raw := func(ch int64) []byte {
		status, raw := in.Do(t, "POST", path, &one, obj{"query": w, "channels": []int64{ch}})
		if status != 200 {
			t.Fatalf("HTTP %d", status)
		}
		return raw
	}
	theirs, unknown := raw(twoCh), raw(987654321)
	if !bytes.Equal(theirs, unknown) || len(search(t, in, one, obj{"query": w, "channels": []int64{twoCh}}).Items) != 0 {
		t.Errorf("another team's channel: %s, unknown: %s", apitest.Redact(theirs), apitest.Redact(unknown))
	}
}

func TestRule_api_30_Search(t *testing.T) {
	in, a := setup(t, func(c *config.Config) { c.DBMaxOpenConns = 4; c.DBMaxIdleConns = 4 })
	ch := fixture.NewChannel(t, in.Env, a)
	// Each point holds one request: a search and a history read take the
	// identity's two places.
	hold := func(point, method, url string, body any) func() {
		reached, release := hook.Pause(t, point)
		done := make(chan int, 1)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		go func() {
			defer cancel()
			status, _, err := in.TryDo(ctx, method, url, &a, body)
			if err != nil {
				status = 0
			}
			done <- status
		}()
		select {
		case <-reached:
		case status := <-done:
			t.Fatalf("%s returned HTTP %d before %s", url, status, point)
		case <-ctx.Done():
			t.Fatal("never reached " + point)
		}
		return func() {
			release()
			if status := <-done; status != http.StatusOK {
				t.Errorf("held at %s: HTTP %d", point, status)
			}
		}
	}
	list := fixture.NewTaskList(t, in.Env, a)
	task := send(t, in, a, channelURL(list, "tasks"), obj{"subject": "x"})
	first := hold("search.before_read", "POST", path, obj{"query": "release", "channels": []int64{ch}})
	second := hold("tasks.get.before_read", "GET", channelURL(list, "tasks/")+strconv.FormatInt(task, 10), nil)
	got, raw := in.Do(t, "POST", path, &a, obj{"query": "release"})
	if got != http.StatusTooManyRequests {
		t.Errorf("third: HTTP %d, want 429", got)
	} else if code, retry, _ := in.Problem(t, raw); code != "rate_limited" || !retry {
		t.Errorf("third: %s retryable %v", code, retry)
	}
	first()
	second()
}

func TestSearch_QueryNotLogged(t *testing.T) {
	in, a := setup(t)
	ch := fixture.NewChannel(t, in.Env, a)
	// No z: the prepared form of a word then holds the word.
	send(t, in, a, channelURL(ch, "messages"), obj{"content": "qsecretfound"})
	await(t, in, a, obj{"query": "qsecretfound"}, 1)
	refused(t, in, a, 400, "validation", "query", obj{"query": "qsecretrefused ab*"})
	await(t, in, a, obj{"query": "qsecretempty"}, 0)
	// The database goes away between the statement and the reading of its hit.
	reached, release := hook.Pause(t, "search.before_read")
	done := make(chan int, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	go func() {
		status, _, err := in.TryDo(ctx, "POST", path, &a, obj{"query": "qsecretfound"})
		if err != nil {
			status = 0
		}
		done <- status
	}()
	select {
	case <-reached:
	case status := <-done:
		t.Fatalf("returned HTTP %d before the pause", status)
	}
	in.Proxy.Stop()
	release()
	status := <-done
	in.Proxy.Start()
	if status < 500 {
		t.Fatalf("failing search: HTTP %d", status)
	}
	if log := in.LogText(); strings.Contains(log, "qsecret") || !strings.Contains(log, `"store call failed"`) {
		t.Errorf("the log holds a query word, or no failure:\n%s", log)
	}
}

func TestUseCase_FindMemory(t *testing.T) {
	in := apitest.StartReal(t)
	scope := fixture.NewScope(t, in.Env, in.Env.Unique("team"))
	writer := fixture.NewAgent(t, in.Env, fixture.WithScope(scope))
	reader := fixture.NewAgent(t, in.Env, fixture.WithScope(scope))
	notes := fixture.NewMemoryChannel(t, in.Env, writer)
	memory := send(t, in, writer, channelURL(notes, "memories"),
		obj{"content": "Tag the release, then deploy the gateway.", "tags": []string{"release:gateway"}})
	for _, body := range []obj{{"query": "deploying"}, {"tags": []string{"Release:*"}}} {
		out := await(t, in, reader, body, 1)
		if h := out.Items[0]; h.Memory == nil || *h.Memory != memory || h.Channel != notes {
			t.Fatalf("%v: %+v", body, h)
		}
	}
	var got api.Memory
	if status := in.JSON(t, "GET", channelURL(notes, "memories/")+strconv.FormatInt(memory, 10), &reader, nil, &got); status != 200 || got.Id != memory {
		t.Errorf("read HTTP %d", status)
	}
}
