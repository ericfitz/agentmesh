//go:build apitest

package cross

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

const (
	absentID        = 9007199254740991
	accessRequestID = "2ba82e81-e738-47fc-8b69-e52733af1b39"
)

type accessRequest struct {
	method, path string
	body         any
}

// The same request ID makes the refusal bodies comparable byte for byte.
func (r accessRequest) do(t *testing.T, in *apitest.Instance, who *fixture.Agent, headers ...string) (int, []byte) {
	t.Helper()
	return in.Do(t, r.method, r.path, who, r.body, append([]string{"X-Request-Id", accessRequestID}, headers...)...)
}

func requireRefusal(t *testing.T, status int, raw []byte, want int, detail string) {
	t.Helper()
	code := map[int]string{401: "unauthenticated", 403: "forbidden", 404: "not_found", 500: "internal"}[want]
	var p map[string]any
	if status != want || json.Unmarshal(raw, &p) != nil || p["code"] != code || p["status"] != float64(want) || p["retryable"] != (want == 500) ||
		p["request_id"] != accessRequestID || (detail != "" && p["detail"] != detail) {
		t.Fatalf("HTTP %d, want HTTP %d %s with the expected refusal", status, want, code)
	}
	if want == 500 && (len(p) != 7 || p["type"] != "urn:agentmesh:problem:internal" || p["title"] != "Internal error") {
		t.Fatal("unexpected data in internal error")
	}
}

func assertTablesUnchanged(t *testing.T, in *apitest.Instance, before map[string]map[[32]byte]int) {
	t.Helper()
	after := snapshotTables(t, in)
	for name, rows := range before {
		if !maps.Equal(rows, after[name]) {
			t.Errorf("request changed %s", name)
		}
	}
}

// Use the same endpoints for ordinary, missing-target and impossible
// principals. List has no target. Two of the creates can name a scope.
func adminRequests(in *apitest.Instance, identity, token, scope int64) map[string]accessRequest {
	return map[string]accessRequest{
		"createIdentity":        {"POST", "/v1/identities", map[string]any{"name": in.Env.Unique("newagent"), "kind": "agent", "scope": scope}},
		"createScope":           {"POST", "/v1/scopes", map[string]any{"name": in.Env.Unique("newscope")}},
		"resetCredential":       {"POST", fmt.Sprintf("/v1/identities/%d/reset-credential", identity), nil},
		"retireIdentity":        {"POST", fmt.Sprintf("/v1/identities/%d/retire", identity), nil},
		"createEnrollmentToken": {"POST", "/v1/enrollment-tokens", map[string]any{"uses": 1, "scope": scope}},
		"listEnrollmentTokens":  {"GET", "/v1/enrollment-tokens", nil},
		"revokeEnrollmentToken": {"POST", fmt.Sprintf("/v1/enrollment-tokens/%d/revoke", token), nil},
		"listScopes":            {"GET", "/v1/scopes", nil},
		"markScopeDone":         {"POST", fmt.Sprintf("/v1/scopes/%d/done", scope), nil},
		"retireScope":           {"POST", fmt.Sprintf("/v1/scopes/%d/retire", scope), nil},
	}
}

func channelRequests(id int64) map[string]accessRequest {
	path := fmt.Sprintf("/v1/channels/%d", id)
	return map[string]accessRequest{
		"getChannel":  {"GET", path, nil},
		"getHistory":  {"GET", path + "/messages", nil},
		"sendMessage": {"POST", path + "/messages", map[string]string{"content": "hello"}},
		"subscribe":   {"PUT", path + "/subscription", nil},
	}
}

