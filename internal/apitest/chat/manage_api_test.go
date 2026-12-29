//go:build apitest

package chat

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/channels"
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

func messagesOf(t *testing.T, in *apitest.Instance, a fixture.Agent, ch int64) []api.Message {
	t.Helper()
	var out api.HistoryPage
	if status := in.JSON(t, "GET", channelURL(ch)+"/messages", &a, nil, &out); status != 200 {
		t.Fatalf("history: %d", status)
	}
	return out.Items
}

// entry is a stored grant for the fixtures.
func entry(t *testing.T, id int64, perms ...string) access.Entry {
	t.Helper()
	e, err := channels.CreationEntry(id, "", perms)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// TestRule_access_23: a change sets the named principals exactly, leaves the
// others, and is recorded with the ACL before and after (access-12); a change
// that changes nothing is not.
func TestRule_access_23(t *testing.T) {
	in := apitest.StartReal(t)
	a, b := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	ch := fixture.NewChannel(t, in.Env, a, entry(t, a.ID, "read", "admin"))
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
	items := messagesOf(t, in, a, ch)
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
	ch := fixture.NewChannel(t, in.Env, a, entry(t, a.ID, "read", "admin"), entry(t, b.ID, "read"), entry(t, human.ID, "read", "admin"), entry(t, admin.ID, "read"))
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
	ch := fixture.NewChannel(t, in.Env, a, entry(t, a.ID, "admin"), entry(t, b.ID, "write"))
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

// TestChangeACL_Replay: a repeated key changes nothing, and one whose caller
// lost admin since is refused.
func TestChangeACL_Replay(t *testing.T) {
	in := apitest.StartReal(t)
	a, admin := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	ch := fixture.NewChannel(t, in.Env, a, entry(t, a.ID, "read", "admin"))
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
	if log := in.LogText(); strings.Count(log, `"operation":"change_acl"`) == 0 {
		t.Error("no audit line for change_acl")
	}
}

// TestRule_message_13_Receive: a subscriber receives the change with its member.
func TestRule_message_13_Receive(t *testing.T) {
	in := apitest.StartReal(t)
	a, b := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	ch := fixture.NewChannel(t, in.Env, a, entry(t, a.ID, "admin"), entry(t, b.ID, "read"))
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
