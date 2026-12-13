package httpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/handlerstest"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// expectClosedFast asserts the answer came within a second and the
// connection then closes within a second.
func expectClosedFast(t *testing.T, name string, a answer, start time.Time, conn interface {
	SetReadDeadline(time.Time) error
	Read([]byte) (int, error)
}) {
	t.Helper()
	if el := time.Since(start); el > time.Second {
		t.Errorf("%s: answered after %v", name, el)
	}
	if !a.Close {
		t.Errorf("%s: no Connection: close (status %d)", name, a.StatusCode)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("%s: connection not closed within 1 second: %v", name, err)
	}
}

// TestBounds_EarlyAnswersClose: every early answer with an unread body, on
// HTTP/1.1, carries Connection: close and closes at once.
func TestBounds_EarlyAnswersClose(t *testing.T) {
	ts := newTestServer(t)
	srv, _ := ts.Serve(h1)
	for _, tc := range []struct {
		head   string
		status int
	}{
		{"POST /nope HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 10", 404},
		{"POST /nope HTTP/1.1\r\nHost: 127.0.0.1\r\nTransfer-Encoding: chunked", 404},
		{"GET /livez/ HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 10", 404},
		{"HEAD /livez HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 10", 404},
		// An unimplemented operation, refused before its body is read
		// (issue #21): 501 with the token, 401 without.
		{"POST /v1/channels/1/memories HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer " + validToken + "\r\nContent-Length: 10", 501},
		{"POST /v1/channels/1/memories HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 10", 401},
	} {
		start := time.Now()
		a, _, conn := rawH1(t, srv, tc.head, nil)
		name := strings.SplitN(tc.head, "\r\n", 2)[0]
		if a.StatusCode != tc.status {
			t.Errorf("%s: status %d, want %d", name, a.StatusCode, tc.status)
		}
		expectClosedFast(t, name, a, start, conn)
	}
}

// TestRecover_UnreadBodyCloses: a panic answered while the body is unread
// closes an HTTP/1.1 connection at once (Task 15's security fix). Through
// the real chain a stub handler can no longer panic with the body unread (a
// body on a bodyless operation is refused, and every other body is read
// first), but a middleware before the body read, or an OAuth operation, can
// still reach this path. So it runs on a hand-built chain in production's
// order (BodyGuard, Recover, RequestID) over a handler that panics without
// reading the body, on the wire. New exposes no seam to panic before the body
// read, so the production order itself is pinned only by reading server.go.
func TestRecover_UnreadBodyCloses(t *testing.T) {
	var h http.Handler = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })
	h = middleware.RequestID(h)
	h = middleware.Recover(slog.New(slog.DiscardHandler))(h)
	h = middleware.BodyGuard(h)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	start := time.Now()
	a, b, conn := rawH1(t, srv, "POST /x HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 10", nil)
	checkProblem(t, a, b, 500, "internal")
	expectClosedFast(t, "panic", a, start, conn)
}

// TestBounds_H2RefusedStreamKeepsConnection: a 404 with an unread body
// resets only its stream; the connection serves the next request.
func TestBounds_H2RefusedStreamKeepsConnection(t *testing.T) {
	ts := newTestServer(t)
	srv, c := ts.Serve(h2)
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	go func() { _, _ = pw.Write([]byte("abc")) }()
	r := ts.NewRequest(srv.URL, "POST", "/nope", pr)
	r.ContentLength = 100
	resp, err := c.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	reused := false
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused }})
	r2 := ts.NewRequest(srv.URL, "GET", "/livez", nil).WithContext(ctx)
	resp2, err := c.Do(r2)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != 200 || !reused {
		t.Errorf("next request: status %d, connection reused %v", resp2.StatusCode, reused)
	}
}

