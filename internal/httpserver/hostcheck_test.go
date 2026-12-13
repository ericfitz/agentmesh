package httpserver

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/middleware"
)

// TestHostCheck_Chain (api-35): in the real chain a PlainLoopback connection's
// foreign Host is refused before any token lookup, an unknown path is still
// answered not_found (the check runs after the operation lookup), the issuer's
// host is allowed, and the refused value is in neither answer nor log.
func TestHostCheck_Chain(t *testing.T) {
	ts := newTestServer(t, func(d *Deps) { d.IssuerHost = "mesh.example" })
	send := func(kind middleware.ListenerKind, host, method, target, body string) (int, string) {
		var r *http.Request
		if body == "" {
			r = ts.NewRequest("", method, target, nil)
		} else {
			r = ts.NewRequest("", method, target, strings.NewReader(body))
		}
		r.Host = host
		r = r.WithContext(middleware.WithListenerKind(r.Context(), kind))
		rec := ts.ServeDirect(r)
		return rec.Code, rec.Body.String()
	}
	const foreign = "evil-marker.example:4242"

	code, body := send(middleware.PlainLoopback, foreign, "GET", "/v1/whoami", "")
	if code != 400 || !strings.Contains(body, "host not allowed") || strings.Contains(body, "evil-marker") {
		t.Errorf("bearer operation: %d %s", code, body)
	}
	if n := ts.Auth.Calls(); n != 0 {
		t.Errorf("a refused request made %d token lookups", n)
	}
	code, body = send(middleware.PlainLoopback, foreign, "POST", "/oauth/token", "x=y")
	if code != 400 || strings.TrimSpace(body) != `{"error":"invalid_request"}` {
		t.Errorf("oauth endpoint: %d %s", code, body)
	}
	// An unknown path is answered by Operation first.
	if code, _ = send(middleware.PlainLoopback, foreign, "GET", "/v1/nope", ""); code != 404 {
		t.Errorf("unknown path: %d, want 404", code)
	}
	for _, host := range []string{"127.0.0.1:8420", "[::1]:8420", "localhost", "mesh.example:9443"} {
		if code, _ = send(middleware.PlainLoopback, host, "GET", "/livez", ""); code != 200 {
			t.Errorf("Host %q: %d, want 200", host, code)
		}
	}
	if code, _ = send(middleware.Other, foreign, "GET", "/livez", ""); code != 200 {
		t.Errorf("kind Other: %d, want 200", code)
	}
	if strings.Contains(ts.Log.String(), "evil-marker") {
		t.Errorf("the refused Host is in the log")
	}
}