// managementRequests are the operations that manage the channel id.
func managementRequests(id int64) map[string]accessRequest {
	path := fmt.Sprintf("/v1/channels/%d", id)
	return map[string]accessRequest{
		"getAcl":    {"GET", path + "/acl", nil},
		"changeAcl": {"PATCH", path + "/acl", `{"entries":[{"group":"humans","permissions":["read"]}]}`},

		"renameChannel":          {"PATCH", path, map[string]string{"name": fmt.Sprintf("general/renamed-%d", id)}},
		"deleteChannel":          {"DELETE", path, nil},
		"setChannelCatchupBound": {"PUT", path + "/catchup-bound", `{"catchup_max_messages":5}`},
		"setChannelRetention":    {"PUT", path + "/retention", `{"chat_days":5}`},
		"redactMessage":          {"POST", path + "/messages/1/redact", nil},
	}
}

// taskRequests are the writes and reads on one task of the list id.
func taskRequests(id, task int64) map[string]accessRequest {
	list := fmt.Sprintf("/v1/channels/%d/tasks", id)
	one := fmt.Sprintf("%s/%d", list, task)
	return map[string]accessRequest{
		"createTask":  {"POST", list, map[string]string{"subject": "new"}},
		"updateTask":  {"PATCH", one, map[string]string{"subject": "changed"}},
		"claimTask":   {"POST", one + "/claim", "{}"},
		"releaseTask": {"POST", one + "/release", "{}"},
		"deferTask":   {"POST", one + "/defer", map[string]bool{"deferred": true}},
		"undeferTask": {"POST", one + "/undefer", "{}"},
		"deleteTask":  {"DELETE", one, nil},

		"getTask":          {"GET", one, nil},
		"listTasks":        {"GET", list, nil},
		"listTaskComments": {"GET", one + "/comments", nil},
		"getTaskHistory":   {"GET", one + "/history", nil},
	}
}

// memoryRequests are the writes and reads on one memory of the channel id.
func memoryRequests(id, memory int64) map[string]accessRequest {
	channel := fmt.Sprintf("/v1/channels/%d/memories", id)
	one := fmt.Sprintf("%s/%d", channel, memory)
	return map[string]accessRequest{
		"createMemory":     {"POST", channel, map[string]string{"content": "new"}},
		"editMemory":       {"PATCH", one, map[string]string{"content": "changed"}},
		"deleteMemory":     {"DELETE", one, nil},
		"getMemory":        {"GET", one, nil},
		"getMemoryHistory": {"GET", one + "/history", nil},
		"restoreMemory":    {"POST", one + "/restore", nil},
		"clearMemoryFlag":  {"POST", one + "/clear-flag", nil},
	}
}

func sessionRequests(id string) map[string]accessRequest {
	path := "/v1/sessions/" + id
	return map[string]accessRequest{
		"closeSession": {"DELETE", path, nil},
		"touchSession": {"POST", path + "/touch", nil},
		"receive":      {"POST", path + "/receive", "{}"},
		"watch":        {"GET", path + "/watch?timeout=1", nil},
	}
}

func TestRule_access_42_ForbiddenBeforeLookup(t *testing.T) {
	in := apitest.StartReal(t)
	a, admin := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	scope := fixture.NewScope(t, in.Env, in.Env.Unique("existing"))
	existing := adminRequests(in, fixture.NewAgent(t, in.Env).ID, createToken(t, in, admin), scope)
	for id, r := range adminRequests(in, absentID, absentID, absentID) {
		t.Run(id, func(t *testing.T) {
			st, raw := r.do(t, in, &a)
			requireRefusal(t, st, raw, 403, "Administrator access is required.")
			st, present := existing[id].do(t, in, &a)
			if st != 403 || !bytes.Equal(raw, present) {
				t.Fatal("an absent target's refusal differs from an existing target's")
			}
		})
	}
}

