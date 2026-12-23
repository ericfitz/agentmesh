package httpserver

// The shared test server of the HTTP tests of Tasks 15 to 19.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/handlers/handlerstest"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/store/pg"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

// validToken is one fixed, well-formed server token (amtok_ and 43 base64url
// characters). The helper's fake authenticator maps it to alice.
const validToken = "amtok_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

// alice is validToken's identity.
var alice = access.NewPrincipal(1, "alice", access.Agent, false, nil, time.Time{})

// tokenN is a well-formed server token numbered n, distinct from validToken.
func tokenN(n int) string { return fmt.Sprintf("amtok_%043d", n) }

// fakeAuth is the helper's authenticator: it maps the hashes of the tokens
// it was given to identities and counts its Lookup calls and the calls in
// flight. A hook registered for a token takes over its Lookup (to block,
// fail or see the cancellation).
type fakeAuth struct {
	mu                  sync.Mutex
	byHash              map[string]access.Principal
	hooks               map[string]func(context.Context) (access.Principal, error)
	calls               int
	inFlight, maxFlight int
}

func newFakeAuth() *fakeAuth {
	f := &fakeAuth{byHash: map[string]access.Principal{}, hooks: map[string]func(context.Context) (access.Principal, error){}}
	f.Add(validToken, alice)
	return f
}

// Add makes raw a valid token of p.
func (f *fakeAuth) Add(raw string, p access.Principal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byHash[credential.Hash(raw)] = p
}

