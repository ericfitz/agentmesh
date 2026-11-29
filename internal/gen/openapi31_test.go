package gen_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	nethttpmiddleware "github.com/oapi-codegen/nethttp-middleware"

	"github.com/ericfitz/agentmesh/internal/gen"
	"github.com/ericfitz/agentmesh/internal/gen/spec"
)

func loadDoc(t *testing.T) *openapi3.T {
	t.Helper()
	doc, err := spec.GetSpec()
	if err != nil {
		t.Fatalf("GetSpec: %v", err)
	}
	return doc
}

func TestDocumentIs31AndValidates(t *testing.T) {
	doc := loadDoc(t)
	if doc.OpenAPI != "3.1.0" {
		t.Fatalf("openapi = %q, want 3.1.0", doc.OpenAPI)
	}
	if err := doc.Validate(context.Background()); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	schemes := doc.Components.SecuritySchemes
	if len(schemes) != 1 {
		t.Fatalf("security schemes: %d, want 1", len(schemes))
	}
	if b := schemes["bearerAuth"]; b == nil || b.Value.Type != "http" || b.Value.Scheme != "bearer" {
		t.Fatalf("bearerAuth: %+v", b)
	}
	if len(doc.Security) != 1 {
		t.Fatalf("global security: %v", doc.Security)
	}
	names := map[string]bool{}
	for _, r := range doc.Security {
		for n := range r {
			names[n] = true
		}
	}
	if !names["bearerAuth"] || len(names) != 1 {
		t.Fatalf("global security names: %v", names)
	}
	for _, p := range []string{"/.well-known/agentmesh", "/.well-known/oauth-authorization-server", "/.well-known/openid-configuration", "/v1/discover"} {
		op := doc.Paths.Value(p).Get
		if op.Security == nil || len(*op.Security) != 0 {
			t.Fatalf("%s: security = %v, want an empty list", p, op.Security)
		}
	}
	code := doc.Components.Schemas["Problem"].Value.Properties["code"].Value
	want := []string{"validation", "not_found", "conflict", "forbidden", "not_registered", "rate_limited", "replaced", "session_lapsed", "session_closed", "unavailable", "internal", "unauthenticated", "inspection_rejected", "payload_too_large"}
	if len(code.Enum) != len(want) {
		t.Fatalf("Problem.code enum: %v", code.Enum)
	}
	for i, w := range want {
		if code.Enum[i] != w {
			t.Fatalf("Problem.code enum[%d] = %v, want %s", i, code.Enum[i], w)
		}
	}
}

// lowerFirst undoes oapi-codegen v2.8.0 capitalizing each operationId in the
// embedded document (it names Go methods from them); the YAML keeps them as
// written, and nothing that reads the embedded document may match on case.
func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

