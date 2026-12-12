package httpserver

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/handlerstest"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

// opTable loads the operation table from the embedded document.
func opTable(t *testing.T) *opmeta.Table {
	t.Helper()
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	tab, err := opmeta.Load(doc)
	if err != nil {
		t.Fatal(err)
	}
	return tab
}

// opByID returns the operation with id, failing t when there is none.
func opByID(t *testing.T, id string) *opmeta.Op {
	t.Helper()
	op, ok := opTable(t).ByID(id)
	if !ok {
		t.Fatalf("no operation %s", id)
	}
	return op
}

// handlerCalls is the number of requests any stub handler was given.
func (ts *testServer) handlerCalls() int {
	n := 0
	for id := range handlerstest.Implemented {
		n += len(ts.Stub.CallsOf(id))
	}
	return n
}

// codeOf decodes a recorder's problem and returns its code.
func codeOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	p := decodeProblem(t, rec.Body.Bytes())
	c, _ := p["code"].(string)
	return c
}

func want401(t *testing.T, name string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != 401 || codeOf(t, rec) != "unauthenticated" {
		t.Errorf("%s: %d %s, want 401 unauthenticated", name, rec.Code, rec.Body)
	}
}

func TestNew_RefusesNilAuth(t *testing.T) {
	ts := newTestServer(t)
	var typed *tokens.Store
	for name, a := range map[string]any{"nil": nil, "typed nil": typed} {
		d := ts.Deps
		d.Auth = nil
		if a != nil {
			d.Auth = a.(*tokens.Store)
		}
		if _, err := New(d); err == nil || !strings.Contains(err.Error(), "Auth") {
			t.Errorf("%s: New = %v, want an error naming Auth", name, err)
		}
	}
	if _, err := New(ts.Deps); err != nil {
		t.Errorf("with the fake: %v", err)
	}
}

func TestRule_api_34(t *testing.T) {
	t.Run("malformed", func(t *testing.T) {
		ts := newTestServer(t)
		for name, tok := range map[string]string{
			"wrong prefix": "amtak_" + validToken[6:],
			"48 bytes":     validToken[:48],
			"50 bytes":     validToken + "A",
			"plus":         validToken[:48] + "+",
		} {
			want401(t, name, ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+tok))))
		}
		if n := ts.Auth.Calls(); n != 0 {
			t.Errorf("Lookup calls %d, want 0", n)
		}
	})

	t.Run("no_lockout", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) { d.Limits.AuthPerMinute = 3 })
		for i := range 200 {
			for _, tok := range []string{tokenN(i + 1), tokenN(i + 1)[:48]} {
				rec := ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+tok)))
				if rec.Code != 401 {
					t.Fatalf("attempt %d: %d, want 401 (never 429)", i, rec.Code)
				}
			}
		}
		if rec := ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil)); rec.Code != 200 {
			t.Fatalf("valid token after failures: %d %s", rec.Code, rec.Body)
		}
		token := concretePath(opByID(t, "issueToken"))
		for i := range 3 {
			if rec := ts.ServeDirect(ts.NewRequest("", "POST", token, nil, withoutToken())); rec.Code != 501 {
				t.Fatalf("token endpoint attempt %d: %d, want 501", i+1, rec.Code)
			}
		}
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", token, nil, withoutToken())); rec.Code != 429 {
			t.Fatalf("4th token endpoint attempt: %d, want 429", rec.Code)
		}
	})

	t.Run("scope", func(t *testing.T) {
		ts := newTestServer(t)
		cases := []struct {
			name, method, target, auth string
			status                     int
		}{
			{"registerClient", "POST", concretePath(opByID(t, "registerClient")), "Bearer " + tokenN(7), 501},
			{"issueToken", "POST", concretePath(opByID(t, "issueToken")), "Basic YTpi", 501},
			{"livez", "GET", "/livez", "Bearer " + tokenN(8), 200},
		}
		for _, tc := range cases {
			rec := ts.ServeDirect(ts.NewRequest("", tc.method, tc.target, nil, withHeader("Authorization", tc.auth)))
			if rec.Code != tc.status {
				t.Errorf("%s: %d %s, want %d", tc.name, rec.Code, rec.Body, tc.status)
			}
		}
		if n := ts.Auth.Calls(); n != 0 {
			t.Errorf("Lookup calls %d, want 0", n)
		}
	})

	t.Run("lookup_error", func(t *testing.T) {
		ts := newTestServer(t)
		ts.Deps.Auth = errAuth{}
		h, err := New(ts.Deps)
		if err != nil {
			t.Fatal(err)
		}
		ts.Handler = h
		rec := ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil))
		if rec.Code != 500 || codeOf(t, rec) != "internal" || strings.Contains(rec.Body.String()+ts.Log.String(), "SENTINEL") {
			t.Errorf("lookup error: %d %s", rec.Code, rec.Body)
		}
	})
}