func checkAccessRows(t *testing.T, cases map[string]func(*testing.T)) {
	t.Helper()
	// Consult internal/access/table.go through Decide. With no principal
	// or credential, only the open rows can allow a request.
	denied := 0
	var open []string
	implemented, err := handlers.Implemented()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range api.OperationIDs() {
		op := opmeta.SnakeName(id)
		d, err := access.Decide(nil, op, access.ServerFacts(op))
		if errors.Is(err, access.ErrNoRow) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if d.Allowed() {
			open = append(open, id)
			continue
		}
		// An operation that is not built yet has a row and answers 501 before
		// any lookup (TestRule_api_13_Operations): it has no refusal to show.
		if !implemented[id] {
			continue
		}
		if cases[id] == nil {
			t.Fatalf("missing refusal for %s", id)
		}
		denied++
	}
	// Pinned by name so that a denied row turning open fails here.
	if slices.Sort(open); !slices.Equal(open, []string{"getAuthorizationServerMetadata", "getInfo", "getLiveness", "issueToken", "registerClient"}) {
		t.Fatalf("open rows %v", open)
	}
	if len(cases) != denied {
		t.Fatalf("access rows: %d deniable, %d cases", denied, len(cases))
	}
}

func updateRegistration(t *testing.T, in *apitest.Instance, id, token string) (int, []byte) {
	t.Helper()
	return in.Do(t, "PUT", "/oauth/register/"+id, nil, map[string]string{"client_id": id}, "Authorization", "Bearer "+token, "X-Request-Id", accessRequestID)
}

func TestRule_access_01_EveryOperationRefuses(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) { c.ChannelCreationOpen = false })
	caller, admin := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	target := fixture.NewAgent(t, in.Env)
	scope := fixture.NewScope(t, in.Env, in.Env.Unique("owned"))
	enrollment := createToken(t, in, admin)
	// A non-nil empty slice selects an empty ACL; no argument selects the default.
	hidden := fixture.NewChannel(t, in.Env, target, []access.Entry{}...)
	session := fixture.OpenSession(t, in.Env, target)
	client, other := registerForExchange(t, in), registerForExchange(t, in)
	unknown, _, err := credential.New(credential.ServerToken)
	if err != nil {
		t.Fatal("cannot create unissued token")
	}

	cases := map[string]func(*testing.T){}
	for id, r := range adminRequests(in, target.ID, enrollment, scope) {
		cases[id] = func(t *testing.T) {
			st, raw := r.do(t, in, &caller)
			requireRefusal(t, st, raw, 403, "Administrator access is required.")
		}
	}
	for id, r := range map[string]accessRequest{
		"whoami":         {"GET", "/v1/whoami", nil},
		"listChannels":   {"GET", "/v1/channels", nil},
		"listIdentities": {"GET", "/v1/identities", nil},
		"openSession":    {"POST", "/v1/sessions", "{}"},
		"search":         {"POST", "/v1/search", `{"query":"x"}`},
		"memoryFeedback": {"POST", "/v1/memories/feedback", `{"feedback":[{"memory":1,"verdict":"used"}]}`},
	} {
		cases[id] = func(t *testing.T) {
			st, raw := r.do(t, in, nil)
			requireRefusal(t, st, raw, 401, "")
		}
	}
	cases["createChannel"] = func(t *testing.T) {
		body := map[string]string{"name": "general/" + in.Env.Unique("closed"), "kind": "chat"}
		st, raw := in.Do(t, "POST", "/v1/channels", &caller, body, "Idempotency-Key", in.Env.Unique("create"), "X-Request-Id", accessRequestID)
		requireRefusal(t, st, raw, 403, "Administrator access is required.")
	}
	attached := channelRequests(hidden)
	attached["unsubscribe"] = accessRequest{"DELETE", attached["subscribe"].path, nil}
	maps.Copy(attached, sessionRequests(session))
	managed := managementRequests(hidden)
	maps.Copy(attached, managed)
	maps.Copy(attached, taskRequests(hidden, absentID))
	maps.Copy(attached, memoryRequests(hidden, absentID))
	callerSession := fixture.OpenSession(t, in.Env, caller)
	for id, r := range attached {
		cases[id] = func(t *testing.T) {
			var headers []string
			if _, ok := managed[id]; ok && r.method != "GET" || id == "sendMessage" || id == "subscribe" || id == "unsubscribe" || strings.HasSuffix(id, "Task") || strings.HasSuffix(id, "Memory") || id == "clearMemoryFlag" {
				// With these headers a write would leave a receipt or move a lease,
				// which the sweep's table snapshot catches.
				headers = []string{"Idempotency-Key", in.Env.Unique("denied"), "Agentmesh-Session", callerSession}
			}
			st, raw := r.do(t, in, &caller, headers...)
			requireRefusal(t, st, raw, 404, "The object was not found.")
		}
	}
	cases["updateClient"] = func(t *testing.T) {
		st, raw := updateRegistration(t, in, client.ClientId, other.RegistrationAccessToken)
		var refusal map[string]any
		if st != 401 || json.Unmarshal(raw, &refusal) != nil || refusal["error"] != "invalid_client" {
			t.Fatalf("wrong client HTTP %d, want 401 invalid_client", st)
		}
		st, bad := updateRegistration(t, in, client.ClientId, "malformed")
		if st != 401 || !bytes.Equal(raw, bad) {
			t.Fatal("registration token format changed the refusal")
		}
	}
	cases["revokeToken"] = func(t *testing.T) {
		// Possession of a server token suffices. An unknown token or a
		// registration token must yield the same empty success (identity-26).
		for _, tok := range []string{unknown.Reveal(), other.RegistrationAccessToken} {
			st, raw := in.Do(t, "POST", "/oauth/revoke", nil, "token="+url.QueryEscape(tok), "Content-Type", "application/x-www-form-urlencoded")
			if st != 200 || len(raw) != 0 {
				t.Fatalf("revocation HTTP %d, want empty 200", st)
			}
		}
	}
	checkAccessRows(t, cases)
	before := snapshotTables(t, in)
	for id, run := range cases {
		t.Run(id, func(t *testing.T) {
			run(t)
		})
	}
	assertTablesUnchanged(t, in, before)
	// The positive control intentionally rotates the credential after the
	// no-write check. Neither refusal may consume this registration token.
	if st, _ := updateRegistration(t, in, other.ClientId, other.RegistrationAccessToken); st != 200 {
		t.Fatalf("own client update HTTP %d, want 200", st)
	}
}

