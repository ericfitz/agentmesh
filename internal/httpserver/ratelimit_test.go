package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/ratelimit"
)

var fixedInstant = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// fixedNow is a clock that never moves.
func fixedNow() time.Time { return fixedInstant }

// manualClock is a clock a test moves.
type manualClock struct{ t time.Time }

func (c *manualClock) Now() time.Time { return c.t }

func xs(n int) *strings.Reader { return strings.NewReader(strings.Repeat("x", n)) }

func TestRule_api_30(t *testing.T) {
	t.Run("requests", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) { d.Limits.RequestsPerMinute = 3; d.Now = fixedNow })
		second := tokenN(2)
		ts.Auth.Add(second, alice)
		bob := tokenN(3)
		ts.Auth.Add(bob, access.NewPrincipal(2, "bob", access.Agent, false, nil, time.Time{}))
		for i, tok := range []string{validToken, second, validToken} {
			if rec := ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+tok))); rec.Code != 200 {
				t.Fatalf("request %d: %d", i+1, rec.Code)
			}
		}
		rec := ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+second)))
		if rec.Code != 429 || codeOf(t, rec) != "rate_limited" {
			t.Fatalf("4th: %d %s", rec.Code, rec.Body)
		}
		if rec := ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+bob))); rec.Code != 200 {
			t.Errorf("identity B: %d", rec.Code)
		}
		health := concretePath(opByID(t, "getHealth"))
		for range 10 {
			if rec := ts.ServeDirect(ts.NewRequest("", "GET", "/livez", nil)); rec.Code != 200 {
				t.Errorf("livez: %d", rec.Code)
			}
			if rec := ts.ServeDirect(ts.NewRequest("", "GET", health, nil)); rec.Code != 501 {
				t.Errorf("getHealth: %d", rec.Code)
			}
		}
	})

	t.Run("write_bytes", func(t *testing.T) {
		limited := func(d *Deps) { d.Limits.WriteBytesPerMinute = 2048; d.MaxRequestBytes = 2048; d.Now = fixedNow }
		is429 := func(ts *testServer, target string, body interface{ Read([]byte) (int, error) }, opts ...reqOpt) bool {
			return ts.ServeDirect(ts.NewRequest("", "POST", target, body, opts...)).Code == 429
		}
		// threeWrites sends three 1024-byte bodies and reports whether only the third was refused.
		threeWrites := func(ts *testServer, mk func() interface{ Read([]byte) (int, error) }) bool {
			var got []bool
			for range 3 {
				got = append(got, is429(ts, pathMessages, mk()))
			}
			return !got[0] && !got[1] && got[2]
		}
		declared := func() interface{ Read([]byte) (int, error) } { return xs(1024) }
		ts := newTestServer(t, limited)
		if !threeWrites(ts, declared) {
			t.Error("declared: want pass, pass, 429")
		}
		ts = newTestServer(t, limited)
		if !threeWrites(ts, func() interface{ Read([]byte) (int, error) } { return &countingReader{n: 1024} }) {
			t.Error("undeclared: want pass, pass, 429")
		}
		ts = newTestServer(t, limited)
		memory := concretePath(opByID(t, "createMemory"))
		for range 3 {
			if is429(ts, pathChannels, xs(1024)) || is429(ts, pathMessages, xs(1024), withoutToken()) || is429(ts, memory, xs(1024)) {
				t.Error("a request outside the charge answered 429")
			}
		}
		if !threeWrites(ts, declared) {
			t.Error("after uncharged requests: want pass, pass, 429")
		}
	})

	t.Run("request_limit_not_charged", func(t *testing.T) {
		clk := &manualClock{t: fixedInstant}
		ts := newTestServer(t, func(d *Deps) {
			d.Limits.RequestsPerMinute = 60
			d.Limits.WriteBytesPerMinute = 6000 // 100 a second
			d.MaxRequestBytes = 6000
			d.Now = clk.Now
		})
		for range 59 {
			ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil))
		}
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(5900))); rec.Code == 429 {
			t.Fatal("5900 bytes refused")
		}
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(100))); rec.Code != 429 || ts.Stub.CallsOf("sendMessage") != nil {
			t.Fatalf("over the request limit: %d", rec.Code)
		}
		clk.t = clk.t.Add(time.Second) // one request and 100 bytes: 200 left unless the refusal was charged
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(200))); rec.Code == 429 {
			t.Error("the request limit's refusal was charged")
		}
	})

	t.Run("charged_as_read", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) { d.Limits.WriteBytesPerMinute = 2048; d.MaxRequestBytes = 1024; d.Now = fixedNow })
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, &countingReader{n: 2000})); rec.Code != 413 {
			t.Fatalf("2000 chunked: %d, want 413", rec.Code)
		}
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(1023))); rec.Code == 429 {
			t.Error("1023 bytes refused: the overflow was charged more than 1025")
		}
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(1))); rec.Code != 429 {
			t.Errorf("1 more byte: %d, want 429 (the overflow charged 1025)", rec.Code)
		}
	})

	t.Run("overflow_drains", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) { d.Limits.WriteBytesPerMinute = 2048; d.MaxRequestBytes = 1024; d.Now = fixedNow })
		ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(1024)))
		ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(1))) // 1023 left
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, &countingReader{n: 2000})); rec.Code != 413 {
			t.Fatalf("overflow: %d, want 413", rec.Code)
		}
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(1))); rec.Code != 429 {
			t.Errorf("after an overflow from 1023 left: %d, want 429 (drained to 0)", rec.Code)
		}
	})

	t.Run("refused_stays_uncharged", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) { d.Limits.WriteBytesPerMinute = 2048; d.MaxRequestBytes = 1024; d.Now = fixedNow })
		ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(1024)))
		ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(924))) // 100 left
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(1024))); rec.Code != 429 {
			t.Fatalf("1024 with 100 left: %d, want 429", rec.Code)
		}
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(100))); rec.Code == 429 {
			t.Error("100 bytes refused: the refused body was charged")
		}
	})

	t.Run("repeated_overflows", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) { d.Limits.WriteBytesPerMinute = 2048; d.MaxRequestBytes = 1024; d.Now = fixedNow })
		ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(1024)))
		for i := range 3 {
			if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, &countingReader{n: 2000})); rec.Code != 413 {
				t.Fatalf("overflow %d: %d, want 413", i+1, rec.Code)
			}
		}
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(1024))); rec.Code != 429 {
			t.Errorf("after overflows: %d, want 429", rec.Code)
		}
	})

	t.Run("charged_on_timeout", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) {
			d.Limits.WriteBytesPerMinute = 2048
			d.MaxRequestBytes = 2048
			d.BodyReadTimeout = slowTimeout
			d.Now = fixedNow
		})
		srv, _ := ts.Serve(h1)
		head := "POST " + pathMessages + " HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer " + validToken + "\r\nContent-Type: application/json\r\nContent-Length: 2000"
		a, b, _ := rawH1(t, srv, head, xs(600))
		checkProblem(t, a, b, 400, "validation")
		// 2048 - 600 = 1448 left.
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(1448))); rec.Code == 429 {
			t.Error("1448 bytes refused: the cut read was charged more than 600")
		}
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(1))); rec.Code != 429 {
			t.Errorf("1 more byte: %d, want 429 (the cut read charged 600)", rec.Code)
		}
	})
}

