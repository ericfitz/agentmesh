//go:build apitest

package chat

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

type obj = map[string]any

func grant(who any, perms ...string) obj {
	if perms == nil {
		perms = []string{}
	}
	if g, ok := who.(string); ok {
		return obj{"group": g, "permissions": perms}
	}
	return obj{"identity": who, "permissions": perms}
}

// changeACL sends the entries and wants the status, and the code when it is
// not 204.
func changeACL(t *testing.T, in *apitest.Instance, a fixture.Agent, ch int64, want int, code string, entries ...obj) []byte {
	t.Helper()
	status, raw := in.Do(t, "PATCH", channelURL(ch)+"/acl", &a, obj{"entries": entries})
	if want == 204 {
		if status != 204 || len(raw) != 0 {
			t.Fatalf("change ACL: %d %s, want an empty 204", status, apitest.Redact(raw))
		}
		return nil
	}
	wantProblem(t, in, status, raw, want, code)
	return raw
}

// aclOf is the ACL as "principal: permissions" lines.
func aclOf(t *testing.T, in *apitest.Instance, a fixture.Agent, ch int64) []string {
	t.Helper()
	var out api.Acl
	if status := in.JSON(t, "GET", channelURL(ch)+"/acl", &a, nil, &out); status != 200 || out.Entries == nil {
		t.Fatalf("get ACL: %d", status)
	}
	return lines(out.Entries)
}

func lines(entries []api.AclEntry) []string {
	out := []string{}
	for _, e := range entries {
		who := ""
		if e.Group != nil {
			who = string(*e.Group)
		} else {
			who = fmt.Sprint(*e.Identity)
		}
		out = append(out, fmt.Sprint(who, ": ", e.Permissions))
	}
	return out
}

// TestRule_access_23: a change sets the named principals exactly, leaves the
// others, and is recorded with the ACL before and after (access-12); a change
// that changes nothing is not.
func TestRule_access_23(t *testing.T) {
	in := apitest.StartReal(t)
	a, b := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	ch := fixture.NewChannel(t, in.Env, a, messageGrant(t, a, "read", "admin"))
	mine := fmt.Sprintf("%d: [read admin]", a.ID)
	if got := aclOf(t, in, a, ch); !reflect.DeepEqual(got, []string{mine}) {
		t.Fatalf("ACL %v", got)
	}
	changeACL(t, in, a, ch, 204, "", grant("everyone", "read"), grant(b.ID, "write"))
	want := []string{"everyone: [read]", mine, fmt.Sprintf("%d: [write]", b.ID)}
	if a.Name > b.Name {
		want[1], want[2] = want[2], want[1]
	}
	if got := aclOf(t, in, a, ch); !reflect.DeepEqual(got, want) {
		t.Fatalf("ACL %v, want %v", got, want)
	}
	changeACL(t, in, a, ch, 204, "", grant(b.ID, "write"), grant("humans"))
	items := history(t, in, a, ch, "").Items
	if len(items) != 1 || items[0].Type != "acl_change" || items[0].Sender != a.ID || items[0].Content != nil || items[0].AclChange == nil {
		t.Fatalf("messages %+v", items)
	}
	if c := items[0].AclChange; !reflect.DeepEqual(lines(*c.Before), []string{mine}) || !reflect.DeepEqual(lines(*c.After), want) {
		t.Fatalf("recorded %v to %v", c.Before, c.After)
	}
	changeACL(t, in, a, ch, 204, "", grant(b.ID))
	if got := aclOf(t, in, a, ch); len(got) != 2 {
		t.Fatalf("ACL %v after a removal", got)
	}
}

// TestRule_access_19: an agent takes nothing from a protected entry, and one
// refused entry refuses the request; a human and an administrator may.
func TestRule_access_19(t *testing.T) {
	in := apitest.StartReal(t)
	a, b := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	human, admin := fixture.NewAgent(t, in.Env, fixture.WithHuman()), fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	ch := fixture.NewChannel(t, in.Env, a, messageGrant(t, a, "read", "admin"), messageGrant(t, b, "read"), messageGrant(t, human, "read", "admin"), messageGrant(t, admin, "read"))
	changeACL(t, in, a, ch, 204, "", grant("everyone", "read"), grant("admins", "read"), grant("humans", "read"))
	before := aclOf(t, in, a, ch)
	for _, who := range []any{human.ID, admin.ID, "everyone", "admins", "humans"} {
		changeACL(t, in, a, ch, 403, "forbidden", grant(b.ID), grant(who))
	}
	changeACL(t, in, a, ch, 403, "forbidden", grant(human.ID, "write", "admin"))
	if got := aclOf(t, in, a, ch); !reflect.DeepEqual(got, before) {
		t.Fatalf("a refused change left %v, want %v", got, before)
	}
	changeACL(t, in, a, ch, 204, "", grant(human.ID, "read", "write", "admin"))
	changeACL(t, in, human, ch, 204, "", grant("everyone"))
	changeACL(t, in, admin, ch, 204, "", grant("humans"), grant(human.ID))
}