// TestRule_log_03_Path: the access log holds the route template for a
// matched route, a fixed label otherwise, and never a path segment.
func TestRule_log_03_Path(t *testing.T) {
	ts := newTestServer(t)
	ts.ServeDirect(ts.NewRequest("", "POST", "/v1/channels/SENTINEL123/messages", strings.NewReader("{}")))
	ts.ServeDirect(ts.NewRequest("", "GET", "/v1/SENTINEL-route", nil))
	r := ts.NewRequest("", "GET", "/livez", nil)
	r.Method = "FROBSENTINEL"
	ts.ServeDirect(r)
	if strings.Contains(ts.Log.String(), "SENTINEL") {
		t.Fatalf("log holds a sentinel: %s", ts.Log.String())
	}
	lines := ts.Log.Lines(t)
	if len(lines) != 3 {
		t.Fatalf("lines %v", lines)
	}
	if lines[0]["path"] != "/v1/channels/{channel_id}/messages" || lines[0]["method"] != "POST" {
		t.Errorf("matched line %v", lines[0])
	}
	if lines[1]["path"] != "unmatched" || lines[2]["method"] != "other" || lines[2]["path"] != "unmatched" {
		t.Errorf("unmatched lines %v %v", lines[1], lines[2])
	}
}

type typedErrImpl struct {
	*handlerstest.Stub
	err error
}

func (e typedErrImpl) ListChannels(context.Context, api.ListChannelsRequestObject) (api.ListChannelsResponseObject, error) {
	return nil, e.err
}

// TestRule_api_12_Typed: a typed internal or unavailable problem never
// carries a detail other than the fixed texts, wrapped or not.
func TestRule_api_12_Typed(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		code   string
		detail string
	}{
		"internal":            {&problem.Error{Code: problem.Internal, Detail: "SENTINEL secret"}, "internal", problem.DetailInternal},
		"internal wrapped":    {fmt.Errorf("ctx: %w", &problem.Error{Code: problem.Internal, Detail: "SENTINEL secret"}), "internal", problem.DetailInternal},
		"unavailable":         {&problem.Error{Code: problem.Unavailable, Detail: "SENTINEL db.example:1521"}, "unavailable", problem.DetailStoreUnreachable},
		"unavailable wrapped": {fmt.Errorf("ctx: %w", &problem.Error{Code: problem.Unavailable, Detail: "SENTINEL"}), "unavailable", problem.DetailStoreUnreachable},
		"conflict wrapped":    {fmt.Errorf("ctx: %w", problem.New(problem.Conflict, "taken")), "conflict", "taken"},
	} {
		ts := newTestServer(t, func(d *Deps) { d.Impl = typedErrImpl{handlerstest.New(), tc.err} })
		rec := ts.ServeDirect(ts.NewRequest("", "GET", "/v1/channels", nil))
		p := recProblem(t, rec, problem.Status(problem.Code(tc.code)), tc.code)
		if p["detail"] != tc.detail || strings.Contains(rec.Body.String()+ts.Log.String(), "SENTINEL") {
			t.Errorf("%s: detail %v", name, p["detail"])
		}
	}
}

func TestNew_RefusesNilNow(t *testing.T) {
	d := newTestServer(t).Deps
	d.Now = nil
	if _, err := New(d); err == nil || !strings.Contains(err.Error(), "Now") {
		t.Fatalf("New without Now = %v", err)
	}
}

// TestRoutes_EveryOperationResolves: each operation's path, with its
// parameters filled in, resolves through the router to its own pattern.
func TestRoutes_EveryOperationResolves(t *testing.T) {
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	tab, err := opmeta.Load(doc)
	if err != nil {
		t.Fatal(err)
	}
	mux := newMux(handlerstest.New(), nil)
	param := regexp.MustCompile(`\{[^}]+\}`)
	for _, op := range tab.All() {
		r, err := http.NewRequestWithContext(t.Context(), op.Method, "http://x"+param.ReplaceAllString(op.Path, "1"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, pattern := mux.Handler(r); pattern != op.Method+" "+op.Path {
			t.Errorf("%s: pattern %q", op.ID, pattern)
		}
	}
}

// TestRule_api_60_ProblemLine: a problem's log line carries the response's id.
func TestRule_api_60_ProblemLine(t *testing.T) {
	ts := newTestServer(t)
	rec := ts.ServeDirect(ts.NewRequest("", "GET", "/v1/nope", nil))
	lines := ts.Log.Lines(t)
	if len(lines) != 1 || lines[0]["code"] != "not_found" || lines[0]["request_id"] != rec.Header().Get("X-Request-Id") {
		t.Errorf("lines %v, header %q", lines, rec.Header().Get("X-Request-Id"))
	}
}
