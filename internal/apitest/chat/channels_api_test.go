//go:build apitest

package chat

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

const channelPath = "/v1/channels"

func channelURL(id int64) string { return fmt.Sprintf("%s/%d", channelPath, id) }
func page(t *testing.T, in *apitest.Instance, a fixture.Agent, query string) api.ChannelPage {
	t.Helper()
	var out api.ChannelPage
	if status := in.JSON(t, "GET", channelPath+"?"+query, &a, nil, &out); status != 200 || out.Items == nil {
		t.Fatalf("list %q: status %d page %+v", query, status, out)
	}
	return out
}

func channelGet(t *testing.T, in *apitest.Instance, a fixture.Agent, id int64) api.Channel {
	t.Helper()
	var out api.Channel
	if status := in.JSON(t, "GET", channelURL(id), &a, nil, &out); status != 200 || out.Id != id || time.Time(out.CreatedAt).IsZero() {
		t.Fatalf("get %d: status %d body %+v", id, status, out)
	}
	return out
}

func wantProblem(t *testing.T, in *apitest.Instance, status int, raw []byte, want int, code string) {
	t.Helper()
	if got, _, _ := in.Problem(t, raw); status != want || got != code {
		t.Fatalf("got %d %s, want %d %s", status, apitest.Redact(raw), want, code)
	}
}

func comparableProblem(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	delete(body, "request_id")
	return body
}

func invisible(t *testing.T, in *apitest.Instance, a fixture.Agent, id int64) map[string]any {
	t.Helper()
	status, raw := in.Do(t, "GET", channelURL(id), &a, nil)
	wantProblem(t, in, status, raw, 404, "not_found")
	return comparableProblem(t, raw)
}

func createChat(t *testing.T, in *apitest.Instance, a fixture.Agent, body map[string]any) int64 {
	t.Helper()
	status, raw := in.Do(t, "POST", channelPath, &a, body)
	var out api.ChannelReceipt
	if err := json.Unmarshal(raw, &out); err != nil || status != 201 || out.Id <= 0 {
		t.Fatalf("create: %d %s", status, apitest.Redact(raw))
	}
	return out.Id
}

func chatBody(name string) map[string]any { return map[string]any{"name": name, "kind": "chat"} }
func grantBody(name string, id int64) map[string]any {
	b := chatBody(name)
	b["acl"] = []any{map[string]any{"identity": id, "permissions": []string{"read"}}}
	return b
}

func TestRule_channel_18_ListAndGet(t *testing.T) {
	in := apitest.StartReal(t)
	prefix := in.Env.Unique("area")
	scope := fixture.NewScope(t, in.Env, prefix)
	a := fixture.NewAgent(t, in.Env, fixture.WithScope(scope))
	name := prefix + "/public"
	id := createChat(t, in, a, chatBody(name))
	c := channelGet(t, in, a, id)
	if c.Name != name || c.Kind != "chat" || c.Creator == nil || *c.Creator != a.ID || c.Scope == nil || *c.Scope != scope {
		t.Fatalf("channel %+v", c)
	}
	filter := fmt.Sprintf("scope=%d&kind=chat&subscribed=false", scope)
	items := page(t, in, a, filter).Items
	if len(items) != 1 || items[0].Id != id || items[0].Subscribed || items[0].Kind != "chat" || items[0].Name != name || items[0].Scope == nil || *items[0].Scope != scope {
		t.Fatalf("summaries %+v", items)
	}
	if got := page(t, in, a, "kind=chat&subscribed=true"); len(got.Items) != 0 {
		t.Fatalf("subscribed %+v", got)
	}
	first := page(t, in, a, "limit=1")
	if len(first.Items) != 1 || first.NextCursor == nil {
		t.Fatalf("first page %+v", first)
	}
	second := page(t, in, a, "limit=1&cursor="+url.QueryEscape(*first.NextCursor))
	if len(second.Items) != 1 || second.Items[0].Name <= first.Items[0].Name || second.NextCursor != nil {
		t.Fatalf("second page %+v", second)
	}
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, id, nil); err != nil {
		t.Fatal(err)
	}
	invisible(t, in, a, id)
	if got := page(t, in, a, filter); len(got.Items) != 0 {
		t.Fatal("private channel remained visible")
	}
	if err := in.Env.DB.InTx(t.Context(), func(tx *sql.Tx) error {
		s := channels.NewStore(in.Env.DB)
		if _, err := s.LockLive(t.Context(), tx, id); err != nil {
			return err
		}
		return s.Hide(t.Context(), tx, id)
	}); err != nil {
		t.Fatal(err)
	}
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	hidden := invisible(t, in, admin, id)
	missing := invisible(t, in, admin, 999999999)
	if !reflect.DeepEqual(hidden, missing) {
		t.Fatalf("hidden %v differs from missing %v", hidden, missing)
	}
}