func TestRule_api_31(t *testing.T) {
	// firstRetryAfter sends up to n requests and returns the first 429's Retry-After.
	firstRetryAfter := func(ts *testServer, method, target string, n int, body func() *strings.Reader, opts ...reqOpt) string {
		t.Helper()
		for range n {
			r := ts.NewRequest("", method, target, nil, opts...)
			if body != nil {
				r = ts.NewRequest("", method, target, body(), opts...)
			}
			if rec := ts.ServeDirect(r); rec.Code == 429 {
				return rec.Header().Get("Retry-After")
			}
		}
		return "no 429"
	}
	limits := func(d *Deps) {
		d.Limits = Limits{RequestsPerMinute: 3, WriteBytesPerMinute: 2048, AuthPerMinute: 3}
		d.MaxRequestBytes = 2048
		d.Now = fixedNow
	}
	// 1024 bytes at 2048/60 a second: 30 s.
	if got := firstRetryAfter(newTestServer(t, limits), "POST", pathMessages, 3, func() *strings.Reader { return xs(1024) }); got != "30" {
		t.Errorf("bytes: Retry-After %q, want 30", got)
	}
	// 1 request at 3/60 a second: 20 s.
	if got := firstRetryAfter(newTestServer(t, limits), "GET", pathChannels, 4, nil); got != "20" {
		t.Errorf("requests: Retry-After %q, want 20", got)
	}
	if got := firstRetryAfter(newTestServer(t, limits), "POST", concretePath(opByID(t, "issueToken")), 4, nil, withoutToken()); got != "20" {
		t.Errorf("oauth: Retry-After %q, want 20", got)
	}
}

