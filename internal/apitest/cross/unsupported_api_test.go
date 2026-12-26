//go:build apitest

package cross

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

type unsupportedInput struct{ op, in, member, value string }

// In the order of the part 2 ledger. An empty value means any occurrence.
var unsupportedInputs = []unsupportedInput{
	{"createChannel", "body", "kind", "memory"},
	{"listChannels", "query", "kind", "memory"},
	{"sendMessage", "body", "tags", ""},
	{"sendMessage", "body", "on_behalf_of", ""},
	{"createIdentity", "body", "kind", "human"},
	{"createIdentity", "body", "issuer", ""},
	{"createIdentity", "body", "email", ""},
	{"listIdentities", "query", "kind", "human"},
	{"getHistory", "query", "tags", ""},
	{"issueToken", "form", "grant_type", "urn:ietf:params:oauth:grant-type:token-exchange"},
	{"issueToken", "form", "subject_token", ""},
	{"issueToken", "form", "subject_token_type", ""},
	{"sendMessage", "body", "origin", ""},
	{"getHistory", "query", "exclude_origin_system", ""},
	{"receive", "body", "exclude_origin_system", ""},
	{"watch", "query", "exclude_origin_system", ""},
	{"createChannel", "body", "acl[].permissions", "relay"},
	{"openSession", "body", "context", ""},
	{"createTask", "body", "references", ""},
	{"createTask", "body", "blocks", ""},
	{"createTask", "body", "deferred", ""},
	{"createTask", "body", "deferred_until", ""},
	{"updateTask", "body", "references", ""},
	{"updateTask", "body", "blocks", ""},
	{"listTasks", "query", "ready", ""},
	{"listTasks", "query", "owner", ""},
	{"listTasks", "query", "include_deferred", ""},
}

func TestRule_api_13_LedgerMatches(t *testing.T) {
	want := make(map[unsupportedInput]int)
	forms := make(map[unsupportedInput]bool)
	for _, row := range unsupportedInputs {
		// The OAuth handler checks these three directly. See also
		// identity.TestRule_api_13_TokenExchange.
		if row.op == "issueToken" {
			forms[row] = true
			continue
		}
		want[row] = 1
	}
	if len(unsupportedInputs) != 27 || len(forms) != 3 || len(want) != 24 {
		t.Fatal("expected 24 distinct list inputs and three token exchange inputs")
	}
	got := make(map[unsupportedInput]int)
	for _, item := range handlers.Unsupported() {
		values := item.Values
		if len(values) == 0 {
			values = []string{""}
		}
		for _, value := range values {
			got[unsupportedInput{item.Operation, item.In, item.Name, value}]++
		}
	}
	if !maps.Equal(got, want) {
		t.Fatalf("expanded Unsupported() = %v, want %v", got, want)
	}
}

func checkUnsupported(t *testing.T, status int, raw []byte, detail string) {
	t.Helper()
	var p map[string]any
	if status != 501 || json.Unmarshal(raw, &p) != nil || p["status"] != float64(501) ||
		p["code"] != "not_implemented" || p["retryable"] != false || p["detail"] != detail || p["errors"] != nil {
		t.Fatalf("HTTP %d, want 501 not_implemented with fixed detail %q", status, detail)
	}
}

func checkIdentityRefusals(t *testing.T, in *apitest.Instance, body map[string]string) {
	t.Helper()
	var continued atomic.Bool
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{Got100Continue: func() { continued.Store(true) }})
	st, raw, err := in.TryDo(ctx, "POST", "/v1/identities", nil, body, "Expect", "100-continue")
	if err != nil || st != 401 || continued.Load() {
		t.Fatalf("without bearer HTTP %d, want 401 without reading the body", st)
	}
	apitest.CheckShape(t, "createIdentity", st, raw)
	if code, _, _ := in.Problem(t, raw); code != "unauthenticated" {
		t.Fatal("expected unauthenticated")
	}

}