func TestRule_access_40_NotFoundBeforeLapsed(t *testing.T) {
	in := apitest.StartReal(t)
	owner, other := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	sid := fixture.OpenSession(t, in.Env, owner)
	id, err := strconv.ParseInt(sid, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	live := sessionRequests(fixture.OpenSession(t, in.Env, owner))
	fixture.MoveSessionLease(t, in.Env, id, -time.Minute)
	ops := sessionRequests(sid)
	missing := sessionRequests(strconv.FormatInt(absentID, 10))
	for name, r := range ops {
		t.Run(name, func(t *testing.T) {
			st, raw := r.do(t, in, &other)
			requireRefusal(t, st, raw, 404, "The object was not found.")
			st, absent := missing[name].do(t, in, &other)
			if st != 404 || !bytes.Equal(raw, absent) {
				t.Fatal("another identity's lapsed session differs from a missing session")
			}
			if st, raw := live[name].do(t, in, &other); st != 404 || !bytes.Equal(raw, absent) {
				t.Fatal("another identity's live session differs from a missing session")
			}
		})
	}
	st, raw := ops["touchSession"].do(t, in, &owner)
	if code, _, _ := in.Problem(t, raw); st != 409 || code != "session_lapsed" {
		t.Fatalf("owner touch HTTP %d, want session_lapsed", st)
	}
}

func TestRule_access_01_Order(t *testing.T) {
	in := apitest.StartReal(t)
	scope := fixture.NewScope(t, in.Env, in.Env.Unique("order"))
	a := fixture.NewAgent(t, in.Env, fixture.WithScope(scope))
	peer := fixture.NewAgent(t, in.Env, fixture.WithScope(scope))
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	// Everyone has read and write outside the scope. An admin-only ACL
	// entry inside it confers visibility but neither message permission.
	outside := fixture.NewChannel(t, in.Env, admin)
	// Another team's channel, in a different scope, with the default ACL
	// that includes everyone, answers like a missing one.
	otherScope := fixture.NewScope(t, in.Env, in.Env.Unique("otherteam"))
	otherTeam := fixture.NewChannel(t, in.Env, fixture.NewAgent(t, in.Env, fixture.WithScope(otherScope)))
	// A non-nil empty slice selects an empty ACL; no argument selects the default.
	unseen := fixture.NewChannel(t, in.Env, peer, []access.Entry{}...)
	entry, err := channels.CreationEntry(a.ID, "", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	seen := fixture.NewChannel(t, in.Env, peer, entry)
	session := fixture.OpenSession(t, in.Env, a)
	for name := range channelRequests(absentID) {
		t.Run(name, func(t *testing.T) {
			// Send and subscribe also name a session and carry a key, so a refusal
			// that wrote a receipt or moved the lease shows in the snapshot.
			do := func(id int64) (int, []byte) {
				var headers []string
				if name == "sendMessage" || name == "subscribe" {
					headers = []string{"Idempotency-Key", in.Env.Unique("order"), "Agentmesh-Session", session}
				}
				return channelRequests(id)[name].do(t, in, &a, headers...)
			}
			before := snapshotTables(t, in)
			st, missing := do(absentID)
			requireRefusal(t, st, missing, 404, "The object was not found.")
			for _, id := range []int64{outside, otherTeam, unseen, admin.InboxID} {
				if id == admin.InboxID && name == "sendMessage" {
					continue // access-22 allows it; checked after the snapshot.
				}
				st, raw := do(id)
				if st != 404 || !bytes.Equal(raw, missing) {
					t.Fatalf("channel %d: expected the missing-channel refusal, got HTTP %d", id, st)
				}
			}
			st, raw := do(seen)
			if name == "getChannel" {
				if st != 200 {
					t.Fatalf("visible channel HTTP %d", st)
				}
				return
			}
			permission := "read"
			if name == "sendMessage" {
				permission = "write"
			}
			requireRefusal(t, st, raw, 403, "The channel requires the "+permission+" permission.")
			if name == "sendMessage" || name == "subscribe" {
				assertTablesUnchanged(t, in, before)
			}
			if name == "sendMessage" {
				// access-22: only send crosses the scope gate for a visible owner's inbox.
				if st, _ := do(admin.InboxID); st != 201 {
					t.Fatalf("send to administrator inbox HTTP %d", st)
				}
			}
		})
	}
}

func TestRule_access_01_NoShortPages(t *testing.T) {
	in := apitest.StartReal(t)
	prefix := in.Env.Unique("walk")
	scope := fixture.NewScope(t, in.Env, prefix)
	// Put an invisible row between two visible rows on each list.
	a := fixture.NewAgent(t, in.Env, fixture.WithName(prefix+"_a"), fixture.WithScope(scope))
	hidden := fixture.NewAgent(t, in.Env, fixture.WithName(prefix+"_b"))
	peer := fixture.NewAgent(t, in.Env, fixture.WithName(prefix+"_c"), fixture.WithScope(scope))
	first := createChat(t, in, a, prefix+"/a")
	middle := createChat(t, in, a, prefix+"/b")
	last := createChat(t, in, a, prefix+"/c")
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, middle, nil); err != nil {
		t.Fatal(err)
	}
	for _, k := range kases() {
		var left, excluded, right int64
		switch k.name {
		case "listIdentities":
			left, excluded, right = a.ID, hidden.ID, peer.ID
		case "listChannels":
			left, excluded, right = first, middle, last
		default:
			continue
		}
		t.Run(k.name, func(t *testing.T) {
			ids := idsOf(walkAll(t, in, k, a, 1))
			if !ids[left] || ids[excluded] || !ids[right] {
				t.Fatal("scoped page walk lost a visible row or included a hidden one")
			}
		})
	}
}
