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

// TestIssueToken_AttemptsIsolated proves IssueToken's per-(client_id, addr)
// failed-attempt limiter (oauth.Attempts) independently of AddressLimit:
// AddressLimit allows 100/min while Attempts allows 1/min.
func TestIssueToken_AttemptsIsolated(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	impl, err := handlers.Implemented()
	if err != nil {
		t.Fatal(err)
	}
	attempts := oauth.NewAttempts(1, clock)
	idHandlers := identity.New(
		kit.Deps{
			Settings: kit.Settings{
				Issuer: "http://127.0.0.1:8420",
			},
		},
		identity.Stores{
			Attempts: attempts,
			Auth:     oauth.NewAuthenticator(nil, nil, attempts, "http://127.0.0.1:8420"),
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

	post := func(xff, auth, body string) *httptest.ResponseRecorder {
		req := ts.NewRequest("", http.MethodPost, "/oauth/token", strings.NewReader(body), withoutToken())
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Forwarded-For", xff)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		return ts.ServeDirect(req)
	}

	assertErr := func(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
		t.Helper()
		if rec.Code != wantStatus {
			t.Fatalf("status = %d, want %d (body=%s)", rec.Code, wantStatus, rec.Body.String())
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

	// 1. First failure for ("agent-a", 198.51.100.30) charges Attempts and returns 401.
	assertErr(t, post("198.51.100.30", "", "grant_type=client_credentials&client_id=agent-a"),
		http.StatusUnauthorized, "invalid_client")

	// 2. Second attempt for ("agent-a", 198.51.100.30) — even with Basic auth whose DB is nil
	//    (so reaching the store would 500) — is blocked by Attempts (429 with Retry-After)
	//    while AddressLimit still has 99 tokens remaining.
	basicA := "Basic " + base64.StdEncoding.EncodeToString([]byte("agent-a:amsec_any"))
	rec2 := post("198.51.100.30", basicA, "grant_type=client_credentials")
	assertErr(t, rec2, http.StatusTooManyRequests, "temporarily_unavailable")
	ra, err := strconv.Atoi(rec2.Header().Get("Retry-After"))
	if err != nil || ra < 1 {
		t.Fatalf("Retry-After = %q (%v), want positive integer seconds", rec2.Header().Get("Retry-After"), err)
	}

	// 3. A different client_id from the SAME source address is NOT blocked (401 invalid_client).
	assertErr(t, post("198.51.100.30", "", "grant_type=client_credentials&client_id=agent-b"),
		http.StatusUnauthorized, "invalid_client")

	// 4. The same client_id from a DIFFERENT source address is NOT blocked.
	assertErr(t, post("198.51.100.31", "", "grant_type=client_credentials&client_id=agent-a"),
		http.StatusUnauthorized, "invalid_client")

	// 5. Advancing the clock past the refill window lifts the block.
	now = now.Add(61 * time.Second)
	assertErr(t, post("198.51.100.30", "", "grant_type=client_credentials&client_id=agent-a"),
		http.StatusUnauthorized, "invalid_client")
}
