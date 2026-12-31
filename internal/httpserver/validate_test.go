package httpserver

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/opmeta"
)

const (
	pathChannels = "/v1/channels"
	pathMessages = "/v1/channels/1/messages"
	pathTask     = "/v1/channels/1/tasks/2"
)

// send serves method target with body (nil: none) and Content-Type ct ("" : none).
func (ts *testServer) send(method, target, body, ct string) *httptest.ResponseRecorder {
	ts.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := ts.NewRequest("", method, target, rd)
	if ct == "" {
		r.Header.Del("Content-Type")
	} else {
		r.Header.Set("Content-Type", ct)
	}
	return ts.ServeDirect(r)
}

func (ts *testServer) calls() int {
	n := 0
	for _, id := range []string{"createChannel", "listChannels", "sendMessage", "updateTask"} {
		n += len(ts.Stub.CallsOf(id))
	}
	return n
}

// wantValidation checks a validation answer listing exactly members (in order).
func wantValidation(t *testing.T, rec *httptest.ResponseRecorder, members ...string) map[string]any {
	t.Helper()
	p := recProblem(t, rec, 400, "validation")
	var got []string
	errs, _ := p["errors"].([]any)
	for _, e := range errs {
		m, _ := e.(map[string]any)
		s, _ := m["member"].(string)
		got = append(got, s)
	}
	if !reflect.DeepEqual(got, members) {
		t.Errorf("errors members %v, want %v (%v)", got, members, p)
	}
	return p
}

func TestRule_api_05(t *testing.T) {
	ts := newTestServer(t)
	for body, member := range map[string]string{
		`{"name":"a","kind":"chat","bogus":1}`:                                               "bogus",
		`{"name":"a","kind":"chat","bogus":null}`:                                            "bogus",
		`{"name":"a","kind":"chat","bogus":""}`:                                              "bogus",
		`{"name":"a","kind":"chat","acl":[{"group":"everyone","permissions":[],"bogus":1}]}`: "acl[0].bogus",
		`{"name":"a","kind":"nope"}`:                                                         "kind",
	} {
		wantValidation(t, ts.send("POST", pathChannels, body, "application/json"), member)
	}
	wantValidation(t, ts.send("GET", pathChannels+"?zzz=1", "", ""), "zzz")
	if n := ts.calls(); n != 0 {
		t.Errorf("the handler ran %d times", n)
	}
}

func TestRule_api_07(t *testing.T) {
	ts := newTestServer(t)
	for body, member := range map[string]string{
		`{"name":"a","kind":"chat","id":5}`:            "id",
		`{"name":"a","kind":"chat","created_at":null}`: "created_at",
		`{"name":"a","kind":"chat","creator":""}`:      "creator",
	} {
		wantValidation(t, ts.send("POST", pathChannels, body, "application/json"), member)
	}
	if n := ts.calls(); n != 0 {
		t.Errorf("the handler ran %d times", n)
	}
}

// captureChain is the chain from the body guard to the validation step,
// ending in a handler that records the body it receives.
type captureChain struct {
	h   http.Handler
	mu  sync.Mutex
	got [][]byte
	ct  []string
}

func newCaptureChain(t *testing.T, maxBytes int64) *captureChain {
	t.Helper()
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	tab, err := opmeta.Load(doc)
	if err != nil {
		t.Fatal(err)
	}
	u, err := middleware.NewUnsupported(nil, nil, tab)
	if err != nil {
		t.Fatal(err)
	}
	c := &captureChain{}
	routes := map[string]*opmeta.Op{}
	for _, op := range tab.All() {
		routes[op.Method+" "+op.Path] = op
	}
	var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.got = append(c.got, b)
		c.ct = append(c.ct, r.Header.Get("Content-Type"))
		c.mu.Unlock()
		w.WriteHeader(299)
	})
	h = middleware.Validate(doc, tab, u)(h)
	h = middleware.BodyRead(maxBytes, middleware.DefaultBodyReadTimeout)(h)
	h = middleware.Operation(newMux(handlers.Unimplemented{}, nil), routes)(h)
	h = middleware.RequestID(h)
	c.h = middleware.BodyGuard(h)
	return c
}