func TestRule_api_32(t *testing.T) {
	t.Run("every_attempt", func(t *testing.T) {
		for _, id := range []string{"issueToken", "registerClient", "updateClient", "revokeToken"} {
			ts := newTestServer(t, func(d *Deps) { d.Limits.AuthPerMinute = 3; d.Now = fixedNow })
			target := concretePath(opByID(t, id))
			method := opByID(t, id).Method
			for i := range 3 {
				if rec := ts.ServeDirect(ts.NewRequest("", method, target, nil, withoutToken())); rec.Code != 501 {
					t.Fatalf("%s attempt %d: %d", id, i+1, rec.Code)
				}
			}
			rec := ts.ServeDirect(ts.NewRequest("", method, target, nil, withoutToken()))
			var body map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code != 429 || body["error"] != "temporarily_unavailable" || len(body) != 1 ||
				rec.Header().Get("Retry-After") != "20" || rec.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s 4th: %d %v %v", id, rec.Code, rec.Header(), body)
			}
			other := ts.NewRequest("", method, target, nil, withoutToken())
			other.RemoteAddr = "198.51.100.9:4000"
			if rec := ts.ServeDirect(other); rec.Code != 501 {
				t.Errorf("%s from another address: %d", id, rec.Code)
			}
		}
		ts := newTestServer(t, func(d *Deps) { d.Limits.AuthPerMinute = 3; d.Now = fixedNow })
		info := opByID(t, "getInfo")
		for range 10 {
			if rec := ts.ServeDirect(ts.NewRequest("", info.Method, concretePath(info), nil, withoutToken())); rec.Code == 429 {
				t.Fatal("getInfo was limited")
			}
		}
	})

	t.Run("trusted_proxies", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) {
			d.Limits.AuthPerMinute = 1
			d.Now = fixedNow
			d.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
		})
		target := concretePath(opByID(t, "issueToken"))
		for i, xff := range []string{"203.0.113.1", "203.0.113.2", "203.0.113.1"} {
			rec := ts.ServeDirect(ts.NewRequest("", "POST", target, nil, withoutToken(), withHeader("X-Forwarded-For", xff)))
			if want := []int{501, 501, 429}[i]; rec.Code != want {
				t.Errorf("attempt %d from %s: %d, want %d", i+1, xff, rec.Code, want)
			}
		}
	})
}

func TestRule_api_33(t *testing.T) {
	passed := 0
	for range 2 {
		ts := newTestServer(t, func(d *Deps) { d.Limits.RequestsPerMinute = 3; d.Now = fixedNow })
		for range 4 {
			if ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil)).Code == 200 {
				passed++
			}
		}
	}
	if passed != 6 {
		t.Errorf("%d passed, want 6", passed)
	}
}

func TestNew_RefusesBadLimits(t *testing.T) {
	ts := newTestServer(t)
	for name, mod := range map[string]func(*Deps){
		"RequestsPerMinute":   func(d *Deps) { d.Limits.RequestsPerMinute = -1 },
		"WriteBytesPerMinute": func(d *Deps) { d.Limits.WriteBytesPerMinute = -1 },
		"AuthPerMinute":       func(d *Deps) { d.Limits.AuthPerMinute = -1 },
		"TrustedProxies":      func(d *Deps) { d.TrustedProxies = []netip.Prefix{{}} },
	} {
		d := ts.Deps
		mod(&d)
		if _, err := New(d); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: New = %v", name, err)
		}
	}
	d := ts.Deps
	d.Limits.WriteBytesPerMinute = int(d.MaxRequestBytes) - 1
	if _, err := New(d); err == nil || !strings.Contains(err.Error(), "WriteBytesPerMinute") {
		t.Errorf("WriteBytesPerMinute below MaxRequestBytes: New = %v", err)
	}
}

