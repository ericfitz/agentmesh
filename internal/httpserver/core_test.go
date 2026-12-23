package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/handlerstest"
	"github.com/ericfitz/agentmesh/internal/middleware"
)

var requestIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// channelBody is a createChannel body of exactly n bytes (n >= 27).
func channelBody(n int) []byte {
	b := []byte(`{"kind":"chat","name":"a"`)
	b = append(b, bytes.Repeat([]byte(" "), n-len(b)-1)...)
	return append(b, '}')
}

// Test-local implementations, each embedding the stub.

type panicImpl struct{ *handlerstest.Stub }

func (panicImpl) ListChannels(context.Context, api.ListChannelsRequestObject) (api.ListChannelsResponseObject, error) {
	panic("boom")
}

type errImpl struct{ *handlerstest.Stub }

func (errImpl) ListChannels(context.Context, api.ListChannelsRequestObject) (api.ListChannelsResponseObject, error) {
	return nil, errors.New("dial tcp 10.1.2.3:5432: password=hunter2")
}

// captureImpl records BodyBytes and the decoded name for createChannel.
type captureImpl struct {
	*handlerstest.Stub
	mu    sync.Mutex
	bytes []int64
	names []string
}

func (c *captureImpl) CreateChannel(ctx context.Context, req api.CreateChannelRequestObject) (api.CreateChannelResponseObject, error) {
	c.mu.Lock()
	c.bytes = append(c.bytes, middleware.BodyBytes(ctx))
	c.names = append(c.names, req.Body.Name)
	c.mu.Unlock()
	return c.Stub.CreateChannel(ctx, req)
}

// holdImpl holds createChannel and listChannels for hold, recording whether
// the request's context was canceled meanwhile.
type holdImpl struct {
	*handlerstest.Stub
	hold     time.Duration
	canceled atomic.Int32
}

func (h *holdImpl) wait(ctx context.Context) {
	select {
	case <-ctx.Done():
		h.canceled.Add(1)
	case <-time.After(h.hold):
	}
}

func (h *holdImpl) CreateChannel(ctx context.Context, req api.CreateChannelRequestObject) (api.CreateChannelResponseObject, error) {
	h.wait(ctx)
	return h.Stub.CreateChannel(ctx, req)
}

func (h *holdImpl) ListChannels(ctx context.Context, req api.ListChannelsRequestObject) (api.ListChannelsResponseObject, error) {
	h.wait(ctx)
	return h.Stub.ListChannels(ctx, req)
}