// errAuth's Lookup fails with an error other than tokens.ErrNotFound.
type errAuth struct{}

func (errAuth) Lookup(context.Context, string) (access.Principal, error) {
	return access.Principal{}, errors.New("SENTINEL db.example:1521")
}

func TestAuth_HeaderForms(t *testing.T) {
	ts := newTestServer(t)
	if rec := ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "bearer "+validToken))); rec.Code != 200 {
		t.Errorf("lower-case scheme: %d %s", rec.Code, rec.Body)
	}
	if rec := ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "BEARER "+validToken))); rec.Code != 200 {
		t.Errorf("upper-case scheme: %d %s", rec.Code, rec.Body)
	}
	two := ts.NewRequest("", "GET", pathChannels, nil)
	two.Header.Add("Authorization", "Bearer "+validToken)
	want401(t, "two headers", ts.ServeDirect(two))
	want401(t, "two spaces", ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer  "+validToken))))
	want401(t, "Basic", ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Basic YTpi"))))
	want401(t, "scheme only", ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer"))))
	want401(t, "empty", ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", ""))))
	want401(t, "query token", ts.ServeDirect(ts.NewRequest("", "GET", pathChannels+"?access_token="+validToken, nil, withoutToken())))
	if ts.handlerCalls() != 2 {
		t.Errorf("handler calls %d, want 2", ts.handlerCalls())
	}
}

func TestRule_access_01(t *testing.T) {
	t.Run("authentication_first", func(t *testing.T) {
		ts := newTestServer(t)
		required := 0
		for _, op := range opTable(t).All() {
			if op.Bearer != opmeta.BearerRequired {
				continue
			}
			required++
			for name, opt := range map[string]reqOpt{
				"no token":      withoutToken(),
				"unknown token": withHeader("Authorization", "Bearer "+tokenN(99)),
			} {
				var body io.Reader
				if op.Spec.RequestBody != nil {
					body = strings.NewReader(`{"content":"x","name":"x","kind":"chat"}`)
				}
				want401(t, op.ID+" "+name, ts.ServeDirect(ts.NewRequest("", op.Method, concretePath(op), body, opt)))
			}
		}
		if required != 62 {
			t.Errorf("%d operations require a bearer, want 62", required)
		}
		want401(t, "getHealth unknown", ts.ServeDirect(ts.NewRequest("", "GET", concretePath(opByID(t, "getHealth")), nil, withHeader("Authorization", "Bearer "+tokenN(99)))))
		if rec := ts.ServeDirect(ts.NewRequest("", "GET", "/v1/nope", nil, withoutToken())); rec.Code != 404 {
			t.Errorf("unknown route: %d", rec.Code)
		}
		if n := ts.handlerCalls(); n != 0 {
			t.Errorf("handlers ran %d times", n)
		}
	})
}

func TestRule_log_03_Auth(t *testing.T) {
	const tok = "amtok_SENTINELSENTINELSENTINELSENTINELSENTINEL123"
	ts := newTestServer(t)
	ts.Level.Set(slog.LevelDebug)
	ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+tok)))
	ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+tok[:48])))
	ts.ServeDirect(ts.NewRequest("", "GET", pathChannels+"?access_token="+tok, nil, withoutToken()))
	ts.Auth.Add(tok, alice)
	if rec := ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+tok))); rec.Code != 200 {
		t.Fatalf("valid sentinel token: %d", rec.Code)
	}
	if out := ts.Log.String(); strings.Contains(out, "SENTINEL") {
		t.Errorf("log holds a sentinel: %s", out)
	}
	lines := ts.Log.Lines(t)
	if len(lines) != 4 || lines[3]["identity"] != "alice" || lines[0]["identity"] != nil {
		t.Errorf("identity attributes: %v", lines)
	}
}

func TestRule_health_03(t *testing.T) {
	ts := newTestServer(t)
	health := concretePath(opByID(t, "getHealth"))
	want401(t, "unknown token", ts.ServeDirect(ts.NewRequest("", "GET", health, nil, withHeader("Authorization", "Bearer "+tokenN(5)))))
	want401(t, "malformed token", ts.ServeDirect(ts.NewRequest("", "GET", health, nil, withHeader("Authorization", "Bearer x"))))
	if rec := ts.ServeDirect(ts.NewRequest("", "GET", health, nil, withoutToken())); rec.Code != 501 {
		t.Errorf("no token: %d, want 501", rec.Code)
	}
	if rec := ts.ServeDirect(ts.NewRequest("", "GET", health, nil)); rec.Code != 501 {
		t.Errorf("valid token: %d, want 501", rec.Code)
	}
}