func TestOperationTable(t *testing.T) {
	want := map[string]string{
		"wellKnown":                   "GET /.well-known/agentmesh",
		"openidConfiguration":         "GET /.well-known/openid-configuration",
		"discover":                    "GET /v1/discover",
		"openSession":                 "POST /v1/sessions",
		"closeSession":                "DELETE /v1/sessions/{session}",
		"receive":                     "POST /v1/sessions/{session}/receive",
		"watch":                       "GET /v1/sessions/{session}/watch",
		"peek":                        "GET /v1/sessions/{session}/peek",
		"listIdentities":              "GET /v1/identities",
		"listChannels":                "GET /v1/channels",
		"createChannel":               "POST /v1/channels",
		"deleteChannel":               "DELETE /v1/channels/{channel}",
		"renameChannel":               "PATCH /v1/channels/{channel}",
		"getACL":                      "GET /v1/channels/{channel}/acl",
		"setACL":                      "PUT /v1/channels/{channel}/acl",
		"subscribe":                   "PUT /v1/channels/{channel}/subscription",
		"unsubscribe":                 "DELETE /v1/channels/{channel}/subscription",
		"listTagSubscriptions":        "GET /v1/tag-subscriptions",
		"subscribeTags":               "POST /v1/tag-subscriptions",
		"unsubscribeTags":             "DELETE /v1/tag-subscriptions",
		"sendMessage":                 "POST /v1/channels/{channel}/messages",
		"history":                     "GET /v1/channels/{channel}/messages",
		"search":                      "GET /v1/search",
		"getMemory":                   "GET /v1/memories/{id}",
		"editMemory":                  "POST /v1/memories/{id}/revisions",
		"listMemoryRevisions":         "GET /v1/memories/{id}/revisions",
		"deleteMemory":                "DELETE /v1/memories/{id}",
		"createTask":                  "POST /v1/channels/{channel}/tasks",
		"listTasks":                   "GET /v1/channels/{channel}/tasks",
		"getTask":                     "GET /v1/tasks/{id}",
		"updateTask":                  "PATCH /v1/tasks/{id}",
		"claimTask":                   "POST /v1/tasks/{id}/claim",
		"releaseTask":                 "POST /v1/tasks/{id}/release",
		"adminStatus":                 "GET /v1/admin/status",
		"adminUsage":                  "GET /v1/admin/usage",
		"token":                       "POST /v1/auth/token",
		"jwks":                        "GET /v1/auth/jwks",
		"register":                    "POST /v1/auth/register",
		"adminReset":                  "POST /v1/admin/reset",
		"resetCredential":             "POST /v1/admin/identities/{identity}/reset-credential",
		"createIdentityByEmail":       "POST /v1/admin/identities/by-email",
		"createAgentIdentity":         "POST /v1/admin/identities",
		"createScope":                 "POST /v1/admin/scopes",
		"listScopes":                  "GET /v1/admin/scopes",
		"getScope":                    "GET /v1/admin/scopes/{scope}",
		"doneScope":                   "POST /v1/admin/scopes/{scope}/done",
		"createBridge":                "POST /v1/admin/bridges",
		"listBridges":                 "GET /v1/admin/bridges",
		"getBridge":                   "GET /v1/admin/bridges/{channel}",
		"removeBridge":                "DELETE /v1/admin/bridges/{channel}",
		"listSigningKeys":             "GET /v1/admin/signing-keys",
		"rotateSigningKey":            "POST /v1/admin/signing-keys/rotate",
		"authorizationServerMetadata": "GET /.well-known/oauth-authorization-server",
		"health":                      "GET /v1/health",
		"setAgentStatus":              "POST /v1/sessions/{session}/status",
		"listAgentStatuses":           "GET /v1/agent-statuses",
		"agentStatusHistory":          "GET /v1/identities/{identity}/statuses",
	}
	doc := loadDoc(t)
	got := map[string]string{}
	open, protected := 0, 0
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			id := lowerFirst(op.OperationID)
			if _, dup := got[id]; dup {
				t.Fatalf("duplicate operationId %s", id)
			}
			got[id] = method + " " + path
			if op.Security != nil && len(*op.Security) == 0 {
				open++
			} else if op.Security == nil {
				protected++
			} else if id == "health" && healthSecurityIsOptionalBearer(*op.Security) {
				// Eric's ruling (ADR 0010 decision 12): health counts as an open
				// operation; its bearer is optional, and an invalid one is a 401.
				open++
			} else {
				t.Fatalf("%s: unexpected own security %v", op.OperationID, *op.Security)
			}
		}
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: got %q, want %q", id, got[id], w)
		}
	}
	for id := range got {
		if _, ok := want[id]; !ok {
			t.Errorf("unexpected operation %s", id)
		}
	}
	if open != 8 || protected != 49 {
		t.Fatalf("security: %d open, %d protected; want 8 and 49", open, protected)
	}
}

// healthSecurityIsOptionalBearer reports whether sec is exactly
// [{}, {bearerAuth: []}]: the one security shape, besides `[]` and none, an
// operation may declare. It pins health's special case.
func healthSecurityIsOptionalBearer(sec openapi3.SecurityRequirements) bool {
	if len(sec) != 2 || len(sec[0]) != 0 || len(sec[1]) != 1 {
		return false
	}
	scopes, ok := sec[1]["bearerAuth"]
	return ok && len(scopes) == 0
}