// checkProblem asserts api-10's shape and returns the body.
func checkProblem(t *testing.T, resp answer, body []byte, status int, code string) map[string]any {
	t.Helper()
	if resp.StatusCode != status {
		t.Errorf("status %d, want %d (body %s)", resp.StatusCode, status, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type %q", ct)
	}
	p := decodeProblem(t, body)
	for _, k := range []string{"type", "title", "status", "code", "detail", "retryable", "request_id"} {
		if _, ok := p[k]; !ok {
			t.Errorf("problem lacks %s: %s", k, body)
		}
	}
	if p["type"] != "urn:agentmesh:problem:"+code || p["code"] != code || p["status"] != float64(resp.StatusCode) {
		t.Errorf("problem %v, want code %s", p, code)
	}
	if id := resp.Header.Get("X-Request-Id"); id == "" || p["request_id"] != id {
		t.Errorf("request_id %v, X-Request-Id %q", p["request_id"], id)
	}
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	var v any = p
	if err := doc.Components.Schemas["Problem"].Value.VisitJSON(v); err != nil {
		t.Errorf("problem does not validate against the Problem schema: %v", err)
	}
	return p
}

func recProblem(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	res := rec.Result()
	defer func() { _ = res.Body.Close() }()
	return checkProblem(t, answerOf(res), rec.Body.Bytes(), status, code)
}

func TestRule_api_10(t *testing.T) {
	t.Run("payload_too_large", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) { d.MaxRequestBytes = 1024 })
		rec := ts.ServeDirect(ts.NewRequest("", "POST", "/v1/channels", bytes.NewReader(channelBody(1025))))
		recProblem(t, rec, 413, "payload_too_large")
	})
	t.Run("panic", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) { d.Impl = panicImpl{handlerstest.New()} })
		rec := ts.ServeDirect(ts.NewRequest("", "GET", "/v1/channels", nil))
		recProblem(t, rec, 500, "internal")
	})
	t.Run("handler_error", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) { d.Impl = errImpl{handlerstest.New()} })
		rec := ts.ServeDirect(ts.NewRequest("", "GET", "/v1/channels", nil))
		recProblem(t, rec, 500, "internal")
	})
	t.Run("not_implemented", func(t *testing.T) {
		ts := newTestServer(t)
		rec := ts.ServeDirect(ts.NewRequest("", "GET", "/v1/info", nil))
		p := recProblem(t, rec, 501, "not_implemented")
		if p["detail"] != "The operation get_info is not implemented." {
			t.Errorf("detail %v", p["detail"])
		}
	})
	t.Run("bad_parameter", func(t *testing.T) {
		ts := newTestServer(t)
		rec := ts.ServeDirect(ts.NewRequest("", "GET", "/v1/channels?limit=abc", nil))
		recProblem(t, rec, 400, "validation")
	})
	t.Run("bad_body", func(t *testing.T) {
		ts := newTestServer(t)
		rec := ts.ServeDirect(ts.NewRequest("", "POST", "/v1/channels", strings.NewReader("{not json")))
		p := recProblem(t, rec, 400, "validation")
		if strings.Contains(p["detail"].(string), "not json") {
			t.Errorf("detail echoes the body: %v", p["detail"])
		}
	})
	t.Run("unknown_route", func(t *testing.T) {
		ts := newTestServer(t)
		srv, _ := ts.Serve(h1)
		for _, tc := range []struct{ method, path string }{
			{"GET", "/v1/nope"}, {"DELETE", "/livez"}, {"GET", "/v1/channels/"},
			{"GET", "//v1/info"}, {"GET", "/v1/../v1/info"}, {"HEAD", "/livez"},
		} {
			// Raw request lines, so the client does not clean the path.
			resp, body, _ := rawH1(t, srv, tc.method+" "+tc.path+" HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer "+validToken, nil)
			if tc.method == "HEAD" {
				if resp.StatusCode != 404 || resp.Header.Get("Content-Type") != "application/problem+json" {
					t.Errorf("HEAD /livez: %d %v", resp.StatusCode, resp.Header)
				}
				continue
			}
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				t.Errorf("%s %s redirected to %s", tc.method, tc.path, resp.Header.Get("Location"))
			}
			checkProblem(t, resp, body, 404, "not_found")
		}
	})
}

func TestImplemented_UnknownName(t *testing.T) {
	ts := newTestServer(t)
	d := ts.Deps
	d.Implemented = map[string]bool{"getLiveness": true, "frobnicate": true}
	if _, err := New(d); err == nil || !strings.Contains(err.Error(), "frobnicate") {
		t.Fatalf("New = %v, want an error naming frobnicate", err)
	}
	d.Implemented = map[string]bool{"get_liveness": true}
	if _, err := New(d); err == nil || !strings.Contains(err.Error(), "get_liveness") {
		t.Fatalf("New = %v, want an error naming get_liveness", err)
	}
}

func TestNew_RefusesMissingDeps(t *testing.T) {
	ts := newTestServer(t)
	for name, mod := range map[string]func(*Deps){
		"Log":             func(d *Deps) { d.Log = nil },
		"Impl":            func(d *Deps) { d.Impl = nil },
		"MaxRequestBytes": func(d *Deps) { d.MaxRequestBytes = 0 },
		"BodyReadTimeout": func(d *Deps) { d.BodyReadTimeout = -time.Second },
	} {
		d := ts.Deps
		mod(&d)
		if _, err := New(d); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("New without %s = %v, want an error naming it", name, err)
		}
	}
}

