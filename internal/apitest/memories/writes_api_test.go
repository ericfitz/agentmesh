//go:build apitest

package memories

import (
	"bytes"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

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

func memoriesURL(ch int64) string { return fmt.Sprintf("/v1/channels/%d/memories", ch) }

func memoryURL(ch, memory int64) string { return fmt.Sprintf("%s/%d", memoriesURL(ch), memory) }

func setup(t *testing.T, mods ...func(*config.Config)) (*apitest.Instance, fixture.Agent, int64) {
	t.Helper()
	in := apitest.StartReal(t, mods...)
	a := fixture.NewAgent(t, in.Env)
	return in, a, fixture.NewMemoryChannel(t, in.Env, a)
}

// call sends one request and requires status want; the answer is the decoded body.
func call(t *testing.T, in *apitest.Instance, a fixture.Agent, want int, method, path string, body any, hdr ...string) obj {
	t.Helper()
	var out obj
	if status := in.JSON(t, method, path, &a, body, &out, hdr...); status != want {
		t.Fatalf("%s HTTP %d %v %v, want %d", method, status, out["code"], out["errors"], want)
	}
	return out
}

func create(t *testing.T, in *apitest.Instance, a fixture.Agent, ch int64, body obj, hdr ...string) obj {
	t.Helper()
	return call(t, in, a, 201, "POST", memoriesURL(ch), body, hdr...)
}

func edit(t *testing.T, in *apitest.Instance, a fixture.Agent, ch, memory int64, body obj, hdr ...string) obj {
	t.Helper()
	return call(t, in, a, 200, "PATCH", memoryURL(ch, memory), body, hdr...)
}

func remove(t *testing.T, in *apitest.Instance, a fixture.Agent, ch, memory int64, hdr ...string) {
	t.Helper()
	if status, raw := in.Do(t, "DELETE", memoryURL(ch, memory), &a, nil, hdr...); status != 204 || len(raw) != 0 {
		t.Fatalf("delete HTTP %d %s", status, apitest.Redact(raw))
	}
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

func count(t *testing.T, in *apitest.Instance, query string, args ...any) (n int) {
	t.Helper()
	if err := in.Env.Owner.QueryRowContext(t.Context(), fmt.Sprintf(query, args...)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func messageCount(t *testing.T, in *apitest.Instance, ch int64) int {
	t.Helper()
	return count(t, in, "SELECT COUNT(*) FROM messages WHERE channel_id = %d", ch)
}

func grant(t *testing.T, a fixture.Agent, perms ...string) access.Entry {
	t.Helper()
	e, err := channels.CreationEntry(a.ID, "", perms)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func requireReceipt(t *testing.T, o obj, memory int64, rev int) {
	t.Helper()
	if len(o) != 2 || id(o) != memory || revision(o) != rev {
		t.Fatalf("receipt members %v, want only id %d and revision %d", slices.Sorted(maps.Keys(o)), memory, rev)
	}
}

func TestRule_channel_04(t *testing.T) {
	in := apitest.StartReal(t)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	name := "general/" + in.Env.Unique("notes")
	made := call(t, in, admin, 201, "POST", "/v1/channels", obj{"name": name, "kind": "memory"})
	if made["kind"] != "memory" {
		t.Fatalf("channel %v", made)
	}
	listed := call(t, in, admin, 200, "GET", "/v1/channels?kind=memory&limit=200", nil)
	items, _ := listed["items"].([]any)
	found := false
	for _, it := range items {
		c, _ := it.(map[string]any)
		if c["kind"] != "memory" {
			t.Errorf("kind filter listed %v", c["kind"])
		}
		found = found || c["name"] == name
	}
	if !found {
		t.Error("the memory channel is not listed")
	}
	ch := id(made)
	refused(t, in, admin, 400, "validation", "channel_id", "POST", fmt.Sprintf("/v1/channels/%d/messages", ch), obj{"content": "x"})
	refused(t, in, admin, 400, "validation", "channel_id", "PUT", fmt.Sprintf("/v1/channels/%d/subscription", ch), obj{})
}

func TestRule_memory_01(t *testing.T) {
	in, a, ch := setup(t)
	got := create(t, in, a, ch, obj{
		"content": "Tag, then publish.", "subject": "Release", "tags": []string{"Release:Steps", "ci"},
		"metadata": obj{"repo": "x"}, "context": obj{"model": "m"},
	})
	want := obj{
		"id": got["id"], "channel": float64(ch), "revision": float64(1), "content": "Tag, then publish.", "subject": "Release",
		"tags": []any{"ci", "release:steps"}, "metadata": obj{"repo": "x"}, "context": obj{"model": "m"},
		"created_by": float64(a.ID), "created_at": got["created_at"], "updated_by": float64(a.ID), "updated_at": got["created_at"],
		"incorrect": false, "accessed_at": got["accessed_at"],
	}
	if id(got) <= 0 || got["created_at"] == nil || got["accessed_at"] == nil || !reflect.DeepEqual(got, want) {
		t.Errorf("memory %v", got)
	}
}

func TestRule_memory_02(t *testing.T) {
	in, a, ch := setup(t)
	made := create(t, in, a, ch, obj{"content": "one", "subject": "s", "tags": []string{"a"}, "metadata": obj{"k": "1", "drop": "d"}})
	memory := id(made)
	got := edit(t, in, a, ch, memory, obj{"content": "two", "subject": nil, "metadata": obj{"drop": nil, "new": "2"}})
	if revision(got) != 2 || got["content"] != "two" || got["subject"] != nil || got["created_at"] != made["created_at"] ||
		!reflect.DeepEqual(got["tags"], []any{"a"}) || !reflect.DeepEqual(got["metadata"], obj{"k": "1", "new": "2"}) {
		t.Errorf("edited %v", got)
	}
	messages := messageCount(t, in, ch)
	if same := edit(t, in, a, ch, memory, obj{"content": "two", "tags": []string{"A"}, "context": obj{"c": "1"}}); revision(same) != 2 {
		t.Errorf("unchanged edit %v", same)
	}
	if n := messageCount(t, in, ch); n != messages {
		t.Errorf("an unchanged edit wrote %d messages", n-messages)
	}
	refused(t, in, a, 400, "validation", "content", "PATCH", memoryURL(ch, memory), obj{"content": ""})
	refused(t, in, a, 400, "validation", "content", "PATCH", memoryURL(ch, memory), obj{"content": nil})

	full := obj{}
	for i := range 32 {
		full[fmt.Sprintf("k%d", i)] = "v"
	}
	big := id(create(t, in, a, ch, obj{"content": "c", "metadata": full}))
	refused(t, in, a, 400, "validation", "metadata", "PATCH", memoryURL(ch, big), obj{"metadata": obj{"extra": "v"}})
}

func TestRule_memory_03(t *testing.T) {
	in, a, ch := setup(t)
	memory := id(create(t, in, a, ch, obj{"content": "one"}))
	if got := edit(t, in, a, ch, memory, obj{"content": "two", "if_revision": 1}); revision(got) != 2 {
		t.Fatalf("edit %v", got)
	}
	key := []string{"Idempotency-Key", in.Env.Unique("stale")}
	for range 2 { // the refusal replays as it was (api-52)
		got := call(t, in, a, 409, "PATCH", memoryURL(ch, memory), obj{"content": "three", "if_revision": 1}, key...)
		if got["code"] != "conflict" || got["detail"] != "if_revision" {
			t.Errorf("stale edit %v", got)
		}
	}
	if n := count(t, in, "SELECT revision FROM memories WHERE id = %d", memory); n != 2 {
		t.Errorf("revision %d", n)
	}
}

func TestRule_memory_05(t *testing.T) {
	in, a, ch := setup(t)
	memory := id(create(t, in, a, ch, obj{"content": "one"}))
	edit(t, in, a, ch, memory, obj{"content": "two"})
	remove(t, in, a, ch, memory)
	refused(t, in, a, 404, "not_found", "", "GET", memoryURL(ch, memory), nil)
	refused(t, in, a, 404, "not_found", "", "DELETE", memoryURL(ch, memory), nil)
	if n := messageCount(t, in, ch); n != 1 {
		t.Errorf("%d messages after delete, want the final one", n)
	}
}

func TestRule_access_24_Memory(t *testing.T) {
	in := apitest.StartReal(t)
	a, writer, reader := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	ch := fixture.NewMemoryChannel(t, in.Env, a, grant(t, a, "read", "write"), grant(t, writer, "write"), grant(t, reader, "read"))
	made := create(t, in, writer, ch, obj{"content": "one"})
	memory := id(made)
	requireReceipt(t, made, memory, 1)
	requireReceipt(t, edit(t, in, writer, ch, memory, obj{"content": "two"}), memory, 2)
	key := []string{"Idempotency-Key", in.Env.Unique("noop")}
	for range 2 {
		requireReceipt(t, edit(t, in, writer, ch, memory, obj{"content": "two"}, key...), memory, 2)
	}
	refused(t, in, writer, 403, "forbidden", "", "GET", memoryURL(ch, memory), nil)
	refused(t, in, writer, 403, "forbidden", "", "GET", memoryURL(ch, memory)+"/history", nil)

	writes := []struct {
		method, path string
		body         any // untyped nil: no body
	}{
		{"POST", memoriesURL(ch), obj{"content": "x"}},
		{"PATCH", memoryURL(ch, memory), obj{"content": "x"}},
		{"DELETE", memoryURL(ch, memory), nil},
	}
	for _, w := range writes {
		refused(t, in, reader, 403, "forbidden", "", w.method, w.path, w.body)
	}
	stranger := fixture.NewAgent(t, in.Env, fixture.WithScope(fixture.NewScope(t, in.Env, in.Env.Unique("other"))))
	for _, w := range writes {
		refused(t, in, stranger, 404, "not_found", "", w.method, w.path, w.body)
	}
	refused(t, in, stranger, 404, "not_found", "", "GET", memoryURL(ch, memory), nil)
	refused(t, in, stranger, 404, "not_found", "", "GET", memoryURL(ch, memory)+"/history", nil)
}

func TestRule_api_51_Memory(t *testing.T) {
	in, a, ch := setup(t)
	key := func() []string { return []string{"Idempotency-Key", in.Env.Unique("replay")} }

	createKey, editKey, deleteKey := key(), key(), key()
	memory := id(create(t, in, a, ch, obj{"content": "one"}, createKey...))
	edit(t, in, a, ch, memory, obj{"content": "two"}, editKey...)
	messages := messageCount(t, in, ch)
	again := create(t, in, a, ch, obj{"content": "one"}, createKey...)
	if id(again) != memory || revision(again) != 1 || again["content"] != "one" || messageCount(t, in, ch) != messages {
		t.Fatalf("replayed create %v", again)
	}

	// Without read the replay is the receipt.
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, ch, []access.Entry{grant(t, a, "write")}); err != nil {
		t.Fatal(err)
	}
	requireReceipt(t, create(t, in, a, ch, obj{"content": "one"}, createKey...), memory, 1)
	requireReceipt(t, edit(t, in, a, ch, memory, obj{"content": "two"}, editKey...), memory, 2)
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, ch, []access.Entry{grant(t, a, "read", "write")}); err != nil {
		t.Fatal(err)
	}

	remove(t, in, a, ch, memory, deleteKey...)
	remove(t, in, a, ch, memory, deleteKey...)
	requireReceipt(t, create(t, in, a, ch, obj{"content": "one"}, createKey...), memory, 1)
	requireReceipt(t, edit(t, in, a, ch, memory, obj{"content": "two"}, editKey...), memory, 2)
}

func TestRule_api_30_Memory(t *testing.T) {
	// One stored memory of 60000 bytes fits the bucket, a second does not.
	in, a, ch := setup(t, func(c *config.Config) { c.MaxRequestBytes, c.RateWriteBytesPerMinute = 65536, 65536 })
	memory := id(create(t, in, a, ch, obj{"content": strings.Repeat("c", 60000)}))
	messages := messageCount(t, in, ch)
	refused(t, in, a, 429, "rate_limited", "", "PATCH", memoryURL(ch, memory), obj{"metadata": obj{"k": "v"}})
	if got := messageCount(t, in, ch); got != messages {
		t.Errorf("messages %d, want %d", got, messages)
	}
	if n := count(t, in, "SELECT revision FROM memories WHERE id = %d", memory); n != 1 {
		t.Errorf("revision %d after a refused write", n)
	}
}

func TestRule_memory_08(t *testing.T) {
	in, a, ch := setup(t)
	chat := fixture.NewChannel(t, in.Env, a)
	hidden := fixture.NewChannel(t, in.Env, fixture.NewAgent(t, in.Env), []access.Entry{}...)
	other := id(create(t, in, a, fixture.NewMemoryChannel(t, in.Env, a), obj{"content": "elsewhere"}))
	gone := id(create(t, in, a, ch, obj{"content": "gone"}))
	remove(t, in, a, ch, gone)

	ops := []struct {
		method, suffix string
		body           any // untyped nil: no body
	}{
		{"POST", "", obj{"content": "x"}},
		{"GET", "/%d", nil},
		{"PATCH", "/%d", obj{"content": "y"}},
		{"DELETE", "/%d", nil},
		{"GET", "/%d/history", nil},
	}
	path := func(ch, memory int64, suffix string) string {
		return memoriesURL(ch) + strings.ReplaceAll(suffix, "%d", fmt.Sprint(memory))
	}
	for _, op := range ops {
		refused(t, in, a, 400, "validation", "channel_id", op.method, path(chat, absent, op.suffix), op.body)
		refused(t, in, a, 404, "not_found", "", op.method, path(hidden, absent, op.suffix), op.body)
	}
	var first []byte
	for _, memory := range []int64{absent, gone, other} {
		for _, op := range ops[1:] {
			raw := refused(t, in, a, 404, "not_found", "", op.method, path(ch, memory, op.suffix), op.body)
			if first == nil {
				first = raw
			} else if !bytes.Equal(first, raw) {
				t.Errorf("%s %d: the not_found differs: %s", op.method, memory, apitest.Redact(raw))
			}
		}
	}
}

// Item 1 (#255): memories write authorizer checks channel access before the
// session header, matching send_message and kit.Session's contract.
func TestMemories_AuthorizeChannelBeforeSession(t *testing.T) {
	in, a, ch := setup(t)
	sid := fixture.OpenSession(t, in.Env, a)
	key := in.Env.Unique("auth-before-session")
	body := obj{"content": "once"}
	hdr := []string{"Idempotency-Key", key, "Agentmesh-Session", sid}
	create(t, in, a, ch, body, hdr...)

	answer := in.Held(t, a, "idempotency.before_claim", "POST", memoriesURL(ch), body, hdr...)
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, ch, []access.Entry{grant(t, a, "read")}); err != nil {
		t.Fatal(err)
	}
	if st, raw := in.Do(t, "DELETE", "/v1/sessions/"+sid, &a, nil); st != 204 {
		t.Fatalf("close session HTTP %d %s", st, apitest.Redact(raw))
	}
	raw := answer(403)
	if code, _, _ := in.Problem(t, raw); code != "forbidden" {
		t.Fatalf("code %q, want forbidden: %s", code, apitest.Redact(raw))
	}
}