// stub implements only the operations the re-test calls; the nil embedded
// interface makes any other call panic, and none is made.
type stub struct {
	gen.StrictServerInterface
	mu        sync.Mutex
	channel   string
	patterns  []string
	key       *string
	body      *gen.SendMessageJSONRequestBody
	called    int
	assertion string
}

func (s *stub) Token(_ context.Context, r gen.TokenRequestObject) (gen.TokenResponseObject, error) {
	s.mu.Lock()
	s.called++
	if r.Body.ClientAssertion != nil {
		s.assertion = *r.Body.ClientAssertion
	}
	s.mu.Unlock()
	return gen.Token200JSONResponse{AccessToken: "t", TokenType: "Bearer", ExpiresIn: 3600}, nil
}

func (s *stub) Register(_ context.Context, _ gen.RegisterRequestObject) (gen.RegisterResponseObject, error) {
	s.mu.Lock()
	s.called++
	s.mu.Unlock()
	return gen.Register201JSONResponse{Identity: "pat", Kid: "k", Algorithm: gen.EdDSA, Created: true}, nil
}

func (s *stub) AdminReset(_ context.Context, _ gen.AdminResetRequestObject) (gen.AdminResetResponseObject, error) {
	s.mu.Lock()
	s.called++
	s.mu.Unlock()
	return gen.AdminReset204Response{}, nil
}

func (s *stub) WellKnown(_ context.Context, _ gen.WellKnownRequestObject) (gen.WellKnownResponseObject, error) {
	s.mu.Lock()
	s.called++
	s.mu.Unlock()
	return gen.WellKnown200JSONResponse{Discover: "/v1/discover"}, nil
}

func (s *stub) Discover(_ context.Context, _ gen.DiscoverRequestObject) (gen.DiscoverResponseObject, error) {
	s.mu.Lock()
	s.called++
	s.mu.Unlock()
	return gen.Discover200JSONResponse{ApiVersions: []string{"v1"}, ServerVersion: "x", Capabilities: []string{}, AuthMethods: []gen.AuthMethod{}, Issuers: []string{}}, nil
}

func (s *stub) SendMessage(_ context.Context, r gen.SendMessageRequestObject) (gen.SendMessageResponseObject, error) {
	s.mu.Lock()
	s.called++
	s.channel, s.key, s.body = r.Channel, r.Params.IdempotencyKey, r.Body
	s.mu.Unlock()
	return gen.SendMessage201JSONResponse{Seq: 7}, nil
}

func (s *stub) History(_ context.Context, _ gen.HistoryRequestObject) (gen.HistoryResponseObject, error) {
	s.mu.Lock()
	s.called++
	s.mu.Unlock()
	return gen.History200JSONResponse{}, nil
}

func (s *stub) Subscribe(_ context.Context, r gen.SubscribeRequestObject) (gen.SubscribeResponseObject, error) {
	s.mu.Lock()
	s.called++
	s.channel = r.Channel
	s.mu.Unlock()
	return gen.Subscribe204Response{}, nil
}

func (s *stub) UnsubscribeTags(_ context.Context, r gen.UnsubscribeTagsRequestObject) (gen.UnsubscribeTagsResponseObject, error) {
	s.mu.Lock()
	s.called++
	s.patterns = r.Params.Pattern
	s.mu.Unlock()
	return gen.UnsubscribeTags204Response{}, nil
}

// validated builds the generated strict handler behind the kin-openapi
// request validator over the real document, with a bearer check that accepts
// only "Authorization: Bearer ok".
func validated(t *testing.T, s *stub) http.Handler {
	t.Helper()
	doc := loadDoc(t)
	doc.Servers = nil
	mux := http.NewServeMux()
	gen.HandlerFromMux(gen.NewStrictHandler(s, nil), mux)
	mw := nethttpmiddleware.OapiRequestValidatorWithOptions(doc, &nethttpmiddleware.Options{
		Options: openapi3filter.Options{
			AuthenticationFunc: func(_ context.Context, in *openapi3filter.AuthenticationInput) error {
				if in.RequestValidationInput.Request.Header.Get("Authorization") == "Bearer ok" {
					return nil
				}
				return openapi3filter.ErrAuthenticationServiceMissing
			},
		},
		ErrorHandlerWithOpts: func(_ context.Context, err error, w http.ResponseWriter, _ *http.Request, opts nethttpmiddleware.ErrorHandlerOpts) {
			http.Error(w, err.Error(), opts.StatusCode)
		},
	})
	return mw(mux)
}