func (c *captureChain) serve(t *testing.T, r *http.Request) (*httptest.ResponseRecorder, []byte) {
	t.Helper()
	rec := httptest.NewRecorder()
	c.mu.Lock()
	n := len(c.got)
	c.mu.Unlock()
	c.h.ServeHTTP(rec, r)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.got) == n {
		return rec, nil
	}
	return rec, c.got[len(c.got)-1]
}

func TestWatch_FilterShape(t *testing.T) {
	chain := newCaptureChain(t, 1<<20)
	const watch = "/v1/sessions/1/watch?"
	var ids []string
	for i := range 101 {
		ids = append(ids, "channels="+strconv.Itoa(i+1))
	}
	// channels=02: one spelling of an integer, in a list too (api-02).
	for _, query := range []string{"channels=1&channels=1", "channels=1&channels=02", strings.Join(ids, "&")} {
		rec, _ := chain.serve(t, httptest.NewRequestWithContext(t.Context(), "GET", watch+query, nil))
		wantValidation(t, rec, "channels")
	}
	rec, _ := chain.serve(t, httptest.NewRequestWithContext(t.Context(), "GET", watch+strings.Join(ids[:100], "&"), nil))
	if rec.Code != 299 || len(chain.got) != 1 {
		t.Fatalf("100 distinct channels: HTTP %d, calls %d", rec.Code, len(chain.got))
	}
}

func TestRule_api_04(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		ts := newTestServer(t)
		rec := ts.send("POST", pathMessages, `{"content":"hi","subject":"","metadata":null,"tags":[]}`, "application/json")
		if rec.Code != 201 {
			t.Fatalf("sendMessage: %d %s", rec.Code, rec.Body)
		}
		calls := ts.Stub.CallsOf("sendMessage")
		if len(calls) != 1 {
			t.Fatalf("calls %d", len(calls))
		}
		b := calls[0].(api.SendMessageRequestObject).Body
		if b.Subject != nil || b.Metadata != nil || b.Tags != nil || b.Content != "hi" {
			t.Errorf("handler saw %+v", b)
		}
		wantValidation(t, ts.send("POST", pathMessages, `{"content":""}`, "application/json"), "content")

		if rec := ts.send("POST", pathChannels, `{"name":"a","kind":"chat","acl":null}`, "application/json"); rec.Code != 201 {
			t.Fatalf("acl null: %d %s", rec.Code, rec.Body)
		}
		if rec := ts.send("POST", pathChannels, `{"name":"a","kind":"chat","acl":[]}`, "application/json"); rec.Code != 201 {
			t.Fatalf("acl []: %d %s", rec.Code, rec.Body)
		}
		cc := ts.Stub.CallsOf("createChannel")
		if len(cc) != 2 {
			t.Fatalf("createChannel calls %d", len(cc))
		}
		if a := cc[0].(api.CreateChannelRequestObject).Body.Acl; a != nil {
			t.Errorf("acl null reached the handler as %v", *a)
		}
		if a := cc[1].(api.CreateChannelRequestObject).Body.Acl; a == nil || len(*a) != 0 {
			t.Errorf("acl [] reached the handler as %v", a)
		}
	})
	t.Run("update", func(t *testing.T) {
		c := newCaptureChain(t, 1<<20)
		patch := `{"subject":"s","priority":null,"description":"","references":[],"metadata":{"k":null}}`
		for _, ct := range []string{"application/merge-patch+json", "application/json"} {
			r := httptest.NewRequestWithContext(t.Context(), "PATCH", pathTask, strings.NewReader(patch))
			r.Header.Set("Content-Type", ct)
			rec, got := c.serve(t, r)
			if rec.Code != 299 {
				t.Fatalf("%s: %d %s", ct, rec.Code, rec.Body)
			}
			var m map[string]any
			if err := json.Unmarshal(got, &m); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{"subject": "s", "priority": nil, "description": nil, "references": nil, "metadata": map[string]any{"k": nil}}
			if !reflect.DeepEqual(m, want) {
				t.Errorf("%s: handler saw %v, want %v (omitted members absent)", ct, m, want)
			}
		}
		ts := newTestServer(t)
		for _, ct := range []string{"application/merge-patch+json", "application/json"} {
			if rec := ts.send("PATCH", pathTask, `{"priority":1}`, ct); rec.Code != 200 {
				t.Errorf("%s: %d %s", ct, rec.Code, rec.Body)
			}
		}
		wantValidation(t, ts.send("PATCH", pathTask, `{"subject":null}`, "application/merge-patch+json"), "subject")
		if n := len(ts.Stub.CallsOf("updateTask")); n != 2 {
			t.Errorf("updateTask calls %d", n)
		}
	})
}