// byteCounter counts the bytes read from r; its length is undeclared to
// httptest.NewRequest.
type byteCounter struct {
	r io.Reader
	n int64
}

func (b *byteCounter) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.n += int64(n)
	return n, err
}

func TestRule_api_13_Order(t *testing.T) {
	memory := concretePath(opByID(t, "createMemory"))
	unknown := withHeader("Authorization", "Bearer "+tokenN(3))
	malformed := withHeader("Authorization", "Bearer x")

	t.Run("declared_oversize", func(t *testing.T) {
		ts := newTestServer(t)
		for name, tc := range map[string]struct {
			target string
			opts   []reqOpt
		}{
			"token":               {pathMessages, nil},
			"no token":            {pathMessages, []reqOpt{withoutToken()}},
			"unimplemented":       {memory, nil},
			"unimplemented, none": {memory, []reqOpt{withoutToken()}},
		} {
			body := &countingReader{n: -1}
			r := ts.NewRequest("", "POST", tc.target, body, tc.opts...)
			r.ContentLength = 2 << 20
			rec := ts.ServeDirect(r)
			if rec.Code != 413 || body.Count() != 0 {
				t.Errorf("%s: %d, %d bytes read; want 413 and 0", name, rec.Code, body.Count())
			}
		}
		if n := ts.Auth.Calls(); n != 0 {
			t.Errorf("Lookup calls %d", n)
		}
	})

	t.Run("refused_on_headers", func(t *testing.T) {
		ts := newTestServer(t)
		for name, tc := range map[string]struct {
			opt     reqOpt
			lookups int
		}{"no token": {withoutToken(), 0}, "malformed": {malformed, 0}, "unknown": {unknown, 1}} {
			before := ts.Auth.Calls()
			body := &countingReader{n: 10 << 20}
			want401(t, name, ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, body, tc.opt)))
			if got := ts.Auth.Calls() - before; got != tc.lookups || body.Count() != 0 {
				t.Errorf("%s: %d lookups, %d bytes read; want %d and 0", name, got, body.Count(), tc.lookups)
			}
		}
		body := &countingReader{n: 10 << 20}
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", memory, body)); rec.Code != 501 || body.Count() != 0 {
			t.Errorf("unimplemented: %d, %d bytes read", rec.Code, body.Count())
		}
		if ts.handlerCalls() != 0 {
			t.Error("a handler ran")
		}
	})

	t.Run("request_limit", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) { d.Limits.RequestsPerMinute = 1; d.Now = fixedNow })
		ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil))
		body := &countingReader{n: 10 << 20}
		rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, body))
		if rec.Code != 429 || codeOf(t, rec) != "rate_limited" || body.Count() != 0 {
			t.Errorf("over the request limit: %d, %d bytes read", rec.Code, body.Count())
		}
	})

	t.Run("bound_after_auth", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) { d.MaxRequestBytes = 1024 })
		content := strings.Repeat("y", 1024-len(`{"content":""}`))
		body := &byteCounter{r: strings.NewReader(`{"content":"` + content + `"}`)}
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, body)); rec.Code != 201 {
			t.Fatalf("1024 bytes: %d %s", rec.Code, rec.Body)
		}
		calls := ts.Stub.CallsOf("sendMessage")
		if body.n != 1024 || ts.Auth.Calls() != 1 || len(calls) != 1 || calls[0].(api.SendMessageRequestObject).Body.Content != content {
			t.Errorf("1024 bytes: read %d, lookups %d, calls %d", body.n, ts.Auth.Calls(), len(calls))
		}
		over := &byteCounter{r: strings.NewReader(`{"content":"` + content + `y"}`)}
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, over)); rec.Code != 413 || len(ts.Stub.CallsOf("sendMessage")) != 1 {
			t.Errorf("1025 bytes: %d, handler calls %d", rec.Code, len(ts.Stub.CallsOf("sendMessage")))
		}
	})

	t.Run("unsupported_input", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) {
			d.Unsupported = []opmeta.Input{{Operation: "sendMessage", In: "body", Name: "tags"}}
		})
		const b = `{"content":"hi","tags":["a"]}`
		want401(t, "no token", ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, strings.NewReader(b), withoutToken())))
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, strings.NewReader(b))); rec.Code != 501 {
			t.Errorf("with a token: %d", rec.Code)
		}
	})
}