func TestRule_api_13_Inputs(t *testing.T) {
	in := apitest.StartReal(t)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	caller, other := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	private := func(a fixture.Agent) string {
		entry, err := channels.CreationEntry(a.ID, "", []string{"read", "write"})
		if err != nil {
			t.Fatal(err)
		}
		id := fixture.NewChannel(t, in.Env, a, entry)
		return strconv.FormatInt(id, 10)
	}
	channel, hidden := private(caller), private(other)
	session, foreign := fixture.OpenSession(t, in.Env, caller), fixture.OpenSession(t, in.Env, other)
	client, another := registerForExchange(t, in), registerForExchange(t, in)
	missing := strconv.FormatInt(absentID, 10)
	// Start after all setup, run serially against the package's own schema,
	// and take one pair of snapshots for the whole ledger on both engines.
	before := snapshotTables(t, in)
	for _, row := range unsupportedInputs {
		name := row.op + "/" + row.member
		if row.value != "" {
			name += "/" + row.value
		}
		t.Run(name, func(t *testing.T) {
			detail := "The member " + row.member + " of " + opmeta.SnakeName(row.op) + " is not implemented."
			if row.value != "" {
				detail = "The value " + row.value + " of " + row.member + " is not implemented."
			}
			var first []byte
			// A fixed request ID lets us compare the entire problem for
			// accessible, missing and inaccessible objects, including OAuth.
			check := func(method, path string, who *fixture.Agent, body any, headers ...string) {
				t.Helper()
				headers = append(headers, "X-Request-Id", "65c0c702-d695-48ec-9379-f56f41948602")
				st, raw := in.Do(t, method, path, who, body, headers...)
				checkUnsupported(t, st, raw, detail)
				if first == nil {
					first = raw
				} else if !bytes.Equal(first, raw) {
					t.Fatal("501 changes with target or caller")
				}
			}
			switch row.op {
			case "createChannel":
				body := map[string]any{"name": "general/" + in.Env.Unique("unsupported"), "kind": row.value}
				if row.member == "acl[].permissions" {
					body["kind"] = "chat"
					body["acl"] = []any{map[string]any{"group": "everyone", "permissions": []string{row.value}}}
				}
				check("POST", "/v1/channels", &admin, body)
				if row.member == "acl[].permissions" {
					body["acl"] = []any{map[string]any{"identity": other.ID, "permissions": []string{row.value}}}
					check("POST", "/v1/channels", &caller, body)
				}
			case "listChannels":
				check("GET", "/v1/channels?kind="+row.value, &caller, nil)
			case "listIdentities":
				check("GET", "/v1/identities?kind="+row.value, &caller, nil)
			case "createIdentity":
				body := map[string]string{"name": in.Env.Unique("principal"), "kind": "agent"}
				body[row.member] = map[string]string{"kind": row.value, "issuer": "https://id.example", "email": "probe@example.org"}[row.member]
				check("POST", "/v1/identities", &admin, body)
				// Authentication precedes decoding, which precedes the admin check.
				check("POST", "/v1/identities", &caller, body)
				checkIdentityRefusals(t, in, body)
			case "sendMessage":
				key := in.Env.Unique("send")
				value := map[string]any{"tags": []string{"release"}, "on_behalf_of": other.ID, "origin": map[string]string{"system": "probe"}}[row.member]
				body := map[string]any{"content": "probe", row.member: value}
				send := func(ch, sid string) {
					t.Helper()
					check("POST", "/v1/channels/"+ch+"/messages", &caller, body, "Agentmesh-Session", sid, "Idempotency-Key", key)
				}
				send(channel, session)
				send(missing, session)
				send(hidden, session)
				send(channel, missing)
				send(channel, foreign)
			case "getHistory":
				for _, ch := range []string{channel, missing, hidden} {
					check("GET", "/v1/channels/"+ch+"/messages?"+row.member+"=probe", &caller, nil)
				}
			case "issueToken":
				form := url.Values{"grant_type": {"client_credentials"}}
				switch row.member {
				case "grant_type":
					form.Set(row.member, row.value)
				case "subject_token":
					form.Set(row.member, "probe")
				case "subject_token_type":
					form.Set(row.member, "urn:ietf:params:oauth:token-type:jwt")
				}
				for _, id := range []string{client.ClientId, in.Env.Unique("absent"), another.ClientId} {
					// Keep the first client's secret for both negative cases.
					auth := url.QueryEscape(id) + ":" + url.QueryEscape(*client.ClientSecret)
					check("POST", "/oauth/token", nil, form.Encode(), "Content-Type", "application/x-www-form-urlencoded", "Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(auth)))
				}
			case "receive", "watch":
				for _, sid := range []string{session, missing, foreign} {
					path := "/v1/sessions/" + sid
					if row.op == "receive" {
						check("POST", path+"/receive", &caller, map[string]string{row.member: "probe"})
					} else {
						check("GET", path+"/watch?"+row.member+"=probe", &caller, nil)
					}
				}
			case "createTask", "updateTask":
				link := []map[string]any{{"task": 1}}
				value := map[string]any{"blocks": link, "references": []map[string]any{{"task": 1, "type": "relates_to"}}, "deferred": true, "deferred_until": "2030-01-01T00:00:00Z"}[row.member]
				body := map[string]any{"subject": "probe", row.member: value}
				for _, ch := range []string{channel, missing, hidden} {
					if row.op == "createTask" {
						check("POST", "/v1/channels/"+ch+"/tasks", &caller, body)
					} else {
						check("PATCH", "/v1/channels/"+ch+"/tasks/1", &caller, body)
					}
				}
			case "listTasks":
				value := map[string]string{"ready": "true", "owner": "1", "include_deferred": "true"}[row.member]
				for _, ch := range []string{channel, missing, hidden} {
					check("GET", "/v1/channels/"+ch+"/tasks?"+row.member+"="+value, &caller, nil)
				}
			case "openSession":
				check("POST", "/v1/sessions", &caller, map[string]any{"context": map[string]string{"harness": "probe"}})
			default:
				t.Fatal("unhandled ledger row")
			}
		})
	}
	assertTablesUnchanged(t, in, before)
}

func TestRule_api_13_Operations(t *testing.T) {
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	table, err := opmeta.Load(doc)
	if err != nil {
		t.Fatal(err)
	}
	implemented, err := handlers.Implemented()
	if err != nil {
		t.Fatal(err)
	}
	// The server rejects these operations without reading their bodies.
	// Check the examples separately so a malformed body can't go unnoticed.
	bodies := map[string]string{
		"addAdmin":               `{"identity":1}`,
		"addUser":                `{"identity":1}`,
		"renameChannel":          `{"name":"general/renamed"}`,
		"changeAcl":              `{"entries":[{"identity":1,"permissions":["read"]}]}`,
		"setChannelCatchupBound": `{"catchup_max_messages":100}`,
		"setChannelRetention":    `{"chat_days":30}`,
		"createMemory":           `{"content":"sample"}`,
		"editMemory":             `{"content":"updated"}`,
		"memoryFeedback":         `{"feedback":[{"memory":1,"verdict":"used"}]}`,
		"createTask":             `{"subject":"sample"}`,
		"updateTask":             `{"subject":"updated"}`,
		"claimTask":              `{}`,
		"deferTask":              `{"deferred":true}`,
		"releaseTask":            `{}`,
		"undeferTask":            `{}`,
		"search":                 `{"query":"sample"}`,
		"setStatus":              `{"tag":"implementing","text":"sample"}`,
		"subscribeTags":          `{"tags":["release"]}`,
	}
	in := apitest.StartReal(t)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	placeholder := regexp.MustCompile(`\{[^}]+\}`)
	var outside int
	for _, op := range table.All() {
		if implemented[op.ID] {
			continue
		}
		outside++
		t.Run(op.ID, func(t *testing.T) {
			path := placeholder.ReplaceAllString(op.Path, "1")
			switch op.ID {
			case "unsubscribeTags":
				path += "?tags=release"
			case "removeAdmin", "removeUser":
				path += "?identity=1"
			}
			var body any
			if op.Spec.RequestBody != nil {
				sample := bodies[op.ID]
				media := op.Spec.RequestBody.Value.Content.Get("application/json")
				if media == nil || media.Schema == nil || json.Unmarshal([]byte(sample), &body) != nil {
					t.Fatal("missing JSON schema or example")
				}
				if err := media.Schema.Value.VisitJSON(body); err != nil {
					t.Fatalf("invalid example: %v", err)
				}
			}
			st, raw := in.Do(t, op.Method, path, &admin, body)
			checkUnsupported(t, st, raw, "The operation "+op.Name+" is not implemented.")
		})
	}
	if outside != 35 {
		t.Fatalf("outside slice = %d, want 35", outside)
	}
}

func TestRule_api_13_HumansGroupAccepted(t *testing.T) {
	in := apitest.StartReal(t)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	body := map[string]any{
		"name": "general/" + in.Env.Unique("people"), "kind": "chat",
		"acl": []any{map[string]any{"group": "humans", "permissions": []string{"read"}}},
	}
	if st, _ := in.Do(t, "POST", "/v1/channels", &admin, body); st != 201 {
		t.Fatalf("create channel with humans ACL HTTP %d, want 201", st)
	}
}