func do(t *testing.T, h http.Handler, method, target, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, rd)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

var tok = map[string]string{"Authorization": "Bearer ok"}

func TestValidatorOnRealDocument(t *testing.T) {
	s := &stub{}
	h := validated(t, s)

	if rec := do(t, h, "GET", "/v1/channels/dev/messages?count=abc", "", tok); rec.Code != 400 || s.called != 0 {
		t.Fatalf("count=abc: status %d called %d: %s", rec.Code, s.called, rec.Body)
	}

	rec := do(t, h, "POST", "/v1/channels/dev/messages", `{"content":"hi"}`, map[string]string{"Authorization": "Bearer ok", "Idempotency-Key": "k1"})
	if rec.Code != 201 || s.channel != "dev" || s.body == nil || s.body.Content != "hi" || s.key == nil || *s.key != "k1" {
		t.Fatalf("send with key: status %d channel %q body %+v key %v: %s", rec.Code, s.channel, s.body, s.key, rec.Body)
	}
	rec = do(t, h, "POST", "/v1/channels/dev/messages", `{"content":"hi"}`, tok)
	if rec.Code != 201 || s.key != nil {
		t.Fatalf("send without key: status %d key %v", rec.Code, s.key)
	}

	before := s.called
	if rec := do(t, h, "POST", "/v1/channels/dev/messages", `{"content":"hi"}`, nil); rec.Code != 401 || s.called != before {
		t.Fatalf("no token: status %d called %d: %s", rec.Code, s.called-before, rec.Body)
	}

	for _, p := range []string{"/v1/discover", "/.well-known/agentmesh"} {
		before = s.called
		if rec := do(t, h, "GET", p, "", nil); rec.Code != 200 || s.called != before+1 {
			t.Fatalf("%s without token: status %d: %s", p, rec.Code, rec.Body)
		}
	}

	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	const grant = "grant_type=client_credentials&client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer"
	if rec := do(t, h, "POST", "/v1/auth/token", grant+"&client_assertion=a.b.c", form); rec.Code != 200 || s.assertion != "a.b.c" {
		t.Fatalf("token: status %d assertion %q: %s", rec.Code, s.assertion, rec.Body)
	}
	// Only a missing grant_type is a schema failure now; an unsupported grant
	// or a missing assertion is the handler's to refuse (RFC 6749 section 5.2).
	before = s.called
	if rec := do(t, h, "POST", "/v1/auth/token", "client_assertion=a.b.c", form); rec.Code != 400 || s.called != before {
		t.Fatalf("token without grant_type: status %d called %d: %s", rec.Code, s.called-before, rec.Body)
	}
	for name, body := range map[string]string{
		"no assertion": "grant_type=client_credentials",
		"password":     "grant_type=password&client_assertion=a.b.c",
	} {
		before = s.called
		if rec := do(t, h, "POST", "/v1/auth/token", body, form); rec.Code != 200 || s.called != before+1 {
			t.Fatalf("token %s: status %d called %d: %s", name, rec.Code, s.called-before, rec.Body)
		}
	}
	before = s.called
	if rec := do(t, h, "POST", "/v1/auth/register", `{"identity":"pat"}`, nil); rec.Code != 400 || s.called != before {
		t.Fatalf("register without key: status %d: %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "POST", "/v1/admin/reset", "", nil); rec.Code != 401 || s.called != before {
		t.Fatalf("reset without token: status %d: %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "POST", "/v1/admin/reset?scope=all", "", tok); rec.Code != 400 || s.called != before {
		t.Fatalf("reset scope=all: status %d: %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "POST", "/v1/admin/reset?scope=everything", "", tok); rec.Code != 204 {
		t.Fatalf("reset scope=everything: status %d: %s", rec.Code, rec.Body)
	}

	rec = do(t, h, "PATCH", "/v1/sessions/x", `{}`, tok)
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "method not allowed") {
		t.Fatalf("wrong method: status %d: %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "GET", "/v1/nope", "", tok); rec.Code != 404 {
		t.Fatalf("unknown path: status %d: %s", rec.Code, rec.Body)
	}
}

type recorder struct{ paths []string }

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.paths = append(r.paths, req.URL.EscapedPath())
	return &http.Response{StatusCode: 204, Body: http.NoBody, Header: http.Header{}, Request: req}, nil
}

func TestPathParametersDecodeOnce(t *testing.T) {
	cases := []struct{ wire, name string }{
		{"odd%20name", "odd name"},
		{"100%25", "100%"},
		{"a%252Fb", "a%2Fb"},
		{"what%3F", "what?"},
		{"tag%231", "tag#1"},
		{"c++", "c++"},
		{"caf%C3%A9", "café"},
	}
	s := &stub{}
	h := validated(t, s)
	rt := &recorder{}
	c, err := gen.NewClientWithResponses("http://inproc", gen.WithHTTPClient(&http.Client{Transport: rt}))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		rec := do(t, h, "PUT", "/v1/channels/"+tc.wire+"/subscription", `{}`, tok)
		if rec.Code != 204 || s.channel != tc.name {
			t.Errorf("%s: status %d bound %q, want %q: %s", tc.wire, rec.Code, s.channel, tc.name, rec.Body)
		}
		if _, err := c.SubscribeWithResponse(context.Background(), tc.name, &gen.SubscribeParams{}, gen.SubscribeJSONRequestBody{}); err != nil {
			t.Fatal(err)
		}
		if got, want := rt.paths[len(rt.paths)-1], "/v1/channels/"+tc.wire+"/subscription"; got != want {
			t.Errorf("client path for %q = %q, want %q", tc.name, got, want)
		}
	}

	rec := do(t, h, "PUT", "/v1/channels/a%2Fb/subscription", `{}`, tok)
	if rec.Code != 204 || s.channel != "a/b" {
		t.Errorf("a%%2Fb: status %d bound %q: %s", rec.Code, s.channel, rec.Body)
	}
	rec = do(t, h, "PUT", "/v1/channels//subscription", `{}`, tok)
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "no matching operation was found") {
		t.Errorf("empty segment: status %d: %s", rec.Code, rec.Body)
	}

	rec = do(t, h, "DELETE", "/v1/tag-subscriptions?pattern=env%3A%2A&pattern=deploy", "", tok)
	if rec.Code != 204 || len(s.patterns) != 2 || s.patterns[0] != "env:*" || s.patterns[1] != "deploy" {
		t.Errorf("tag patterns: status %d bound %q: %s", rec.Code, s.patterns, rec.Body)
	}
	if _, err := c.UnsubscribeTagsWithResponse(context.Background(), &gen.UnsubscribeTagsParams{Pattern: []string{"env:*", "deploy"}}); err != nil {
		t.Fatal(err)
	}
	if got, want := rt.paths[len(rt.paths)-1], "/v1/tag-subscriptions"; got != want {
		t.Errorf("client tag path = %q, want %q", got, want)
	}
	if rec = do(t, h, "DELETE", "/v1/tag-subscriptions", "", tok); rec.Code != 400 {
		t.Errorf("no pattern: status %d, want 400: %s", rec.Code, rec.Body)
	}
}