// TestRule_access_20_ChangeACL: an identity the caller may not see answers as a
// missing one, also for a removal.
func TestRule_access_20_ChangeACL(t *testing.T) {
	in := apitest.StartReal(t)
	area := in.Env.Unique("area")
	a := fixture.NewAgent(t, in.Env, fixture.WithScope(fixture.NewScope(t, in.Env, area)))
	other := fixture.NewAgent(t, in.Env)
	ch := createChat(t, in, a, chatBody(area+"/x"))
	for _, perms := range [][]string{{"read"}, {}} {
		hidden := comparableProblem(t, changeACL(t, in, a, ch, 404, "not_found", grant(other.ID, perms...)))
		missing := comparableProblem(t, changeACL(t, in, a, ch, 404, "not_found", grant(int64(999999999), perms...)))
		if !reflect.DeepEqual(hidden, missing) {
			t.Fatalf("hidden %v, missing %v", hidden, missing)
		}
	}
}

// TestRule_access_21: get_acl needs read or a server administrator; an inbox's
// ACL is computed (channel-08) and cannot change (channel-09).
func TestRule_access_21(t *testing.T) {
	in := apitest.StartReal(t)
	a, b, admin := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	ch := fixture.NewChannel(t, in.Env, a, messageGrant(t, a, "admin"), messageGrant(t, b, "write"))
	for _, x := range []fixture.Agent{a, b} {
		status, raw := in.Do(t, "GET", channelURL(ch)+"/acl", &x, nil)
		wantProblem(t, in, status, raw, 403, "forbidden")
	}
	if got := aclOf(t, in, admin, ch); len(got) != 2 {
		t.Fatalf("ACL %v", got)
	}
	want := []string{"visible_to_owner: [write]", fmt.Sprintf("%d: [read]", a.ID)}
	for _, x := range []fixture.Agent{a, admin} {
		if got := aclOf(t, in, x, a.InboxID); !reflect.DeepEqual(got, want) {
			t.Fatalf("inbox ACL %v, want %v", got, want)
		}
	}
	changeACL(t, in, admin, a.InboxID, 409, "conflict", grant(b.ID, "read"))
	changeACL(t, in, b, ch, 403, "forbidden", grant(b.ID, "read"))
}

// audited reports whether the log has an audit line (log-05) for op. A request's
// own log line names the operation too, so the mark is part of the match.
func audited(in *apitest.Instance, op string) bool {
	for line := range strings.Lines(in.LogText()) {
		if strings.Contains(line, `"audit":true`) && strings.Contains(line, `"operation":"`+op+`"`) {
			return true
		}
	}
	return false
}

// TestChangeACL_Replay: a repeated key changes nothing, and one whose caller
// lost admin since is refused.
func TestChangeACL_Replay(t *testing.T) {
	in := apitest.StartReal(t)
	a, admin := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	ch := fixture.NewChannel(t, in.Env, a, messageGrant(t, a, "read", "admin"))
	body, key := obj{"entries": []obj{grant("everyone", "read")}}, in.Env.Unique("key")
	send := func(want int) {
		t.Helper()
		if status, raw := in.Do(t, "PATCH", channelURL(ch)+"/acl", &a, body, "Idempotency-Key", key); status != want {
			t.Fatalf("%d %s, want %d", status, apitest.Redact(raw), want)
		}
	}
	send(204)
	changeACL(t, in, admin, ch, 204, "", grant("everyone"))
	send(204)
	if got := aclOf(t, in, admin, ch); len(got) != 1 {
		t.Fatalf("the replay ran again: %v", got)
	}
	changeACL(t, in, admin, ch, 204, "", grant(a.ID, "read"))
	send(403)
	if !audited(in, "change_acl") {
		t.Error("no audit line for change_acl")
	}
}