func TestRule_access_31_ScopeName(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env, fixture.WithScope(fixture.NewScope(t, in.Env, in.Env.Unique("own"))))
	other := in.Env.Unique("other")
	fixture.NewScope(t, in.Env, other)
	refusal := func(prefix string) map[string]any {
		status, raw := in.Do(t, "POST", channelPath, &a, chatBody(prefix+"/chat"))
		wantProblem(t, in, status, raw, 400, "validation")
		return comparableProblem(t, raw)
	}
	existing, unclaimed := refusal(other), refusal(in.Env.Unique("absent"))
	if !reflect.DeepEqual(existing, unclaimed) {
		t.Fatalf("other scope %v differs from unclaimed %v", existing, unclaimed)
	}
}

func TestRule_access_16_CreationSetting(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) { c.ChannelCreationOpen = false })
	a := fixture.NewAgent(t, in.Env)
	body := chatBody(in.Env.Unique("open"))
	status, raw := in.Do(t, "POST", channelPath, &a, body)
	wantProblem(t, in, status, raw, 403, "forbidden")
	createChat(t, in, fixture.NewAgent(t, in.Env, fixture.WithAdmin()), body)
}

func TestRule_access_17_API(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	b := fixture.NewAgent(t, in.Env)
	body := chatBody(in.Env.Unique("public"))
	id := createChat(t, in, a, body)
	channelGet(t, in, b, id)
	status, raw := in.Do(t, "POST", channelPath, &a, body)
	wantProblem(t, in, status, raw, 409, "conflict")
	empty := chatBody(in.Env.Unique("private"))
	empty["acl"] = []any{}
	var receipt map[string]int64
	if status := in.JSON(t, "POST", channelPath, &a, empty, &receipt); status != 201 || len(receipt) != 1 || receipt["id"] <= 0 {
		t.Fatalf("receipt %d %+v", status, receipt)
	}
	invisible(t, in, a, receipt["id"])
	channelGet(t, in, fixture.NewAgent(t, in.Env, fixture.WithAdmin()), receipt["id"])
}

func TestRule_access_20_EntryVisibility(t *testing.T) {
	in := apitest.StartReal(t)
	prefix := in.Env.Unique("first")
	a := fixture.NewAgent(t, in.Env, fixture.WithScope(fixture.NewScope(t, in.Env, prefix)))
	b := fixture.NewAgent(t, in.Env, fixture.WithScope(fixture.NewScope(t, in.Env, in.Env.Unique("second"))))
	var hidden map[string]any
	for _, id := range []int64{b.ID, 999999999} {
		status, raw := in.Do(t, "POST", channelPath, &a, grantBody(prefix+"/channel", id))
		wantProblem(t, in, status, raw, 404, "not_found")
		body := comparableProblem(t, raw)
		if hidden != nil && !reflect.DeepEqual(hidden, body) {
			t.Fatalf("invisible grantee %v differs from missing %v", hidden, body)
		}
		hidden = body
	}
	id := createChat(t, in, fixture.NewAgent(t, in.Env), grantBody(in.Env.Unique("other"), b.ID))
	invisible(t, in, b, id)
}