func TestProblemRoundTripsAsJSON(t *testing.T) {
	var p gen.Problem
	in := `{"type":"urn:agentmesh:problem:replaced","title":"Conflict","status":409,"code":"replaced","retryable":false}`
	if err := json.Unmarshal([]byte(in), &p); err != nil {
		t.Fatal(err)
	}
	if p.Code != gen.ProblemCodeReplaced || p.Status != 409 {
		t.Fatalf("%+v", p)
	}
}

// Every JSON request body is a closed object, and so is every object nested
// in it (the convention recorded at the head of components.schemas): a schema
// reached from a request body through properties, items, additionalProperties
// or allOf/anyOf/oneOf that has object properties sets additionalProperties:
// false. A map (additionalProperties with a schema) is closed by its value
// type. The JWK is the one open object, because a key carries members per key
// type. TokenRequest (form-encoded) is not a JSON body.
func TestJSONRequestBodiesAreClosed(t *testing.T) {
	doc := loadDoc(t)
	open := map[*openapi3.Schema]bool{}
	for name, ref := range doc.Components.Schemas {
		if name == "JWK" || name == "RegisterJWK" {
			open[ref.Value] = true
		}
	}
	seen := map[*openapi3.Schema]bool{}
	var walk func(where string, sch *openapi3.Schema)
	walk = func(where string, sch *openapi3.Schema) {
		if sch == nil || seen[sch] {
			return
		}
		seen[sch] = true
		if sch.Type.Is("object") && !open[sch] && sch.AdditionalProperties.Schema == nil &&
			(sch.AdditionalProperties.Has == nil || *sch.AdditionalProperties.Has) {
			t.Errorf("%s: request schema is open (set additionalProperties: false)", where)
		}
		for n, p := range sch.Properties {
			walk(where+"."+n, p.Value)
		}
		if sch.Items != nil {
			walk(where+"[]", sch.Items.Value)
		}
		if sch.AdditionalProperties.Schema != nil {
			walk(where+"{}", sch.AdditionalProperties.Schema.Value)
		}
		for _, group := range []openapi3.SchemaRefs{sch.AllOf, sch.AnyOf, sch.OneOf} {
			for _, r := range group {
				walk(where, r.Value)
			}
		}
	}
	checked := 0
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			if op.RequestBody == nil {
				continue
			}
			mt := op.RequestBody.Value.Content.Get("application/json")
			if mt == nil {
				continue
			}
			checked++
			walk(method+" "+path, mt.Schema.Value)
		}
	}
	if checked < 15 {
		t.Fatalf("checked only %d request bodies", checked)
	}
}