func TestRule_api_08(t *testing.T) {
	ts := newTestServer(t)
	wantValidation(t, ts.send("POST", pathMessages, `{"content":"a","subject":"`+strings.Repeat("é", 200)+`"}`, "application/json"), "subject")
	if rec := ts.send("POST", pathMessages, `{"content":"a","subject":"`+strings.Repeat("a", 200)+`"}`, "application/json"); rec.Code != 201 {
		t.Errorf("200 ASCII bytes: %d %s", rec.Code, rec.Body)
	}
}

func TestValidate_Schema(t *testing.T) {
	ts := newTestServer(t)
	acl := "[" + strings.Repeat(`{"group":"everyone","permissions":["read"]},`, 100) + `{"group":"everyone","permissions":["read"]}]`
	for body, member := range map[string]string{
		`{"name":5,"kind":"chat"}`:                     "name",
		`{"name":"a"}`:                                 "kind",
		`{"name":"a","kind":"chat","acl":` + acl + `}`: "acl",
	} {
		p := wantValidation(t, ts.send("POST", pathChannels, body, "application/json"), member)
		d, _ := p["detail"].(string)
		if len(d) > 1024 || strings.ContainsAny(d, "^{}[]\"") || strings.Contains(strings.ToLower(d), "schema") {
			t.Errorf("detail %q", d)
		}
	}
	wantValidation(t, ts.send("GET", pathChannels+"?kind=nope", "", ""), "kind")
	if n := ts.calls(); n != 0 {
		t.Errorf("the handler ran %d times", n)
	}
}

func TestValidate_Body(t *testing.T) {
	ts := newTestServer(t)
	for _, body := range []string{`[]`, `"x"`, `null`, `{bad`, `{"name":"a","kind":"chat"} {}`} {
		p := wantValidation(t, ts.send("POST", pathChannels, body, "application/json"))
		if _, ok := p["errors"]; ok {
			t.Errorf("%s: errors %v", body, p["errors"])
		}
	}
	wantValidation(t, ts.send("POST", pathChannels, "", "application/json"))
	good := `{"name":"a","kind":"chat"}`
	// api-01: a JSON body is UTF-8, so any other charset, and any other
	// parameter, is refused like a wrong media type (found by CATS).
	for _, ct := range []string{"text/plain", "application/x-www-form-urlencoded", "", "application/jsonx",
		"application/json; charset=UTF-7", "application/json; charset=iso-8859-1", "application/json; boundary=x"} {
		wantValidation(t, ts.send("POST", pathChannels, good, ct))
	}
	if n := ts.calls(); n != 0 {
		t.Errorf("the handler ran %d times", n)
	}
	if rec := ts.send("POST", pathChannels, good, "Application/JSON; charset=utf-8"); rec.Code != 201 {
		t.Errorf("media type with parameters: %d %s", rec.Code, rec.Body)
	}
}