func TestRule_api_12(t *testing.T) {
	ts := newTestServer(t, func(d *Deps) { d.Impl = errImpl{handlerstest.New()} })
	rec := ts.ServeDirect(ts.NewRequest("", "GET", "/v1/channels", nil))
	p := recProblem(t, rec, 500, "internal")
	if p["detail"] != "An internal error occurred." {
		t.Errorf("detail %v", p["detail"])
	}
	for _, s := range []string{"10.1.2.3", "hunter2"} {
		if strings.Contains(rec.Body.String(), s) {
			t.Errorf("body holds %s", s)
		}
		if strings.Contains(ts.Log.String(), s) {
			t.Errorf("log holds %s", s)
		}
	}
}

func TestRule_api_20(t *testing.T) {
	const bound = 1024
	for _, p := range protos {
		t.Run(p.String(), func(t *testing.T) {
			capture := &captureImpl{Stub: handlerstest.New()}
			ts := newTestServer(t, func(d *Deps) { d.MaxRequestBytes = bound; d.Impl = capture })
			srv, c := ts.Serve(p)
			do := func(body io.Reader, length int64) (answer, []byte) {
				t.Helper()
				r := ts.NewRequest(srv.URL, "POST", "/v1/channels", body)
				r.ContentLength = length
				resp, err := c.Do(r)
				if err != nil {
					t.Fatalf("do: %v", err)
				}
				defer func() { _ = resp.Body.Close() }()
				b, _ := io.ReadAll(resp.Body)
				return answerOf(resp), b
			}
			undeclared := func(r io.Reader) io.Reader { return io.MultiReader(r) }

			// Declared 1025: refused at once.
			if p == h1 {
				resp, b, _ := rawH1(t, srv, "POST /v1/channels HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer "+validToken+"\r\nContent-Type: application/json\r\nContent-Length: 1025", nil)
				checkProblem(t, resp, b, 413, "payload_too_large")
			} else {
				resp, b := do(bytes.NewReader(channelBody(bound+1)), bound+1)
				checkProblem(t, resp, b, 413, "payload_too_large")
			}
			// Undeclared 1025 and 10 MiB: 413, the handler never ran.
			for _, n := range []int64{bound + 1, 10 << 20} {
				if p == h1 {
					head := "POST /v1/channels HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer " + validToken + "\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked"
					resp, b, _ := rawH1(t, srv, head, chunked(&countingReader{n: n}))
					checkProblem(t, resp, b, 413, "payload_too_large")
				} else {
					resp, b := do(undeclared(&countingReader{n: n}), -1)
					checkProblem(t, resp, b, 413, "payload_too_large")
				}
			}
			if calls := capture.CallsOf("createChannel"); len(calls) != 0 {
				t.Errorf("handler ran %d times for oversized bodies", len(calls))
			}
			capture.mu.Lock()
			if len(capture.bytes) != 0 {
				t.Errorf("capture ran for oversized bodies")
			}
			capture.mu.Unlock()
			// Undeclared and declared 1024: reach the handler, BodyBytes 1024.
			for _, declared := range []bool{false, true} {
				var body io.Reader = bytes.NewReader(channelBody(bound))
				length := int64(bound)
				if !declared {
					body, length = undeclared(body), -1
				}
				resp, b := do(body, length)
				if resp.StatusCode != 201 {
					t.Fatalf("declared=%v: status %d body %s", declared, resp.StatusCode, b)
				}
			}
			capture.mu.Lock()
			defer capture.mu.Unlock()
			if len(capture.bytes) != 2 || capture.bytes[0] != bound || capture.bytes[1] != bound ||
				capture.names[0] != "a" || capture.names[1] != "a" {
				t.Errorf("handler saw BodyBytes %v names %v", capture.bytes, capture.names)
			}
		})
	}
	t.Run("counting", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) { d.MaxRequestBytes = bound })
		declared := &countingReader{n: bound + 1}
		r := ts.NewRequest("", "POST", "/v1/channels", declared)
		r.ContentLength = bound + 1
		recProblem(t, ts.ServeDirect(r), 413, "payload_too_large")
		if declared.Count() != 0 {
			t.Errorf("declared oversize read %d bytes, want 0", declared.Count())
		}
		endless := &countingReader{n: 10 << 20}
		r = ts.NewRequest("", "POST", "/v1/channels", endless)
		r.ContentLength = -1
		recProblem(t, ts.ServeDirect(r), 413, "payload_too_large")
		if endless.Count() > bound+1 {
			t.Errorf("undeclared 10 MiB read %d bytes, want at most %d", endless.Count(), bound+1)
		}
	})
}

