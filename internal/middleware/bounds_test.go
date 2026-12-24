package middleware

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/ericfitz/agentmesh/internal/opmeta"
)

// blockingReader yields 3 bytes, then records the size of the next read's
// buffer and fails it, standing in for a client that stalls.
type blockingReader struct {
	mu      sync.Mutex
	served  bool
	nextLen int
}

func (b *blockingReader) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.served {
		b.served = true
		return copy(p, "abc"), nil
	}
	b.nextLen = cap(p)
	return 0, io.ErrUnexpectedEOF
}

func TestBounds_BufferGrowsWithBytes(t *testing.T) {
	br := &blockingReader{}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", br)
	r.ContentLength = 16 << 20
	buf, err := readBody(r)
	if err == nil {
		t.Fatal("readBody succeeded on a failing reader")
	}
	if c := cap(buf); c >= 64<<10 {
		t.Errorf("buffer capacity %d, want under 64 KiB", c)
	}
	if br.nextLen == 0 || br.nextLen+3 >= 64<<10 {
		t.Errorf("buffer offered to the second read %d bytes, want under 64 KiB", br.nextLen)
	}
}

// TestWrappers_ResponseController: http.ResponseController still sets a read
// deadline through the access log's and the bound's writers.
func TestWrappers_ResponseController(t *testing.T) {
	errs := make(chan error, 1)
	probe := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		errs <- http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Minute))
	})
	h := BodyGuard(AccessLog(slog.New(slog.DiscardHandler))(DeclaredLength(1024)(probe)))
	srv := httptest.NewServer(h)
	defer srv.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if err := <-errs; err != nil {
		t.Errorf("SetReadDeadline through the wrappers: %v", err)
	}
}

// TestBounds_NoBodyNoDeadline: a request without a body, to an operation
// that takes one, sets no read deadline. On HTTP/1.1 a deadline would end
// the server's background read and cancel the request's context while the
// handler holds its response.
func TestBounds_NoBodyNoDeadline(t *testing.T) {
	const timeout = 100 * time.Millisecond
	op := &opmeta.Op{ID: "x", Method: "POST", Path: "/x", Spec: &openapi3.Operation{RequestBody: &openapi3.RequestBodyRef{}}}
	mux := http.NewServeMux()
	var canceled atomic.Bool
	mux.HandleFunc("POST /x", func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			canceled.Store(true)
		case <-time.After(4 * timeout):
		}
	})
	var h http.Handler = mux
	h = BodyRead(1024, timeout)(h)
	h = DeclaredLength(1024)(h)
	h = Operation(mux, map[string]*opmeta.Op{"POST /x": op})(h)
	h = BodyGuard(h)
	srv := httptest.NewServer(h)
	defer srv.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/x", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || canceled.Load() {
		t.Errorf("status %d, context canceled %v", resp.StatusCode, canceled.Load())
	}
}

// chainWithProbe builds BodyGuard, Operation, a probe that records
// BodyBytes after the rest of the chain answered, DeclaredLength, BodyRead.
func chainWithProbe(bound int64, timeout time.Duration, got *atomic.Int64) http.Handler {
	op := &opmeta.Op{ID: "x", Method: "POST", Path: "/x", Spec: &openapi3.Operation{RequestBody: &openapi3.RequestBodyRef{}}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /x", func(http.ResponseWriter, *http.Request) {})
	var h http.Handler = mux
	h = BodyRead(bound, timeout)(h)
	h = DeclaredLength(bound)(h)
	inner := h
	h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(w, r)
		got.Store(BodyBytes(r.Context()))
	})
	h = Operation(mux, map[string]*opmeta.Op{"POST /x": op})(h)
	return BodyGuard(h)
}