// api13Input is TestRule_api_13/input.
func api13Input(t *testing.T) {
	list := []opmeta.Input{
		{Operation: "sendMessage", In: "body", Name: "tags"},
		{Operation: "createChannel", In: "body", Name: "kind", Values: []string{"tasks", "memory"}},
		{Operation: "listChannels", In: "query", Name: "scope"},
		{Operation: "listChannels", In: "query", Name: "kind", Values: []string{"tasks", "memory"}},
	}
	ts := newTestServer(t, func(d *Deps) { d.Unsupported = list })
	want501 := func(rec *httptest.ResponseRecorder, detail string) map[string]any {
		t.Helper()
		p := recProblem(t, rec, 501, "not_implemented")
		if p["detail"] != detail || p["retryable"] != false {
			t.Errorf("501 %v, want detail %q", p, detail)
		}
		return p
	}
	for _, tags := range []string{`["a"]`, `[]`, `null`} {
		want501(ts.send("POST", pathMessages, `{"content":"x","tags":`+tags+`}`, "application/json"), "The member tags of send_message is not implemented.")
	}
	want501(ts.send("POST", pathChannels, `{"name":"a","kind":"tasks"}`, "application/json"), "The value tasks of kind is not implemented.")
	wantValidation(t, ts.send("POST", pathChannels, `{"name":"a","kind":"nope"}`, "application/json"), "kind")
	rec := ts.send("GET", pathChannels+"?scope=zzz", "", "")
	want501(rec, "The member scope of list_channels is not implemented.")
	if strings.Contains(rec.Body.String(), "zzz") {
		t.Errorf("the 501 echoes the value: %s", rec.Body)
	}
	want501(ts.send("GET", pathChannels+"?kind=memory", "", ""), "The value memory of kind is not implemented.")
	wantValidation(t, ts.send("POST", pathMessages, `{"content":"x","tags":["a"],"bogus":1}`, "application/json"), "bogus")
	if n := ts.calls(); n != 0 {
		t.Errorf("the handler ran %d times", n)
	}
	// Two channels, one answer: nothing about the object shows.
	a := decodeProblem(t, ts.send("POST", "/v1/channels/1/messages", `{"content":"x","tags":["a"]}`, "application/json").Body.Bytes())
	b := decodeProblem(t, ts.send("POST", "/v1/channels/999999/messages", `{"content":"x","tags":["a"]}`, "application/json").Body.Bytes())
	delete(a, "request_id")
	delete(b, "request_id")
	if !reflect.DeepEqual(a, b) {
		t.Errorf("answers differ: %v / %v", a, b)
	}
	if n := len(ts.Stub.CallsOf("sendMessage")); n != 0 {
		t.Errorf("sendMessage ran %d times", n)
	}
	if rec := ts.send("POST", pathChannels, `{"name":"a","kind":"chat"}`, "application/json"); rec.Code != 201 {
		t.Errorf("kind chat: %d %s", rec.Code, rec.Body)
	}
}

func TestUnsupported_BadEntry(t *testing.T) {
	for _, tc := range []struct {
		in   opmeta.Input
		want string
	}{
		{opmeta.Input{Operation: "getChannel", In: "body", Name: "x"}, "getChannel"},
		{opmeta.Input{Operation: "sendMessage", In: "body", Name: "nope"}, "nope"},
		{opmeta.Input{Operation: "createChannel", In: "body", Name: "kind", Values: []string{"nope"}}, "nope"},
		{opmeta.Input{Operation: "listChannels", In: "query", Name: "zzz"}, "zzz"},
		{opmeta.Input{Operation: "listChannels", In: "header", Name: "X-Request-Id"}, "header"},
		{opmeta.Input{Operation: "sendMessage", In: "body", Name: "content", Values: []string{"x"}}, "content"},
	} {
		d := newTestServer(t).Deps
		d.Unsupported = []opmeta.Input{tc.in}
		_, err := New(d)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: err %v, want one naming %q", tc.in, err, tc.want)
		}
	}
}