// chunked encodes r with HTTP/1.1 chunked transfer coding, in 4 KiB chunks.
func chunked(r io.Reader) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				if _, werr := pw.Write(append([]byte(strconv.FormatInt(int64(n), 16)+"\r\n"), append(buf[:n:n], '\r', '\n')...)); werr != nil {
					return
				}
			}
			if err != nil {
				_, _ = io.WriteString(pw, "0\r\n\r\n")
				_ = pw.Close()
				return
			}
		}
	}()
	return pr
}

const slowTimeout = 200 * time.Millisecond

func TestBounds_SlowBody(t *testing.T) {
	for _, p := range protos {
		t.Run(p.String(), func(t *testing.T) {
			ts := newTestServer(t, func(d *Deps) { d.BodyReadTimeout = slowTimeout })
			srv, c := ts.Serve(p)
			start := time.Now()
			if p == h1 {
				head := "POST /v1/channels HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer " + validToken + "\r\nContent-Type: application/json\r\nContent-Length: 100"
				resp, b, conn := rawH1(t, srv, head, strings.NewReader("{\"n"))
				pr := checkProblem(t, resp, b, 400, "validation")
				if pr["detail"] != "request body could not be read" {
					t.Errorf("detail %v", pr["detail"])
				}
				_ = conn.SetReadDeadline(time.Now().Add(time.Second))
				if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
					t.Errorf("connection not closed: %v", err)
				}
			} else {
				pr, pw := io.Pipe()
				t.Cleanup(func() { _ = pw.Close() })
				go func() { _, _ = pw.Write([]byte("{\"n")) }()
				r := ts.NewRequest(srv.URL, "POST", "/v1/channels", pr)
				r.ContentLength = 100
				resp, err := c.Do(r)
				if err != nil {
					t.Fatal(err)
				}
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				p := checkProblem(t, answerOf(resp), b, 400, "validation")
				if p["detail"] != "request body could not be read" {
					t.Errorf("detail %v", p["detail"])
				}
				// The stream is closed: the client stops taking the body.
				done := make(chan error, 1)
				go func() { _, err := pw.Write([]byte("more")); done <- err }()
				select {
				case err := <-done:
					if err == nil {
						t.Error("the stream still takes the body")
					}
				case <-time.After(time.Second):
					t.Error("the stream is not closed within 1 second")
				}
			}
			if el := time.Since(start); el > time.Second+slowTimeout {
				t.Errorf("answered and closed after %v", el)
			}
			if calls := ts.Stub.CallsOf("createChannel"); len(calls) != 0 {
				t.Error("the handler ran")
			}
		})
	}
}

