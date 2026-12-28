package httpserver

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/handlers/chat"
	"github.com/ericfitz/agentmesh/internal/handlers/delivery"
	"github.com/ericfitz/agentmesh/internal/handlers/identity"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/handlers/memories"
	"github.com/ericfitz/agentmesh/internal/handlers/search"
	"github.com/ericfitz/agentmesh/internal/handlers/tasks"
	"github.com/ericfitz/agentmesh/internal/oauth"
)

// TestRegisterClient_AttemptsIsolated proves RegisterClient's per-address
// failed-attempt limiter (oauth.Attempts) independently of AddressLimit:
// AddressLimit allows 100/min while Attempts allows 1/min.
func TestRegisterClient_AttemptsIsolated(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	impl, err := handlers.Implemented()
	if err != nil {
		t.Fatal(err)
	}
	idHandlers := identity.New(
		kit.Deps{
			Settings: kit.Settings{
				Registration: "enrollment",
				Issuer:       "http://127.0.0.1:8420",
			},
		},
		identity.Stores{
			Attempts: oauth.NewAttempts(1, clock),
		},
	)
	srv := handlers.New(idHandlers, chat.Handlers{}, delivery.Handlers{}, tasks.Handlers{}, memories.Handlers{}, search.Handlers{})

	ts := newTestServer(t, func(d *Deps) {
		d.Impl = srv
		d.Implemented = impl
		d.Unsupported = handlers.Unsupported()
		d.Limits.AuthPerMinute = 100
		d.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
		d.Now = clock
	})

	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("agent-a:amsec_wrong"))

	post := func(xff, auth, body string) *httptest.ResponseRecorder {
		req := ts.NewRequest("", http.MethodPost, "/oauth/register", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", xff)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		return ts.ServeDirect(req)
	}

	assertErr := func(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
		t.Helper()
		if rec.Code != wantStatus {
			t.Fatalf("status = %d, want %d", rec.Code, wantStatus)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", cc)
		}
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatalf("decode JSON: %v", err)
		}
		if m["error"] != wantCode {
			t.Fatalf("error = %v, want %q", m["error"], wantCode)
		}
	}

	// 1. First failed attempt from 198.51.100.20 returns 401 invalid_client and charges Attempts.
	assertErr(t, post("198.51.100.20", basic, `{"client_name":"a"}`), http.StatusUnauthorized, "invalid_client")

	// 2. Second request from 198.51.100.20 (carrying a Bearer token and valid JSON; DB is nil
	//    so reaching the store would 500) is blocked by Attempts.Blocked (429 with Retry-After)
	//    even though AddressLimit has 99 tokens remaining.
	rec2 := post("198.51.100.20", "Bearer amenr_some_token_value", `{"client_name":"a"}`)
	ra, err := strconv.Atoi(rec2.Header().Get("Retry-After"))
	if err != nil || ra < 1 {
		t.Fatalf("Retry-After = %q (%v), want positive integer seconds", rec2.Header().Get("Retry-After"), err)
	}
	assertErr(t, rec2, http.StatusTooManyRequests, "temporarily_unavailable")

	// 3. A different resolved source address is not blocked.
	assertErr(t, post("198.51.100.21", basic, `{"client_name":"b"}`), http.StatusUnauthorized, "invalid_client")

	// 4. Advancing the clock past the refill window lifts the block on 198.51.100.20.
	now = now.Add(61 * time.Second)
	assertErr(t, post("198.51.100.20", basic, `{"client_name":"a"}`), http.StatusUnauthorized, "invalid_client")
}