// The handlers' implemented set and unsupported list agree for any stream
// state: getLiveness is implemented, the list builds against the contract and
// every entry names an implemented operation.
func TestUnsupported_HandlersConsistent(t *testing.T) {
	impl, err := handlers.Implemented()
	if err != nil {
		t.Fatal(err)
	}
	if !impl["getLiveness"] {
		t.Errorf("getLiveness is not implemented: %v", impl)
	}
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	tab, err := opmeta.Load(doc)
	if err != nil {
		t.Fatal(err)
	}
	list := handlers.Unsupported()
	if _, err := middleware.NewUnsupported(list, impl, tab); err != nil {
		t.Errorf("NewUnsupported(handlers.Unsupported(), Implemented()) = %v", err)
	}
	for _, in := range list {
		if !impl[in.Operation] {
			t.Errorf("unsupported entry %v names an operation that is not implemented", in)
		}
	}
}

func TestUnsupported_GetLivenessTakesNoInput(t *testing.T) {
	for _, op := range operations(t) {
		if op.ID != "getLiveness" {
			continue
		}
		if op.Spec.RequestBody != nil {
			t.Error("getLiveness takes a body")
		}
		for _, p := range op.Spec.Parameters {
			if p.Value.In == "query" {
				t.Errorf("getLiveness takes query parameter %s", p.Value.Name)
			}
		}
	}
}

// The chain carries the api-50 step: the header on an operation that takes no
// key is validation, before Validate and before any handler.
func TestChain_IdempotencyKeyRefused(t *testing.T) {
	ts := newTestServer(t, func(d *Deps) {
		d.Implemented = map[string]bool{"getLiveness": true, "createChannel": true, "openSession": true}
	})
	rs := ts.NewRequest("", "POST", "/v1/sessions", strings.NewReader(`{}`))
	rs.Header.Set("Idempotency-Key", "k-1")
	wantValidation(t, ts.ServeDirect(rs), "Idempotency-Key")
	// createChannel declares it: the request reaches the handler.
	rq := ts.NewRequest("", "POST", pathChannels, strings.NewReader(`{"name":"a","kind":"chat"}`))
	rq.Header.Set("Idempotency-Key", "k-1")
	if rec := ts.ServeDirect(rq); rec.Code != 201 {
		t.Errorf("createChannel with a key: %d %s", rec.Code, rec.Body)
	}
}

