//go:build apitest

package cross

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"testing"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

func TestRule_api_02_MessageIdentifiers(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	id := fixture.NewChannel(t, in.Env, a)
	requests := channelRequests(id)
	st, raw := requests["sendMessage"].do(t, in, &a)
	var sent api.SendResult
	if st != 201 || json.Unmarshal(raw, &sent) != nil || sent.Seq <= 0 {
		t.Fatalf("send HTTP %d, want a positive seq", st)
	}
	st, body := requests["getHistory"].do(t, in, &a)
	var page api.HistoryPage
	if st != 200 || json.Unmarshal(body, &page) != nil || len(page.Items) != 1 {
		t.Fatalf("history HTTP %d, want one message", st)
	}
	m := page.Items[0]
	if m.Channel != id || m.Sender != a.ID || m.Seq != sent.Seq || m.ThreadRoot != m.Seq {
		t.Fatal("wrong channel, sender or sequence")
	}
}

func TestRule_api_03_Times(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	id := fixture.NewChannel(t, in.Env, a)
	st, body := channelRequests(id)["getChannel"].do(t, in, &a)
	var c struct {
		CreatedAt string `json:"created_at"`
	}
	if st != 200 || json.Unmarshal(body, &c) != nil || c.CreatedAt == "" {
		t.Fatalf("channel HTTP %d, want created_at", st)
	}
	ch, err := channels.NewStore(in.Env.DB).Get(t.Context(), in.Env.DB.SQL(), id)
	if err != nil || c.CreatedAt != ch.CreatedAt.UTC().Format(api.TimeLayout) {
		t.Fatal("channel creation time differs from the stored UTC millisecond")
	}
}

func shapeStatus(id string) int {
	switch id {
	case "registerClient", "createIdentity", "createEnrollmentToken", "createChannel", "createScope", "sendMessage", "openSession", "createTask", "createMemory":
		return 201
	case "unsubscribe", "closeSession", "deleteTask", "deleteMemory", "changeAcl", "deleteChannel", "redactMessage":
		return 204
	default:
		return 200
	}
}

// One sweep exercises all three response rules through Do. Extra fixture
// requests never count toward coverage of an operation.
func TestRule_api_04_Responses(t *testing.T) {
	in := apitest.StartReal(t)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	implemented, err := handlers.Implemented()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	check := func(id string, r accessRequest, a *fixture.Agent, headers ...string) {
		t.Helper()
		if seen[id] || apitest.OperationID(r.method, r.path) != id {
			t.Fatalf("duplicate or misrouted case for %s", id)
		}
		seen[id] = true
		t.Run(id, func(t *testing.T) {
			if !implemented[id] {
				t.Fatal("unexpected unimplemented operation")
			}
			st, raw := in.Do(t, r.method, r.path, a, r.body, headers...)
			if st != shapeStatus(id) {
				t.Fatalf("HTTP %d, want %d", st, shapeStatus(id))
			}
			empty := st == 204 || id == "getLiveness" || id == "revokeToken"
			if (len(raw) == 0) != empty {
				t.Fatal("unexpected body presence")
			}
			switch id {
			case "createChannel":
				// acl: [] is a request. The response identifies the created channel.
				var receipt api.ChannelReceipt
				if json.Unmarshal(raw, &receipt) != nil || receipt.Id <= 0 {
					t.Fatal("missing channel id")
				}
				ch, acl, _, err := channels.NewStore(in.Env.DB).Load(t.Context(), in.Env.DB.SQL(), admin.ID, receipt.Id)
				if err != nil || ch.View.ID() != receipt.Id || len(acl) != 0 {
					t.Fatal("expected a live channel with no ACL entries")
				}
			case "getHistory":
				var obj map[string]json.RawMessage
				var entries []json.RawMessage
				if json.Unmarshal(raw, &obj) != nil || json.Unmarshal(obj["items"], &entries) != nil || entries == nil || len(entries) != 0 {
					t.Fatal("want an empty items array")
				}
			}
		})
	}
	person := fixture.NewAgent(t, in.Env, fixture.WithHuman())
	for id, r := range sweepWrites(t, in, admin, person) {
		caller := &admin
		if needsHuman(id) {
			caller = &person
		}
		check(id, r, caller)
	}
	for id, path := range map[string]string{
		"getLiveness": "/livez", "getAuthorizationServerMetadata": "/.well-known/oauth-authorization-server", "getInfo": "/v1/info",
	} {
		check(id, accessRequest{"GET", path, nil}, nil)
	}
	for id, path := range map[string]string{
		"whoami": "/v1/whoami", "listIdentities": "/v1/identities", "listEnrollmentTokens": "/v1/enrollment-tokens", "listChannels": "/v1/channels", "listScopes": "/v1/scopes",
	} {
		check(id, accessRequest{"GET", path, nil}, &admin)
	}
	reads := fixture.NewTaskList(t, in.Env, admin)
	var made api.RevisionReceipt
	if st := in.JSON(t, "POST", taskRequests(reads, 0)["createTask"].path, &admin, map[string]string{"subject": "read"}, &made); st != 201 {
		t.Fatalf("task setup HTTP %d", st)
	}
	for _, id := range []string{"getTask", "listTasks", "listTaskComments", "getTaskHistory"} {
		check(id, taskRequests(reads, made.Id)[id], &admin)
	}
	notes := fixture.NewMemoryChannel(t, in.Env, admin)
	memory := newMemory(t, in, admin, notes)
	for _, id := range []string{"getMemory", "getMemoryHistory"} {
		check(id, memoryRequests(notes, memory)[id], &admin)
	}
	empty := channelRequests(fixture.NewChannel(t, in.Env, admin))
	check("getAcl", managementRequests(fixture.NewChannel(t, in.Env, admin))["getAcl"], &admin)
	check("getChannel", empty["getChannel"], &admin)
	check("getHistory", empty["getHistory"], &admin)
	check("search", accessRequest{"POST", "/v1/search", map[string]string{"query": "sweep"}}, &admin)
	idle := fixture.NewAgent(t, in.Env)
	check("openSession", accessRequest{"POST", "/v1/sessions", "{}"}, &idle)
	session := sessionRequests(fixture.OpenSession(t, in.Env, idle))
	for _, id := range []string{"touchSession", "receive", "watch", "closeSession"} {
		check(id, session[id], &idle)
	}
	check("registerClient", accessRequest{"POST", "/oauth/register", map[string]string{"client_name": in.Env.Unique("shape")}}, nil)
	client := registerForExchange(t, in)
	const form = "application/x-www-form-urlencoded"
	creds := url.QueryEscape(client.ClientId) + ":" + url.QueryEscape(*client.ClientSecret)
	check("issueToken", accessRequest{"POST", "/oauth/token", "grant_type=client_credentials"}, nil, "Content-Type", form, "Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(creds)))
	check("updateClient", accessRequest{"PUT", "/oauth/register/" + client.ClientId, map[string]string{"client_id": client.ClientId}}, nil, "Authorization", "Bearer "+client.RegistrationAccessToken)
	check("revokeToken", accessRequest{"POST", "/oauth/revoke", "token=" + url.QueryEscape(idle.Token)}, nil, "Content-Type", form)
	for id := range implemented {
		if !seen[id] {
			t.Errorf("missing response for %s", id)
		}
	}
}
