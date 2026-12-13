package httpserver

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/handlers/handlerstest"
)

// TestNoStore_EveryAnswer (api-74): every answer of the real chain carries
// Cache-Control: no-store: successes, the chain's own refusals before the
// router (404, 401, 400), an OAuth error and a recovered panic.
func TestNoStore_EveryAnswer(t *testing.T) {
	cases := []struct {
		name, method, target, body string
		token                      bool
		panics                     bool
	}{
		{name: "health", method: "GET", target: "/livez"},
		{name: "read with a token", method: "GET", target: "/v1/whoami", token: true},
		{name: "unknown path", method: "GET", target: "/v1/nope", token: true},
		{name: "unauthenticated", method: "GET", target: "/v1/whoami"},
		{name: "problem from the chain", method: "POST", target: "/v1/channels", body: "{", token: true},
		{name: "oauth error", method: "POST", target: "/oauth/token", body: "{}"},
		{name: "not implemented", method: "PATCH", target: "/v1/channels/1/tasks/1", body: "{}", token: true},
		{name: "recovered panic", method: "GET", target: "/v1/channels", token: true, panics: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ts := newTestServer(t, func(d *Deps) {
				if c.panics {
					d.Impl = panicImpl{handlerstest.New()}
				}
			})
			var body *strings.Reader
			var opts []reqOpt
			if !c.token {
				opts = append(opts, withoutToken())
			}
			var r *http.Request
			if c.body != "" {
				body = strings.NewReader(c.body)
				r = ts.NewRequest("", c.method, c.target, body, opts...)
			} else {
				r = ts.NewRequest("", c.method, c.target, nil, opts...)
			}
			rec := ts.ServeDirect(r)
			if got := rec.Result().Header.Get("Cache-Control"); got != "no-store" {
				t.Errorf("%s %s: status %d, Cache-Control %q, want no-store", c.method, c.target, rec.Code, got)
			}
		})
	}
}