func TestBounds_DeadlineCleared(t *testing.T) {
	for _, p := range protos {
		t.Run(p.String(), func(t *testing.T) {
			hold := &holdImpl{Stub: handlerstest.New(), hold: 4 * slowTimeout}
			ts := newTestServer(t, func(d *Deps) { d.BodyReadTimeout = slowTimeout; d.Impl = hold })
			srv, c := ts.Serve(p)
			for _, r := range []*http.Request{
				ts.NewRequest(srv.URL, "POST", "/v1/channels", bytes.NewReader(channelBody(64))),
				ts.NewRequest(srv.URL, "GET", "/v1/channels", nil),
			} {
				resp, err := c.Do(r)
				if err != nil {
					t.Fatalf("%s %s: %v", r.Method, r.URL.Path, err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode/100 != 2 {
					t.Errorf("%s %s: status %d", r.Method, r.URL.Path, resp.StatusCode)
				}
			}
			if n := hold.canceled.Load(); n != 0 {
				t.Errorf("%d handler contexts were canceled", n)
			}
		})
	}
}

func TestBounds_UnreadBodyCloses(t *testing.T) {
	ts := newTestServer(t, func(d *Deps) { d.MaxRequestBytes = 1024 })
	srv, _ := ts.Serve(h1)
	resp, _, conn := rawH1(t, srv, "POST /v1/channels HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer "+validToken+"\r\nContent-Type: application/json\r\nContent-Length: 1025", nil)
	if resp.StatusCode != 413 || !resp.Close {
		t.Errorf("declared oversize: status %d, Connection %q", resp.StatusCode, resp.Header.Get("Connection"))
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("declared oversize: connection not closed within 1 second: %v", err)
	}
	body := channelBody(64)
	resp, _, _ = rawH1(t, srv, "POST /v1/channels HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer "+validToken+"\r\nContent-Type: application/json\r\nContent-Length: 64", bytes.NewReader(body))
	if resp.StatusCode != 201 || resp.Close {
		t.Errorf("read body: status %d, Connection %q", resp.StatusCode, resp.Header.Get("Connection"))
	}
	resp, _, _ = rawH1(t, srv, "GET /v1/channels HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer "+validToken, nil)
	if resp.StatusCode != 200 || resp.Close {
		t.Errorf("no body: status %d, Connection %q", resp.StatusCode, resp.Header.Get("Connection"))
	}
	// http.ResponseController still sets a read deadline through the
	// wrappers: TestWrappers_ResponseController (middleware).
}

func TestRule_api_60(t *testing.T) {
	ts := newTestServer(t)
	get := func(vals ...string) (*httptest.ResponseRecorder, string) {
		t.Helper()
		r := ts.NewRequest("", "GET", "/v1/nope", nil)
		for _, v := range vals {
			r.Header.Add("X-Request-Id", v)
		}
		rec := ts.ServeDirect(r)
		id := rec.Header().Get("X-Request-Id")
		if !requestIDPattern.MatchString(id) {
			t.Errorf("X-Request-Id %q does not match the pattern", id)
		}
		p := decodeProblem(t, rec.Body.Bytes())
		if p["request_id"] != id {
			t.Errorf("problem request_id %v, header %q", p["request_id"], id)
		}
		return rec, id
	}
	_, a := get()
	_, b := get()
	if a == b {
		t.Error("two requests got the same generated id")
	}
	const good = "3f2a9c1e-7b4d-4e8a-9c2f-5d6e7f8a9b0c"
	for _, keep := range []string{good, "00000000-0000-0000-0000-000000000000"} {
		if _, id := get(keep); id != keep {
			t.Errorf("valid id %q echoed as %q", keep, id)
		}
	}
	for name, vals := range map[string][]string{
		"old shape":    {"req-7f3a"},
		"uppercase":    {strings.ToUpper(good)},
		"braces":       {"{" + good + "}"},
		"urn prefix":   {"urn:uuid:" + good},
		"no hyphens":   {strings.ReplaceAll(good, "-", "")},
		"one short":    {good[:35]},
		"one long":     {good + "a"},
		"credential":   {"amtok_" + strings.Repeat("a", 30)},
		"empty":        {""},
		"two lines":    {good, "4f2a9c1e-7b4d-4e8a-9c2f-5d6e7f8a9b0c"},
		"two same":     {good, good},
		"comma joined": {good + ",4f2a9c1e-7b4d-4e8a-9c2f-5d6e7f8a9b0c"},
		"tab inside":   {good[:8] + "\t" + good[9:]},
		"tab appended": {good + "\t"},
		"arabic digit": {"\u0661" + good[2:]}, // 36 bytes: refused by the byte check
		"fullwidth":    {"\uff13" + good[3:]}, // 36 bytes: refused by the byte check
		"non-hex char": {strings.Replace(good, "3f", "zz", 1)},
	} {
		_, id := get(vals...)
		for _, v := range vals {
			if id == v {
				t.Errorf("%s: id %q kept", name, id)
			}
		}
		if id[14] != '4' || !strings.ContainsRune("89ab", rune(id[19])) {
			t.Errorf("%s: replacement %q is not a version 4 UUID", name, id)
		}
	}
	seen := map[string]bool{}
	for range 50 {
		_, id := get()
		if seen[id] {
			t.Errorf("server-made id %q repeated", id)
		}
		seen[id] = true
	}
	// Every line's request_id equals the header of its response.
	ts2 := newTestServer(t)
	rec := ts2.ServeDirect(ts2.NewRequest("", "GET", "/livez", nil, withHeader("X-Request-Id", good)))
	lines := ts2.Log.Lines(t)
	if len(lines) != 1 || lines[0]["request_id"] != rec.Header().Get("X-Request-Id") || lines[0]["request_id"] != good {
		t.Errorf("log lines %v", lines)
	}
}

// TestRule_api_60_ReplacementAgrees: when the id is replaced, the response
// header, the problem body and the log line carry the same replacement, and a
// malformed id never reaches the log.
func TestRule_api_60_ReplacementAgrees(t *testing.T) {
	const marker = "MARKER-zz9"
	for name, vals := range map[string][]string{
		"two valid lines": {"3f2a9c1e-7b4d-4e8a-9c2f-5d6e7f8a9b0c", "4f2a9c1e-7b4d-4e8a-9c2f-5d6e7f8a9b0c"},
		"marker":          {marker},
	} {
		ts := newTestServer(t)
		r := ts.NewRequest("", "GET", "/v1/nope", nil)
		for _, v := range vals {
			r.Header.Add("X-Request-Id", v)
		}
		rec := ts.ServeDirect(r)
		id := rec.Header().Get("X-Request-Id")
		for _, v := range vals {
			if id == v {
				t.Errorf("%s: id %q kept", name, id)
			}
		}
		if !requestIDPattern.MatchString(id) {
			t.Errorf("%s: id %q is not a UUID", name, id)
		}
		if p := decodeProblem(t, rec.Body.Bytes()); p["request_id"] != id {
			t.Errorf("%s: problem request_id %v, header %q", name, p["request_id"], id)
		}
		lines := ts.Log.Lines(t)
		if len(lines) != 1 || lines[0]["request_id"] != id {
			t.Errorf("%s: log lines %v, header %q", name, lines, id)
		}
		if b, _ := json.Marshal(lines); strings.Contains(string(b), marker) {
			t.Errorf("%s: marker reached the log: %s", name, b)
		}
	}
}

func TestRule_health_01(t *testing.T) {
	ts := newTestServer(t)
	for _, p := range protos {
		srv, c := ts.Serve(p)
		resp, err := c.Do(ts.NewRequest(srv.URL, "GET", "/livez", nil, withoutToken()))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || len(b) != 0 {
			t.Errorf("%s: status %d body %q", p, resp.StatusCode, b)
		}
	}
}

// TestBounds_BodylessOperation: a body sent to an operation that takes none
// is refused with validation (api-05; Task 17 fix round 1) without being
// read, and an HTTP/1.1 connection closes at once.
func TestBounds_BodylessOperation(t *testing.T) {
	ts := newTestServer(t, func(d *Deps) { d.MaxRequestBytes = 1024 })
	// HTTP/1.1, chunked body that never ends.
	srv, _ := ts.Serve(h1)
	start := time.Now()
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	go func() { _, _ = io.WriteString(pw, "5\r\nhello\r\n") }()
	resp, _, _ := rawH1(t, srv, "GET /livez HTTP/1.1\r\nHost: 127.0.0.1\r\nTransfer-Encoding: chunked", pr)
	if resp.StatusCode != 400 || !resp.Close || time.Since(start) > time.Second {
		t.Errorf("h1 chunked: status %d Connection %q after %v", resp.StatusCode, resp.Header.Get("Connection"), time.Since(start))
	}
	resp, _, _ = rawH1(t, srv, "GET /livez HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 4096", nil)
	if resp.StatusCode != 400 || !resp.Close {
		t.Errorf("h1 declared over the bound: status %d", resp.StatusCode)
	}
	// HTTP/2, a body that never ends.
	srv2, c2 := ts.Serve(h2)
	pr2, pw2 := io.Pipe()
	t.Cleanup(func() { _ = pw2.Close() })
	go func() { _, _ = pw2.Write([]byte("hello")) }()
	r := ts.NewRequest(srv2.URL, "GET", "/livez", pr2)
	r.ContentLength = -1
	start = time.Now()
	resp2, err := c2.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != 400 || time.Since(start) > time.Second {
		t.Errorf("h2: status %d after %v", resp2.StatusCode, time.Since(start))
	}
	r = ts.NewRequest(srv2.URL, "GET", "/livez", &countingReader{n: 4096})
	r.ContentLength = 4096
	resp2, err = c2.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != 400 {
		t.Errorf("h2 declared over the bound: status %d", resp2.StatusCode)
	}
	// Straight to the chain: zero bytes read.
	for _, length := range []int64{-1, 4096} {
		cr := &countingReader{n: 4096}
		r := ts.NewRequest("", "GET", "/livez", cr)
		r.ContentLength = length
		rec := ts.ServeDirect(r)
		if rec.Code != 400 || cr.Count() != 0 {
			t.Errorf("length %d: status %d, read %d bytes", length, rec.Code, cr.Count())
		}
	}
}

var logTime = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$`)

func TestRule_log_02(t *testing.T) {
	ts := newTestServer(t)
	ts.ServeDirect(ts.NewRequest("", "GET", "/v1/nope", nil))
	ts.ServeDirect(ts.NewRequest("", "GET", "/livez", nil))
	lines := ts.Log.Lines(t)
	if len(lines) != 2 {
		t.Fatalf("%d log lines, want 2: %s", len(lines), ts.Log.String())
	}
	for _, l := range lines {
		tm, _ := l["time"].(string)
		if !logTime.MatchString(tm) {
			t.Errorf("time %q", tm)
		}
		if l["level"] != "info" || l["msg"] == nil || l["request_id"] == nil {
			t.Errorf("line %v", l)
		}
	}
	if lines[0]["code"] != "not_found" || lines[0]["status"] != float64(404) {
		t.Errorf("problem line %v", lines[0])
	}
	if _, ok := lines[1]["code"]; ok || lines[1]["operation"] != "get_liveness" {
		t.Errorf("success line %v", lines[1])
	}
	// A server fault logs at error.
	ts = newTestServer(t, func(d *Deps) { d.Impl = errImpl{handlerstest.New()} })
	ts.ServeDirect(ts.NewRequest("", "GET", "/v1/channels", nil))
	found := false
	for _, l := range ts.Log.Lines(t) {
		if l["msg"] == "request" {
			found = l["level"] == "error" && l["code"] == "internal" && l["operation"] == "list_channels"
		}
	}
	if !found {
		t.Errorf("no error-level request line with code internal: %s", ts.Log.String())
	}
}

func TestRule_log_03(t *testing.T) {
	const tok = "amtok_SENTINELSENTINELSENTINELSENTINELSENTINEL123"
	if len(tok) != 49 {
		t.Fatalf("token is %d bytes", len(tok))
	}
	ts := newTestServer(t)
	ts.Level.Set(slog.LevelDebug)
	for _, path := range []string{"/v1/channels", "/v1/channels/1/messages", "/v1/nope"} {
		r := ts.NewRequest("", "POST", path+"?access_token="+tok, strings.NewReader(`{"kind":"chat","name":"SENTINEL-content","content":"SENTINEL-content"}`),
			withHeader("Authorization", "Bearer "+tok))
		ts.ServeDirect(r)
	}
	out := ts.Log.String()
	if strings.Contains(out, "SENTINEL") || strings.Contains(out, "access_token") {
		t.Errorf("log holds a sentinel: %s", out)
	}
	lines := ts.Log.Lines(t)
	if len(lines) != 3 || lines[0]["method"] != "POST" || lines[0]["path"] != "/v1/channels" {
		t.Errorf("lines %v", lines)
	}
}

func TestRecover(t *testing.T) {
	ts := newTestServer(t, func(d *Deps) { d.Impl = panicImpl{handlerstest.New()} })
	srv, c := ts.Serve(h1)
	resp, err := c.Do(ts.NewRequest(srv.URL, "GET", "/v1/channels", nil))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	checkProblem(t, answerOf(resp), b, 500, "internal")
	resp, err = c.Do(ts.NewRequest(srv.URL, "GET", "/livez", nil))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("next request: %d", resp.StatusCode)
	}
	if strings.Contains(ts.Log.String(), "boom") {
		t.Errorf("log holds the panic value: %s", ts.Log.String())
	}
}