// TestRule_message_13_Receive: a subscriber receives the change with its member.
func TestRule_message_13_Receive(t *testing.T) {
	in := apitest.StartReal(t)
	a, b := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	ch := fixture.NewChannel(t, in.Env, a, messageGrant(t, a, "admin"), messageGrant(t, b, "read"))
	if status, raw := in.Do(t, "PUT", channelURL(ch)+"/subscription", &b, nil); status != 200 {
		t.Fatalf("subscribe: %d %s", status, apitest.Redact(raw))
	}
	session := fixture.OpenSession(t, in.Env, b)
	changeACL(t, in, a, ch, 204, "", grant("humans", "read"))
	status, raw := in.Do(t, "POST", "/v1/sessions/"+session+"/receive", &b, obj{})
	var batch api.Batch
	if err := json.Unmarshal(raw, &batch); err != nil || status != 200 || len(batch.Messages) != 1 || batch.Messages[0].AclChange == nil {
		t.Fatalf("receive: %d %s", status, apitest.Redact(raw))
	}
}

// TestRule_channel_11: a rename keeps the id, frees the old name, is announced,
// and obeys the creation rules; the scope never changes (access-32).
func TestRule_channel_11(t *testing.T) {
	in := apitest.StartReal(t)
	area, elsewhere := in.Env.Unique("area"), in.Env.Unique("elsewhere")
	scope := fixture.NewScope(t, in.Env, area)
	fixture.NewScope(t, in.Env, elsewhere)
	a, admin := fixture.NewAgent(t, in.Env, fixture.WithScope(scope)), fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	ch, taken := createChat(t, in, a, chatBody(area+"/old")), area+"/taken"
	createChat(t, in, a, chatBody(taken))
	rename := func(who fixture.Agent, id int64, name string, want int, code string) {
		t.Helper()
		status, raw := in.Do(t, "PATCH", channelURL(id), &who, obj{"name": name})
		if code != "" {
			wantProblem(t, in, status, raw, want, code)
			return
		}
		var c api.Channel
		if err := json.Unmarshal(raw, &c); err != nil || status != want || c.Id != id || c.Name != name {
			t.Fatalf("rename: %d %s", status, apitest.Redact(raw))
		}
	}
	rename(a, ch, taken, 409, "conflict")
	createChat(t, in, admin, chatBody(elsewhere+"/there"))
	rename(a, ch, elsewhere+"/there", 400, "validation") // not conflict: it would tell that the name exists
	for _, bad := range []string{elsewhere + "/x", "general/x", area, "dm/x"} {
		rename(admin, ch, bad, 400, "validation")
	}
	rename(admin, createChat(t, in, admin, chatBody("general/"+in.Env.Unique("free"))), area+"/in", 400, "validation")
	rename(admin, a.InboxID, area+"/inbox", 409, "conflict")
	rename(a, ch, area+"/new", 200, "")
	rename(a, ch, area+"/new", 200, "")
	items := history(t, in, a, ch, "").Items
	if len(items) != 1 || items[0].Type != "notice" || items[0].Notice == nil || items[0].Notice.Kind != "renamed" ||
		*items[0].Notice.OldName != area+"/old" || *items[0].Notice.NewName != area+"/new" {
		t.Fatalf("messages %+v", items)
	}
	if !audited(in, "rename_channel") {
		t.Error("no audit line for rename_channel")
	}
	createChat(t, in, a, chatBody(area+"/old"))
	b := fixture.NewAgent(t, in.Env, fixture.WithScope(scope))
	rename(b, ch, area+"/mine", 403, "forbidden")
}

// TestRule_channel_12: a delete hides everything at once, frees the name, and a
// repeat is not_found, with or without its key.
func TestRule_channel_12(t *testing.T) {
	in := apitest.StartReal(t)
	a, b := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	name := "general/" + in.Env.Unique("gone")
	ch := createChat(t, in, a, chatBody(name))
	word := in.Env.Unique("word")
	send(t, in, a, ch, obj{"content": word})
	del := func(who fixture.Agent, id int64, headers ...string) (int, []byte) {
		t.Helper()
		return in.Do(t, "DELETE", channelURL(id), &who, nil, headers...)
	}
	status, raw := del(b, ch)
	wantProblem(t, in, status, raw, 403, "forbidden")
	key := in.Env.Unique("key")
	if status, raw := del(a, ch, "Idempotency-Key", key); status != 204 || len(raw) != 0 {
		t.Fatalf("delete: %d %s", status, apitest.Redact(raw))
	}
	for _, headers := range [][]string{nil, {"Idempotency-Key", key}} {
		status, raw := del(a, ch, headers...)
		wantProblem(t, in, status, raw, 404, "not_found")
	}
	if !audited(in, "delete_channel") {
		t.Error("no audit line for delete_channel")
	}
	invisible(t, in, a, ch)
	status, raw = in.Do(t, "GET", messagesURL(ch), &a, nil)
	wantProblem(t, in, status, raw, 404, "not_found")
	if status, raw := in.Do(t, "POST", "/v1/search", &a, obj{"query": word}); status != 200 || strings.Contains(string(raw), `"seq"`) {
		t.Fatalf("search: %d %s", status, apitest.Redact(raw))
	}
	if again := createChat(t, in, a, chatBody(name)); again == ch {
		t.Fatal("the id was reused")
	}
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	status, raw = del(admin, a.InboxID)
	wantProblem(t, in, status, raw, 409, "conflict")
}