func TestRule_channel_06_InboxesDisabled(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) { c.InboxesEnabled = false })
	a := fixture.NewAgent(t, in.Env)
	if got := page(t, in, a, "kind=inbox"); len(got.Items) != 0 {
		t.Fatal("inboxes listed")
	}
	invisible(t, in, a, a.InboxID)
}

func TestRule_channel_06_BackfillAtStart(t *testing.T) {
	var admin fixture.Agent
	var name, badName string
	var badID int64
	if !t.Run("disabled", func(t *testing.T) {
		in := apitest.StartReal(t, func(c *config.Config) { c.InboxesEnabled = false })
		admin = fixture.NewAgent(t, in.Env, fixture.WithAdmin())
		// The schema permits names that cannot form an inbox. Put one
		// before the healthy owner so a premature return cannot pass.
		badName = "!" + in.Env.Unique("invalid")
		d := in.Env.DB.Dialect()
		var err error
		badID, err = d.InsertReturningID(t.Context(), in.Env.Owner, "INSERT INTO identities (name,kind,admin,created_at) VALUES ("+d.Placeholder(1)+",'agent',"+d.Placeholder(2)+","+d.Now()+")", badName, d.Bool(false))
		if err != nil {
			t.Fatal(err)
		}
		name = in.Env.Unique("pending")
		if status, _ := in.Do(t, "POST", "/v1/identities", &admin, map[string]any{"name": name, "kind": "agent"}); status != 201 {
			t.Fatalf("create agent: %d", status)
		}
		var n int
		if err := in.Env.DB.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM channels WHERE live_name="+in.Env.DB.Dialect().Placeholder(1), "dm/"+name).Scan(&n); err != nil || n != 0 {
			t.Fatalf("disabled: %d %v", n, err)
		}
	}) {
		return
	}
	in := apitest.StartReal(t)
	d := in.Env.DB.Dialect()
	if _, err := in.Env.Owner.ExecContext(t.Context(), "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+d.Placeholder(1), badID); err != nil { //nolint:gosec // Only dialect SQL is interpolated. The id is bound.
		t.Fatal(err)
	}
	logs := in.LogText()
	if !strings.Contains(logs, "skipping invalid inbox owner") || !strings.Contains(logs, fmt.Sprintf("\"identity_id\":%d", badID)) || strings.Contains(logs, badName) {
		t.Fatal("missing safe diagnostic for invalid inbox owner")
	}
	var n int
	if err := in.Env.DB.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM channels WHERE owner_id="+d.Placeholder(1), badID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("invalid owner's inboxes: %d %v", n, err)
	}
	for _, it := range page(t, in, admin, "kind=inbox&limit=200").Items {
		if it.Name == "dm/"+name {
			return
		}
	}
	t.Fatal("missing inbox after enabling")
}

func TestRule_channel_19_InboxScopeInList(t *testing.T) {
	in := apitest.StartReal(t)
	scope := fixture.NewScope(t, in.Env, in.Env.Unique("scope"))
	a := fixture.NewAgent(t, in.Env, fixture.WithScope(scope))
	items := page(t, in, a, fmt.Sprintf("scope=%d&subscribed=true", scope)).Items
	if len(items) != 1 || items[0].Id != a.InboxID || !items[0].Subscribed || items[0].Kind != "inbox" || items[0].Scope == nil || *items[0].Scope != scope {
		t.Fatalf("inbox %+v", items)
	}
}

func TestRule_channel_15_GeneralExists(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	for _, it := range page(t, in, a, "kind=chat&limit=200").Items {
		if it.Name == "general" {
			c := channelGet(t, in, a, it.Id)
			if c.Scope != nil || c.Creator != nil || c.Kind != "chat" {
				t.Fatalf("general %+v", c)
			}
			return
		}
	}
	t.Fatal("missing general")
}