func TestNew_DefaultLimits(t *testing.T) {
	ts := newTestServer(t, func(d *Deps) { d.MaxRequestBytes = DefaultWriteBytesPerMinute; d.Now = fixedNow })
	for i := range 600 {
		if rec := ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil)); rec.Code != 200 {
			t.Fatalf("request %d: %d", i+1, rec.Code)
		}
	}
	if rec := ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil)); rec.Code != 429 {
		t.Errorf("request 601: %d, want 429", rec.Code)
	}
	token := concretePath(opByID(t, "issueToken"))
	for i := range 30 {
		if rec := ts.ServeDirect(ts.NewRequest("", "POST", token, nil, withoutToken())); rec.Code != 501 {
			t.Fatalf("auth attempt %d: %d", i+1, rec.Code)
		}
	}
	if rec := ts.ServeDirect(ts.NewRequest("", "POST", token, nil, withoutToken())); rec.Code != 429 {
		t.Errorf("auth attempt 31: %d, want 429", rec.Code)
	}
	bob := tokenN(4)
	ts.Auth.Add(bob, access.NewPrincipal(2, "bob", access.Agent, false, nil, time.Time{}))
	as := withHeader("Authorization", "Bearer "+bob)
	if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(8<<20), as)); rec.Code == 429 {
		t.Error("8 MiB refused")
	}
	if rec := ts.ServeDirect(ts.NewRequest("", "POST", pathMessages, xs(1), as)); rec.Code != 429 {
		t.Errorf("1 byte over 8 MiB: %d, want 429", rec.Code)
	}
}

// api-30: a task write charges its stored size against the write-bytes
// bucket, less the body bytes already charged for the request.
func TestRule_api_30_ChargeStored(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC) }
	bob := access.NewPrincipal(2, "bob", access.Agent, false, nil, time.Time{})
	// run sends a request of alice through WriteBytes; body "" is none.
	run := func(lim *ratelimit.Limiter, contentWrite bool, body string, handle func(context.Context)) {
		t.Helper()
		around, check := middleware.WriteBytes(lim)
		ran := false
		final := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			ran = true
			handle(r.Context())
		})
		mux := http.NewServeMux()
		mux.Handle("POST /{$}", final)
		routes := map[string]*opmeta.Op{"POST /{$}": {ID: "op", Method: http.MethodPost, ContentWrite: contentWrite, Spec: &openapi3.Operation{RequestBody: &openapi3.RequestBodyRef{}}}}
		h := middleware.BodyGuard(middleware.Operation(mux, routes)(around(middleware.BodyRead(1<<10, time.Second)(check(final)))))
		ctx := access.WithPrincipal(t.Context(), alice)
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(body)))
		if !ran {
			t.Fatal("the handler did not run")
		}
	}
	charge := func(ctx context.Context, n int64) {
		t.Helper()
		if err := middleware.ChargeStored(ctx, n); err != nil {
			t.Fatalf("ChargeStored(%d): %v", n, err)
		}
	}
	// left checks that p's bucket holds exactly n.
	left := func(lim *ratelimit.Limiter, p access.Principal, n int) {
		t.Helper()
		if ok, _ := lim.Allow(strconv.FormatInt(p.IdentityID(), 10), n); !ok {
			t.Errorf("less than %d left", n)
		}
		if ok, _ := lim.Allow(strconv.FormatInt(p.IdentityID(), 10), 1); ok {
			t.Errorf("more than %d left", n)
		}
	}
	wantRefused := func(err error) {
		t.Helper()
		var p *problem.Error
		if !errors.As(err, &p) || p.Code != problem.RateLimited || p.RetryAfter <= 0 {
			t.Errorf("err = %v, want rate_limited with Retry-After", err)
		}
	}
	body := strings.Repeat("x", 300)

	// No body.
	lim := ratelimit.New(1000, 16, now)
	run(lim, false, "", func(ctx context.Context) { charge(ctx, 400) })
	left(lim, alice, 600)
	left(lim, bob, 1000)

	// Body not charged twice.
	lim = ratelimit.New(1000, 16, now)
	run(lim, true, body, func(ctx context.Context) { charge(ctx, 400) })
	left(lim, alice, 600)
	lim = ratelimit.New(1000, 16, now)
	run(lim, true, body, func(ctx context.Context) { charge(ctx, 250) })
	left(lim, alice, 700)

	// Over the limit.
	lim = ratelimit.New(1000, 16, now)
	run(lim, false, "", func(ctx context.Context) { charge(ctx, 400) })
	run(lim, false, "", func(ctx context.Context) { wantRefused(middleware.ChargeStored(ctx, 601)) })
	left(lim, alice, 600)
	lim = ratelimit.New(1000, 16, now)
	run(lim, false, "", func(ctx context.Context) { wantRefused(middleware.ChargeStored(ctx, 1001)) })
	left(lim, alice, 1000)

	// No record.
	var p *problem.Error
	if err := middleware.ChargeStored(t.Context(), 1); !errors.As(err, &p) || p.Code != problem.Internal {
		t.Errorf("err = %v, want internal", err)
	}
}