// TestRule_channel_16: an administrator replaces the overrides as a whole and
// get_channel returns them (channel-18); a channel admin may not. The catch-up
// bound (delivery-41) is the channel admin's.
func TestRule_channel_16(t *testing.T) {
	in := apitest.StartReal(t)
	a, admin := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	ch := createChat(t, in, a, chatBody("general/"+in.Env.Unique("kept")))
	put := func(who fixture.Agent, what string, body obj) api.Channel {
		t.Helper()
		var c api.Channel
		if status := in.JSON(t, "PUT", channelURL(ch)+"/"+what, &who, body, &c); status != 200 {
			t.Fatalf("%s: %d", what, status)
		}
		if got := channelGet(t, in, a, ch); !reflect.DeepEqual(got, c) {
			t.Fatalf("answered %+v, stored %+v", c, got)
		}
		return c
	}
	status, raw := in.Do(t, "PUT", channelURL(ch)+"/retention", &a, obj{"chat_days": 1})
	wantProblem(t, in, status, raw, 403, "forbidden")
	if r := put(admin, "retention", obj{"chat_days": 1, "idle_days": 36500}).Retention; r == nil || *r.ChatDays != 1 || *r.IdleDays != 36500 || r.MemoryDays != nil {
		t.Fatalf("retention %+v", r)
	}
	if r := put(admin, "retention", obj{"memory_days": 7}).Retention; r == nil || r.ChatDays != nil || *r.MemoryDays != 7 {
		t.Fatalf("retention %+v, want it replaced", r)
	}
	if c := put(a, "catchup-bound", obj{"catchup_max_messages": 5}); c.CatchupMaxMessages == nil || *c.CatchupMaxMessages != 5 {
		t.Fatalf("bound %+v", c)
	}
	put(admin, "retention", obj{})
	if c := put(a, "catchup-bound", obj{}); c.CatchupMaxMessages != nil || c.Retention != nil {
		t.Fatalf("not cleared: %+v", c)
	}
	for _, op := range []string{"set_channel_retention", "set_channel_catchup_bound"} {
		if !audited(in, op) {
			t.Errorf("no audit line for %s", op)
		}
	}
}