func TestCreateChannel_ACLIdentityRetiresMeanwhile(t *testing.T) { retireDuringCreate(t, false) }
func TestCreateChannel_AfterActorRetired(t *testing.T)           { retireDuringCreate(t, true) }
func retireDuringCreate(t *testing.T, actor bool) {
	t.Helper()
	in := apitest.StartReal(t)
	a, b := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	name := in.Env.Unique("race")
	body := grantBody(name, b.ID)
	target := b.ID
	if actor {
		target = a.ID
	}
	reached, release := hook.Pause(t, "chat.create_channel.before_lock")
	defer release()
	done := make(chan error, 1)
	var status int
	var raw []byte
	go func() {
		var err error
		status, raw, err = in.TryDo(t.Context(), "POST", channelPath, &a, body)
		done <- err
	}()
	select {
	case <-reached:
	case err := <-done:
		t.Fatalf("early answer: %d %s %v", status, apitest.Redact(raw), err)
	case <-time.After(20 * time.Second):
		t.Fatal("did not reach before_lock")
	}
	d := in.Env.DB.Dialect()
	if _, err := in.Env.DB.SQL().ExecContext(t.Context(), "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+d.Placeholder(1), target); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if actor {
		wantProblem(t, in, status, raw, 401, "unauthenticated")
	} else {
		wantProblem(t, in, status, raw, 400, "validation")
		if _, _, errs := in.Problem(t, raw); len(errs) != 1 || errs[0]["member"] != "acl[0]" {
			t.Fatalf("entry: %s", apitest.Redact(raw))
		}
	}
	var n int
	if err := in.Env.DB.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM channels WHERE name="+d.Placeholder(1), name).Scan(&n); err != nil || n != 0 {
		t.Fatalf("channels: %d %v", n, err)
	}
	if err := in.Env.DB.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM acl_identities WHERE identity_id="+d.Placeholder(1), b.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("grants: %d %v", n, err)
	}
}

// The stored receipt contains the id, never the old visibility decision.
func TestCreateChannel_ReplayAfterACLLoss(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	body := chatBody(in.Env.Unique("replay"))
	const key = "f4d7a737-9b65-43c8-98b4-094e3179d10e"
	var ch api.Channel
	if status := in.JSON(t, "POST", channelPath, &a, body, &ch, "Idempotency-Key", key); status != 201 || ch.Id <= 0 || ch.Name != body["name"] {
		t.Fatalf("fresh: %d %+v", status, ch)
	}
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, ch.Id, nil); err != nil {
		t.Fatal(err)
	}
	var receipt map[string]int64
	if status := in.JSON(t, "POST", channelPath, &a, body, &receipt, "Idempotency-Key", key); status != 201 || len(receipt) != 1 || receipt["id"] != ch.Id {
		t.Fatalf("replay: %d %+v", status, receipt)
	}
}

func TestRule_channel_10_Tasks(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	name := "general/" + in.Env.Unique("backlog")
	id := createChat(t, in, a, map[string]any{"name": name, "kind": "tasks"})
	if c := channelGet(t, in, a, id); c.Kind != "tasks" || c.Name != name {
		t.Fatalf("channel %+v", c)
	}
	has := func(kind string) bool {
		t.Helper()
		items := page(t, in, a, "limit=200&kind="+kind).Items
		return slices.ContainsFunc(items, func(c api.ChannelSummary) bool { return c.Id == id && string(c.Kind) == kind })
	}
	if !has("tasks") {
		t.Fatal("task list missing from kind=tasks")
	}
	if slices.ContainsFunc(page(t, in, a, "limit=200&kind=chat").Items, func(c api.ChannelSummary) bool { return c.Id == id }) {
		t.Fatal("task list listed as chat")
	}
}