// TestBodyBytes_OnRefusal: the bytes consumed are counted on the source side
// of the bound and stay visible when the read fails.
func TestBodyBytes_OnRefusal(t *testing.T) {
	var got atomic.Int64
	h := chainWithProbe(1024, 150*time.Millisecond, &got)
	send := func(body io.Reader, length int64) int {
		got.Store(-1)
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/x", body)
		r.ContentLength = length
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	if code := send(strings.NewReader(strings.Repeat("x", 2000)), -1); code != 413 || got.Load() != 1025 {
		t.Errorf("overflow: status %d, BodyBytes %d, want 413 and 1025", code, got.Load())
	}
	if code := send(strings.NewReader(strings.Repeat("x", 2000)), 2000); code != 413 || got.Load() != 0 {
		t.Errorf("declared oversize: status %d, BodyBytes %d, want 413 and 0", code, got.Load())
	}
	// A deadline cut after 600 bytes, over a real connection.
	srv := httptest.NewServer(h)
	defer srv.Close()
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	go func() { _, _ = pw.Write([]byte(strings.Repeat("x", 600))) }()
	got.Store(-1)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/x", pr)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = 1000
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 400 || got.Load() != 600 {
		t.Errorf("deadline cut: status %d, BodyBytes %d, want 400 and 600", resp.StatusCode, got.Load())
	}
}

// TestRecover_AfterHeaders: a panic after the answer started aborts it.
func TestRecover_AfterHeaders(t *testing.T) {
	h := Recover(slog.New(slog.DiscardHandler))(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(200)
		panic("late")
	}))
	defer func() {
		if v := recover(); v != http.ErrAbortHandler { //nolint:errorlint // identity, as net/http compares it
			t.Errorf("recovered %v, want http.ErrAbortHandler", v)
		}
	}()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	t.Error("no panic")
}

// TestAccessLog_PanicAfterHeaders: the status already sent is logged as it
// is, marked as an internal error rather than left as a plain success.
func TestAccessLog_PanicAfterHeaders(t *testing.T) {
	var b strings.Builder
	quiet := slog.New(slog.DiscardHandler)
	h := AccessLog(NewLogger(&b, slog.LevelInfo))(Recover(quiet)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(200)
		panic("late")
	})))
	func() {
		defer func() { _ = recover() }()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	}()
	for _, want := range []string{`"status":200`, `"code":"internal"`, `"level":"error"`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("log %s lacks %s", b.String(), want)
		}
	}
}

// TestNotImplemented_NoOperation: a request with no operation is a routing
// bug, answered internal and never passed on.
func TestNotImplemented_NoOperation(t *testing.T) {
	h := NotImplemented(nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("passed on") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), `"code":"internal"`) {
		t.Errorf("status %d, body %s, want 500 internal", rec.Code, rec.Body)
	}
}

// TestNewLogger_Levels: levels between the four are mapped to them (log-02).
func TestNewLogger_Levels(t *testing.T) {
	var b strings.Builder
	lv := &slog.LevelVar{}
	lv.Set(-10)
	log := NewLogger(&b, lv)
	for _, l := range []slog.Level{-6, -4, 0, 2, 4, 6, 8, 12} {
		log.Log(t.Context(), l, "x")
	}
	want := []string{"debug", "debug", "info", "info", "warn", "warn", "error", "error"}
	lines := strings.Split(strings.TrimSpace(b.String()), "\n")
	if len(lines) != len(want) {
		t.Fatalf("%d lines, want %d: %s", len(lines), len(want), b.String())
	}
	for i, line := range lines {
		if !strings.Contains(line, `"level":"`+want[i]+`"`) {
			t.Errorf("line %d: %s, want level %s", i, line, want[i])
		}
	}
}

// TestBodyLimit: an OAuth endpoint reads the lower of 64 KiB and
// max_request_bytes; any other operation (and no operation) reads
// max_request_bytes.
func TestBodyLimit(t *testing.T) {
	oauth := &opmeta.Op{ID: "issueToken", AuthEndpoint: true, OAuth: true}
	other := &opmeta.Op{ID: "sendMessage"}
	for _, tc := range []struct {
		name string
		op   *opmeta.Op
		max  int64
		want int64
	}{
		{"oauth above", oauth, 1 << 20, OAuthBodyBytes},
		{"oauth below", oauth, 1024, 1024},
		{"oauth equal", oauth, OAuthBodyBytes, OAuthBodyBytes},
		{"other above", other, 1 << 20, 1 << 20},
		{"other below", other, 1024, 1024},
		{"no operation", nil, 1 << 20, 1 << 20},
	} {
		if got := BodyLimit(tc.op, tc.max); got != tc.want {
			t.Errorf("%s: BodyLimit = %d, want %d", tc.name, got, tc.want)
		}
	}
	if OAuthBodyBytes != 65536 {
		t.Errorf("OAuthBodyBytes = %d, want 65536", OAuthBodyBytes)
	}
}