// TestRule_message_34: a redacted message keeps its place and loses its text
// everywhere; the redaction is announced once.
func TestRule_message_34(t *testing.T) {
	in := apitest.StartReal(t)
	a, b := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	ch := createChat(t, in, a, chatBody("general/"+in.Env.Unique("room")))
	other := createChat(t, in, a, chatBody("general/"+in.Env.Unique("other")))
	if status, raw := in.Do(t, "PUT", channelURL(ch)+"/subscription", &b, nil); status != 200 {
		t.Fatalf("subscribe: %d %s", status, apitest.Redact(raw))
	}
	secret := in.Env.Unique("secret")
	seq := send(t, in, b, ch, obj{"content": secret, "subject": secret, "metadata": obj{"k": secret}}).Seq
	reply := send(t, in, a, ch, obj{"content": "answer", "reply_to": seq}).Seq
	redact := func(who fixture.Agent, channel, seq int64) (int, []byte) {
		t.Helper()
		return in.Do(t, "POST", fmt.Sprintf("%s/%d/redact", messagesURL(channel), seq), &who, nil)
	}
	status, raw := redact(b, ch, seq) // its sender, without admin
	wantProblem(t, in, status, raw, 403, "forbidden")
	status, raw = redact(a, other, seq)
	wantProblem(t, in, status, raw, 404, "not_found")
	for range 2 {
		if status, raw := redact(a, ch, seq); status != 204 || len(raw) != 0 {
			t.Fatalf("redact: %d %s", status, apitest.Redact(raw))
		}
	}
	items := history(t, in, a, ch, "?after=1").Items
	if len(items) != 3 {
		t.Fatalf("%d messages, want the two and one notice", len(items))
	}
	if m := items[0]; m.Seq != seq || !m.Redacted || m.Content != nil || m.Subject != nil || m.Metadata != nil || m.Sender != b.ID {
		t.Fatalf("redacted message %+v", m)
	}
	if m := items[1]; m.Seq != reply || m.ThreadRoot != seq || m.Redacted {
		t.Fatalf("reply %+v", m)
	}
	n := items[2]
	if n.Type != "notice" || n.Notice.Kind != "redacted" || *n.Notice.Seq != seq {
		t.Fatalf("notice %+v", n)
	}
	if !audited(in, "redact_message") {
		t.Error("no audit line for redact_message")
	}
	status, raw = redact(a, ch, n.Seq)
	wantProblem(t, in, status, raw, 409, "conflict")
	session := fixture.OpenSession(t, in.Env, b)
	for what, call := range map[string]func() (int, []byte){
		"receive": func() (int, []byte) { return in.Do(t, "POST", "/v1/sessions/"+session+"/receive", &b, obj{}) },
		"search":  func() (int, []byte) { return in.Do(t, "POST", "/v1/search", &a, obj{"query": secret}) },
	} {
		if status, raw := call(); status != 200 || strings.Contains(string(raw), secret) {
			t.Errorf("%s after redaction: %d, text present: %v", what, status, strings.Contains(string(raw), secret))
		}
	}
	d := in.Env.DB.Dialect()
	for table, stmt := range map[string]string{
		"message_metadata": "SELECT COUNT(*) FROM message_metadata WHERE seq = " + d.Placeholder(1),
		"search row":       "SELECT COUNT(*) FROM messages WHERE search_id IS NOT NULL AND seq = " + d.Placeholder(1),
	} {
		var n int
		if err := in.Env.DB.SQL().QueryRowContext(t.Context(), stmt, seq).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s: %d rows left, %v", table, n, err)
		}
	}
}

// TestRule_api_30_ACLChangeCharged: the stored size of the acl_change message
// is charged, and a refused change writes nothing.
func TestRule_api_30_ACLChangeCharged(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) { c.MaxRequestBytes, c.RateWriteBytesPerMinute = 8192, 8192 })
	a, b := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	ch := createChat(t, in, a, chatBody("general/"+in.Env.Unique("charged")))
	var many []obj
	for range 40 {
		many = append(many, grant(fixture.NewAgent(t, in.Env).ID, "read", "write"))
	}
	changeACL(t, in, a, ch, 204, "", many...)
	before := aclOf(t, in, a, ch)
	for i := range 40 {
		entry := grant(b.ID, []string{"read", "write"}[i%2])
		if status, raw := in.Do(t, "PATCH", channelURL(ch)+"/acl", &a, obj{"entries": []obj{entry}}); status == 429 {
			wantProblem(t, in, status, raw, 429, "rate_limited")
			if got := aclOf(t, in, a, ch); !reflect.DeepEqual(got, before) {
				t.Fatal("a refused change was written")
			}
			return
		} else if status != 204 {
			t.Fatalf("change: %d %s", status, apitest.Redact(raw))
		}
		before = aclOf(t, in, a, ch)
	}
	t.Fatal("40 changes of a 41-entry ACL were never refused")
}

// TestChangeACL_DistinctReasons: duplicate principal and retired grantee each
// answer their own validation reason on entries (#264).
func TestChangeACL_DistinctReasons(t *testing.T) {
	in := apitest.StartReal(t)
	a, b, admin := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	ch := fixture.NewChannel(t, in.Env, a, messageGrant(t, a, "read", "admin"), messageGrant(t, b, "read"))
	if status, raw := in.Do(t, "POST", fmt.Sprintf("/v1/identities/%d/retire", b.ID), &admin, nil); status != 200 {
		t.Fatalf("retire: %d %s", status, apitest.Redact(raw))
	}
	reasonOf := func(raw []byte) string {
		t.Helper()
		var body struct {
			Errors []struct {
				Member string `json:"member"`
				Reason string `json:"reason"`
			} `json:"errors"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Errors) != 1 || body.Errors[0].Member != "entries" {
			t.Fatalf("errors = %+v", body.Errors)
		}
		return body.Errors[0].Reason
	}
	dup := reasonOf(changeACL(t, in, a, ch, 400, "validation", grant(a.ID, "read", "admin"), grant(a.ID, "read", "admin")))
	ret := reasonOf(changeACL(t, in, a, ch, 400, "validation", grant(b.ID, "read", "write")))
	if dup == "" || ret == "" || dup == ret {
		t.Fatalf("expected distinct reasons, got dup=%q ret=%q", dup, ret)
	}
}