// Hook makes fn answer raw's Lookup.
func (f *fakeAuth) Hook(raw string, fn func(context.Context) (access.Principal, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hooks[credential.Hash(raw)] = fn
}

func (f *fakeAuth) Lookup(ctx context.Context, hash string) (access.Principal, error) {
	f.mu.Lock()
	f.calls++
	f.inFlight++
	f.maxFlight = max(f.maxFlight, f.inFlight)
	hook := f.hooks[hash]
	p, ok := f.byHash[hash]
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()
	if hook != nil {
		return hook(ctx)
	}
	if ok {
		return p, nil
	}
	return access.Principal{}, tokens.ErrNotFound
}

// InFlight returns the calls in flight now and the most ever in flight.
func (f *fakeAuth) InFlight() (now, most int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inFlight, f.maxFlight
}

// Calls returns the number of Lookup calls so far.
func (f *fakeAuth) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// proto selects the protocol of a started test server.
type proto int

const (
	h1 proto = iota // HTTP/1.1, plain
	h2              // HTTP/2 over TLS
)

func (p proto) String() string {
	if p == h2 {
		return "h2"
	}
	return "h1"
}

var protos = []proto{h1, h2}

// logBuffer is a concurrency-safe log sink.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Lines returns each log line decoded; a line that is not one JSON object fails t.
func (b *logBuffer) Lines(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(b.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not one JSON object: %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

// testServer is a server built by httpserver.New around the stub.
type testServer struct {
	t       *testing.T
	Deps    Deps
	Handler http.Handler
	Stub    *handlerstest.Stub
	Auth    *fakeAuth
	Log     *logBuffer
	Level   *slog.LevelVar
}

// newTestServer builds Deps around a new stub and the fake authenticator
// (bound 1 MiB, the default body timeout and limits, log level info),
// applies mods, and builds the handler.
func newTestServer(t *testing.T, mods ...func(*Deps)) *testServer {
	t.Helper()
	ts := &testServer{t: t, Stub: handlerstest.New(), Auth: newFakeAuth(), Log: &logBuffer{}, Level: &slog.LevelVar{}}
	ts.Deps = Deps{
		Log:             middleware.NewLogger(ts.Log, ts.Level),
		Impl:            ts.Stub,
		Implemented:     handlerstest.Implemented,
		Auth:            ts.Auth,
		StoreClass:      pg.Dialect{}.Classify,
		AuthLookups:     8,
		MaxRequestBytes: 1 << 20,
		Now:             time.Now,
	}
	for _, m := range mods {
		m(&ts.Deps)
	}
	h, err := New(ts.Deps)
	if err != nil {
		t.Fatalf("httpserver.New: %v", err)
	}
	ts.Handler = h
	return ts
}

// Serve starts an httptest server for p, closed when the test ends, and
// returns it with a client for it.
func (ts *testServer) Serve(p proto) (*httptest.Server, *http.Client) {
	ts.t.Helper()
	srv := httptest.NewUnstartedServer(ts.Handler)
	if p == h2 {
		srv.EnableHTTP2 = true
		srv.StartTLS()
	} else {
		srv.Start()
	}
	ts.t.Cleanup(srv.Close)
	c := srv.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return srv, c
}

// reqOpt changes a request built by NewRequest.
type reqOpt func(*http.Request)

// withoutToken sends no Authorization header.
func withoutToken() reqOpt { return func(r *http.Request) { r.Header.Del("Authorization") } }

// withHeader sets a header.
func withHeader(k, v string) reqOpt { return func(r *http.Request) { r.Header.Set(k, v) } }

// NewRequest builds a request for base+target (base is a started server's
// URL, or "" for a request served straight to the handler) carrying
// Authorization: Bearer validToken unless withoutToken is given.
func (ts *testServer) NewRequest(base, method, target string, body io.Reader, opts ...reqOpt) *http.Request {
	ts.t.Helper()
	var r *http.Request
	if base == "" {
		r = httptest.NewRequestWithContext(ts.t.Context(), method, target, body)
		// An unclassified listener fails closed (api-35): a direct request
		// carries a loopback Host, as one from a client on the listener does.
		r.Host = "127.0.0.1:8420"
	} else {
		var err error
		r, err = http.NewRequestWithContext(ts.t.Context(), method, base+target, body)
		if err != nil {
			ts.t.Fatal(err)
		}
	}
	r.Header.Set("Authorization", "Bearer "+validToken)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	for _, o := range opts {
		o(r)
	}
	return r
}

// ServeDirect serves r straight to the handler and returns the recorder.
func (ts *testServer) ServeDirect(r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	ts.Handler.ServeHTTP(rec, r)
	return rec
}

// rawH1 sends head (request line and headers, without the blank line) and
// then body, in the background, over a new TCP connection to srv, and reads
// one response and its body. Body write errors are ignored: the server may
// answer and close before the body is sent. The connection stays open for
// the caller and is closed when the test ends.
func rawH1(t *testing.T, srv *httptest.Server, head string, body io.Reader) (answer, []byte, net.Conn) {
	t.Helper()
	var d net.Dialer
	conn, err := d.DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := io.WriteString(conn, head+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	if body != nil {
		if c, ok := body.(io.Closer); ok {
			t.Cleanup(func() { _ = c.Close() }) // ends a producer such as chunked's goroutine
		}
		go func() { _, _ = io.Copy(conn, body) }()
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: strings.Fields(head)[0]})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return answerOf(resp), b, conn
}

// answer is what a test reads of a response whose body is already read and closed.
type answer struct {
	StatusCode int
	Header     http.Header
	Close      bool
}

func answerOf(r *http.Response) answer {
	return answer{StatusCode: r.StatusCode, Header: r.Header, Close: r.Close}
}

// countingReader counts the bytes read from it; it yields n bytes of 'x'
// (n < 0: without end).
type countingReader struct {
	mu   sync.Mutex
	n    int64
	read int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n >= 0 && c.read >= c.n {
		return 0, io.EOF
	}
	k := int64(len(p))
	if c.n >= 0 && k > c.n-c.read {
		k = c.n - c.read
	}
	for i := range k {
		p[i] = 'x'
	}
	c.read += k
	return int(k), nil
}

func (c *countingReader) Count() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.read
}

// decodeProblem decodes a problem body, failing t when it is not JSON.
func decodeProblem(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("body is not JSON: %q: %v", b, err)
	}
	return m
}
