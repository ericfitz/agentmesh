package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/opmeta"
)

func TestRule_api_35_AllowedHost(t *testing.T) {
	const issuer = "mesh.example"
	for _, h := range []string{
		"127.0.0.1", "127.0.0.1:8420", "127.9.9.9", "[::1]:8420", "[::1]", "[::ffff:127.0.0.1]", "localhost", "LOCALHOST:1",
		"mesh.example", "MESH.example:9443", "mesh.example:8420",
	} {
		if !AllowedHost(h, issuer) {
			t.Errorf("AllowedHost(%q) refused, want allowed", h)
		}
	}
	for _, h := range []string{
		"evil.example", "127.0.0.1.evil.example", "localhost.evil.example", "localhost.", "",
		"127.0.0.1@evil.example", "0x7f.1", "[::1", "2130706433",
		// More forms that must not pass.
		"::1", "[127.0.0.1]", "127.0.0.1:", "127.0.0.1:port", "127.0.0.1:99999999", "localhost:80:80",
		"[::1]x", "[::1]:", "[::1%lo]", "127.1", "0177.0.0.1", "10.0.0.1",
		"[fe80::1%eth0]", " localhost", "localhost ", "mesh.example.", "xmesh.example",
	} {
		if AllowedHost(h, issuer) {
			t.Errorf("AllowedHost(%q) allowed, want refused", h)
		}
	}
	// An empty issuer host never matches anything, and the empty Host stays refused.
	if AllowedHost("", "") || AllowedHost("evil.example", "") {
		t.Error("an empty issuer host allowed a foreign or empty Host")
	}
}

// refusalOf sends one request through HostCheck on a connection of kind k.
func refusalOf(t *testing.T, k ListenerKind, host string, op *opmeta.Op) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	var reached atomic.Bool
	h := HostCheck("mesh.example")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/livez", nil)
	r.Host = host
	ctx := WithListenerKind(r.Context(), k)
	if op != nil {
		ctx = context.WithValue(ctx, opKey{}, op)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r.WithContext(ctx))
	return rec, reached.Load()
}

func TestRule_api_35_OnlyPlainLoopback(t *testing.T) {
	// A connection of kind Other is never refused, whatever its Host.
	for _, host := range []string{"evil.example", "", "127.0.0.1.evil.example"} {
		rec, reached := refusalOf(t, Other, host, nil)
		if !reached || rec.Code != http.StatusNoContent {
			t.Errorf("kind Other, Host %q: reached %v, status %d", host, reached, rec.Code)
		}
	}
	// A connection whose listener was not classified fails closed: Unknown, and
	// a context that carries no kind, are checked like PlainLoopback.
	if rec, reached := refusalOf(t, Unknown, "evil.example", nil); reached || rec.Code != http.StatusBadRequest {
		t.Errorf("Unknown, foreign Host: reached %v, status %d", reached, rec.Code)
	}
	if rec, reached := refusalOf(t, Unknown, "127.0.0.1:8420", nil); !reached || rec.Code != http.StatusNoContent {
		t.Errorf("Unknown, loopback Host: reached %v, status %d", reached, rec.Code)
	}
	h := HostCheck("")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/livez", nil)
	r.Host = "evil.example"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("no kind in the context: status %d, want 400", rec.Code)
	}
	// A PlainLoopback connection is checked.
	rec, reached := refusalOf(t, PlainLoopback, "evil.example", nil)
	if reached || rec.Code != http.StatusBadRequest {
		t.Errorf("PlainLoopback, foreign Host: reached %v, status %d", reached, rec.Code)
	}
	if rec, reached := refusalOf(t, PlainLoopback, "127.0.0.1:8420", nil); !reached || rec.Code != http.StatusNoContent {
		t.Errorf("PlainLoopback, loopback Host: reached %v, status %d", reached, rec.Code)
	}
}

func TestHostCheck_Refusal(t *testing.T) {
	const foreign = "evil-marker.example:4242"
	rec, reached := refusalOf(t, PlainLoopback, foreign, nil)
	if reached {
		t.Fatal("the handler ran for a refused Host")
	}
	body := rec.Body.String()
	if rec.Code != 400 || !strings.Contains(body, `"code":"validation"`) || !strings.Contains(body, "host not allowed") {
		t.Errorf("refusal: %d %s", rec.Code, body)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Errorf("content type %q", got)
	}
	if strings.Contains(body, "evil-marker") || strings.Contains(body, "4242") {
		t.Errorf("the refused Host is in the answer: %s", body)
	}

	// On an OAuth endpoint the answer is the OAuth error.
	rec, reached = refusalOf(t, PlainLoopback, foreign, &opmeta.Op{ID: "issueToken", OAuth: true})
	if reached || rec.Code != 400 || strings.TrimSpace(rec.Body.String()) != `{"error":"invalid_request"}` {
		t.Errorf("OAuth refusal: reached %v, %d %s", reached, rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("OAuth content type %q", got)
	}
}

type recordingAuth struct{ calls atomic.Int32 }

func (a *recordingAuth) Lookup(context.Context, string) (access.Principal, error) {
	a.calls.Add(1)
	return access.Principal{}, nil
}

func TestHostCheck_BeforeAuthentication(t *testing.T) {
	auth := &recordingAuth{}
	op := &opmeta.Op{ID: "whoami", Bearer: opmeta.BearerRequired}
	var reached atomic.Bool
	var h http.Handler = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Store(true) })
	h = Bearer(auth, LookupBound{Slots: 1, Wait: time.Second, Timeout: time.Second})(h)
	h = HostCheck("")(h)
	inject := h
	h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(WithListenerKind(r.Context(), PlainLoopback), opKey{}, op)
		inject.ServeHTTP(w, r.WithContext(ctx))
	})

	send := func(host string) int {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/whoami", nil)
		r.Host = host
		r.Header.Set("Authorization", "Bearer amtok_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	if code := send("evil.example"); code != 400 || auth.calls.Load() != 0 || reached.Load() {
		t.Fatalf("refused request: status %d, %d lookups, handler reached %v", code, auth.calls.Load(), reached.Load())
	}
	// Control: an allowed Host does reach the token lookup.
	send("127.0.0.1:8420")
	if auth.calls.Load() != 1 {
		t.Errorf("an allowed Host made %d lookups, want 1", auth.calls.Load())
	}
}