// TestUnsupported_Nested: the form "<array>[].<member>" matches when any
// element's member equals, or contains, a listed value (api-13).
func TestUnsupported_Nested(t *testing.T) {
	list := []opmeta.Input{{Operation: "createChannel", In: "body", Name: "acl[].permissions", Values: []string{"relay"}}}
	ts := newTestServer(t, func(d *Deps) { d.Unsupported = list })
	for body, want := range map[string]bool{
		`{"name":"a","kind":"chat","acl":[{"group":"everyone","permissions":["read","relay"]}]}`:                                    true,
		`{"name":"a","kind":"chat","acl":[{"group":"everyone","permissions":["read"]},{"group":"admins","permissions":["relay"]}]}`: true,
		`{"name":"a","kind":"chat","acl":[{"group":"everyone","permissions":["read"]}]}`:                                            false,
		`{"name":"a","kind":"chat","acl":[]}`: false,
		`{"name":"a","kind":"chat"}`:          false,
	} {
		rec := ts.send("POST", pathChannels, body, "application/json")
		if want {
			p := recProblem(t, rec, 501, "not_implemented")
			if p["detail"] != "The value relay of acl[].permissions is not implemented." {
				t.Errorf("%s: detail %v", body, p["detail"])
			}
		} else if rec.Code != 201 {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	// Without Values the member itself, in any element, is the input.
	list = []opmeta.Input{{Operation: "createChannel", In: "body", Name: "acl[].group"}}
	ts = newTestServer(t, func(d *Deps) { d.Unsupported = list })
	p := recProblem(t, ts.send("POST", pathChannels, `{"name":"a","kind":"chat","acl":[{"identity":3,"permissions":["read"]},{"group":"everyone","permissions":["read"]}]}`, "application/json"), 501, "not_implemented")
	if p["detail"] != "The member acl[].group of create_channel is not implemented." {
		t.Errorf("detail %v", p["detail"])
	}
	if rec := ts.send("POST", pathChannels, `{"name":"a","kind":"chat","acl":[{"identity":3,"permissions":["read"]}]}`, "application/json"); rec.Code != 201 {
		t.Errorf("no group: %d %s", rec.Code, rec.Body)
	}
	for _, bad := range []opmeta.Input{
		{Operation: "createChannel", In: "body", Name: "acl[].nope"},                                  // the schema lacks the member
		{Operation: "createChannel", In: "body", Name: "name[].x"},                                    // name is no array
		{Operation: "createChannel", In: "body", Name: "nope[].x"},                                    // no such array
		{Operation: "createChannel", In: "body", Name: "acl[].permissions", Values: []string{"nope"}}, // not in the enum
		{Operation: "createChannel", In: "query", Name: "acl[].permissions"},                          // body form only
		{Operation: "createChannel", In: "body", Name: "acl[]."},                                      // empty member
		{Operation: "createChannel", In: "body", Name: "acl[].permissions[].x"},                       // one level only
	} {
		d := newTestServer(t).Deps
		d.Unsupported = []opmeta.Input{bad}
		if _, err := New(d); err == nil || !strings.Contains(err.Error(), bad.Name) {
			t.Errorf("%+v: err %v, want one naming the input", bad, err)
		}
	}
}

// TestValidate_OAuthUntouched uses the hand-built chain (captureChain): the
// stub implements no OAuth operation, and the raw form body is only visible
// before the generated wrapper parses it.
func TestValidate_OAuthUntouched(t *testing.T) {
	c := newCaptureChain(t, 1024)
	form := []byte("grant_type=client_credentials&client_id=a&zzz=" + strings.Repeat("x", 900))
	r := httptest.NewRequestWithContext(t.Context(), "POST", "/oauth/token", io.NopCloser(bytes.NewReader(form)))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec, got := c.serve(t, r)
	if rec.Code != 299 || !bytes.Equal(got, form) {
		t.Errorf("form body: %d, got %q", rec.Code, got)
	}
	big := bytes.Repeat([]byte("a"), 1025)
	r = httptest.NewRequestWithContext(t.Context(), "POST", "/oauth/token", io.NopCloser(bytes.NewReader(big)))
	r.ContentLength = -1
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if rec, _ := c.serve(t, r); rec.Code != 413 {
		t.Errorf("1025-byte form body of undeclared length: %d", rec.Code)
	}
}

func TestValidate_ExceptionsExist(t *testing.T) {
	want := map[string][]string{"createChannel": {"acl"}, "changeAcl": {"entries[].permissions"}}
	if !reflect.DeepEqual(middleware.KeepEmpty, want) {
		t.Errorf("KeepEmpty = %v, want %v", middleware.KeepEmpty, want)
	}
	byID := map[string]*opmeta.Op{}
	for _, op := range operations(t) {
		byID[op.ID] = op
	}
	for id, paths := range middleware.KeepEmpty {
		op := byID[id]
		if op == nil || op.Spec.RequestBody == nil {
			t.Errorf("%s takes no body", id)
			continue
		}
		for _, p := range paths {
			s := op.Spec.RequestBody.Value.Content.Get("application/json").Schema.Value
			for _, part := range strings.Split(p, ".") {
				name, arr := strings.CutSuffix(part, "[]")
				var next *openapi3.Schema
				if r := s.Properties[name]; r != nil {
					next = r.Value
				}
				if next != nil && arr && next.Items != nil {
					next = next.Items.Value
				}
				if next == nil {
					t.Errorf("%s: %s is not in the spec", id, p)
					break
				}
				s = next
			}
			if s != nil && !s.Type.Is("array") {
				t.Errorf("%s: %s is not an array", id, p)
			}
		}
	}
}