// TestOperationShape is the Go check for "operationId, summary, security and
// responses" on every operation (issue #32): a non-empty operationId and
// summary, exactly one tag the top-level tags define, at least one 2xx
// response and only three-digit response keys (no "default"). Security is
// pinned by TestOperationTable; descriptions are the vacuum ruleset's job.
func TestOperationShape(t *testing.T) {
	doc := loadDoc(t)
	tagNames := map[string]bool{}
	for _, tag := range doc.Tags {
		tagNames[tag.Name] = true
	}
	statusKey := regexp.MustCompile(`^[1-5][0-9]{2}$`)
	var ids []string
	byID := map[string]*openapi3.Operation{}
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			id := op.OperationID
			if id == "" {
				t.Errorf("%s %s: operationId is empty", method, path)
				continue
			}
			ids = append(ids, id)
			byID[id] = op
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		op := byID[id]
		t.Run(lowerFirst(id), func(t *testing.T) {
			if strings.TrimSpace(op.Summary) == "" {
				t.Errorf("summary is empty")
			}
			if len(op.Tags) != 1 {
				t.Errorf("tags = %v, want exactly one", op.Tags)
			} else if !tagNames[op.Tags[0]] {
				t.Errorf("tag %q is not defined in the top-level tags", op.Tags[0])
			}
			has2xx := false
			for key := range op.Responses.Map() {
				if !statusKey.MatchString(key) {
					t.Errorf("response key %q is not a three-digit status", key)
					continue
				}
				if key[0] == '2' {
					has2xx = true
				}
			}
			if !has2xx {
				t.Errorf("no 2xx response")
			}
		})
	}
	t.Run("count", func(t *testing.T) {
		if len(ids) != 57 {
			t.Errorf("%d operations, want 57 (the number TestOperationTable pins)", len(ids))
		}
	})
}
