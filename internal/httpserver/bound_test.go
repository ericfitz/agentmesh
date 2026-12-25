package httpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sijms/go-ora/v3/network"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/handlers/handlerstest"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

// boundServer is a test server with 2 lookup slots and the given wait.
func boundServer(t *testing.T, wait, timeout time.Duration) *testServer {
	t.Helper()
	return newTestServer(t, func(d *Deps) {
		d.AuthLookups = 2
		d.AuthLookupWait = wait
		d.AuthLookupTimeout = timeout
	})
}

// waitFor polls cond until it holds or a second passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("waited a second for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// gate makes tok's Lookup block until the returned release runs, then succeed.
func (ts *testServer) gate(tok string) (release func()) {
	ch := make(chan struct{})
	ts.Auth.Add(tok, alice)
	ts.Auth.Hook(tok, func(context.Context) (access.Principal, error) { <-ch; return alice, nil })
	var once sync.Once
	release = func() { once.Do(func() { close(ch) }) }
	ts.t.Cleanup(release)
	return release
}

// async runs serve in the background; the result arrives on the channel.
func (ts *testServer) async(serve func() *httptest.ResponseRecorder) <-chan *httptest.ResponseRecorder {
	out := make(chan *httptest.ResponseRecorder, 1)
	go func() { out <- serve() }()
	return out
}

func (ts *testServer) bearer(tok string) func() *httptest.ResponseRecorder {
	r := ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+tok))
	return func() *httptest.ResponseRecorder { return ts.ServeDirect(r) }
}

// within returns ch's answer, failing t when none comes within 2 seconds.
func within(t *testing.T, what string, ch <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: no answer within 2 seconds", what)
		return nil
	}
}

func (ts *testServer) inFlight() int { n, _ := ts.Auth.InFlight(); return n }

// holdBoth fills both slots with gated requests and returns their release.
func (ts *testServer) holdBoth(tok string) (release func(), done []<-chan *httptest.ResponseRecorder) {
	ts.t.Helper()
	release = ts.gate(tok)
	for range 2 {
		done = append(done, ts.async(ts.bearer(tok)))
	}
	waitFor(ts.t, "two lookups in flight", func() bool { return ts.inFlight() == 2 })
	return release, done
}

func wantBusy(t *testing.T, name string, rec *httptest.ResponseRecorder, detail string) {
	t.Helper()
	p := decodeProblem(t, rec.Body.Bytes())
	if rec.Code != 503 || p["code"] != "unavailable" || p["retryable"] != true || p["detail"] != detail {
		t.Errorf("%s: %d %s, want 503 unavailable retryable %q", name, rec.Code, rec.Body, detail)
	}
}

// twoEnter checks that two gated requests enter Lookup at once.
func twoEnter(t *testing.T, ts *testServer, tok string) {
	t.Helper()
	release, done := ts.holdBoth(tok)
	release()
	for _, d := range done {
		if rec := within(t, "held", d); rec.Code != 200 {
			t.Errorf("held request: %d", rec.Code)
		}
	}
}

func TestRule_api_34_Bound(t *testing.T) {
	t.Run("cap", func(t *testing.T) {
		ts := boundServer(t, 50*time.Millisecond, 10*time.Second)
		release, done := ts.holdBoth(tokenN(1))
		start := time.Now()
		rec := within(t, "third", ts.async(ts.bearer(tokenN(1))))
		if el := time.Since(start); el < 50*time.Millisecond {
			t.Errorf("answered after %v, before the wait", el)
		}
		wantBusy(t, "third", rec, "server busy")
		if n := ts.Auth.Calls(); n != 2 {
			t.Errorf("Lookup calls %d, want 2", n)
		}
		release()
		for _, d := range done {
			within(t, "d", d)
		}
		ts.Auth.Hook(tokenN(2), func(context.Context) (access.Principal, error) {
			time.Sleep(5 * time.Millisecond)
			return alice, nil
		})
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() { ts.bearer(tokenN(2))() })
		}
		wg.Wait()
		if _, most := ts.Auth.InFlight(); most > 2 {
			t.Errorf("%d lookups in flight at once, bound 2", most)
		}
		if rec := ts.bearer(validToken)(); rec.Code != 200 {
			t.Errorf("after the release: %d", rec.Code)
		}
	})

	t.Run("release", func(t *testing.T) {
		ts := boundServer(t, 2*time.Second, 100*time.Millisecond)
		lost, slow := tokenN(3), tokenN(4)
		ts.Auth.Hook(lost, func(context.Context) (access.Principal, error) {
			return access.Principal{}, fmt.Errorf("lookup: %w", io.ErrUnexpectedEOF)
		})
		ts.Auth.Hook(slow, func(ctx context.Context) (access.Principal, error) {
			select {
			case <-ctx.Done():
				return access.Principal{}, ctx.Err()
			case <-time.After(time.Second): // no timeout came
				return access.Principal{}, tokens.ErrNotFound
			}
		})
		cases := []struct {
			name, tok string
			check     func(*httptest.ResponseRecorder)
		}{
			{"success", validToken, func(r *httptest.ResponseRecorder) {
				if r.Code != 200 {
					t.Errorf("success: %d", r.Code)
				}
			}},
			{"not found", tokenN(5), func(r *httptest.ResponseRecorder) { want401(t, "not found", r) }},
			{"lost connection", lost, func(r *httptest.ResponseRecorder) { wantBusy(t, "lost connection", r, "store unreachable") }},
			{"timeout", slow, func(r *httptest.ResponseRecorder) { wantBusy(t, "timeout", r, "store unreachable") }},
		}
		for i, tc := range cases {
			tc.check(ts.bearer(tc.tok)())
			twoEnter(t, ts, tokenN(10+i))
		}
		if _, most := ts.Auth.InFlight(); most > 2 {
			t.Errorf("%d in flight", most)
		}
	})

	t.Run("client_gone_inside", func(t *testing.T) {
		ts := boundServer(t, 2*time.Second, 10*time.Second)
		gone := tokenN(20)
		ts.Auth.Hook(gone, func(ctx context.Context) (access.Principal, error) {
			<-ctx.Done()
			time.Sleep(200 * time.Millisecond)
			return access.Principal{}, ctx.Err()
		})
		ctx, cancel := context.WithCancel(t.Context())
		r := ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+gone)).WithContext(ctx)
		goneDone := ts.async(func() *httptest.ResponseRecorder { return ts.ServeDirect(r) })
		waitFor(t, "the lookup", func() bool { return ts.inFlight() == 1 })
		cancel()
		release := ts.gate(tokenN(21))
		start := time.Now()
		a := ts.async(ts.bearer(tokenN(21)))
		b := ts.async(ts.bearer(tokenN(21)))
		time.Sleep(100 * time.Millisecond)
		if n := ts.inFlight(); n != 2 {
			t.Errorf("%d in flight while the gone client's lookup unwinds, want 2 (its slot held)", n)
		}
		waitFor(t, "the second holder", func() bool { return ts.inFlight() == 2 && time.Since(start) > 200*time.Millisecond })
		release()
		within(t, "a", a)
		within(t, "b", b)
		within(t, "goneDone", goneDone)
		if _, most := ts.Auth.InFlight(); most > 2 {
			t.Errorf("%d in flight", most)
		}
		twoEnter(t, ts, tokenN(22))
	})

	t.Run("client_gone_waiting", func(t *testing.T) {
		ts := boundServer(t, 2*time.Second, 10*time.Second)
		release, done := ts.holdBoth(tokenN(30))
		ctx, cancel := context.WithCancel(t.Context())
		r := ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+tokenN(31))).WithContext(ctx)
		waiter := ts.async(func() *httptest.ResponseRecorder { return ts.ServeDirect(r) })
		time.Sleep(20 * time.Millisecond)
		cancel()
		within(t, "waiter", waiter)
		release()
		for _, d := range done {
			within(t, "d", d)
		}
		release2 := ts.gate(tokenN(32))
		var outs []<-chan *httptest.ResponseRecorder
		for range 3 {
			outs = append(outs, ts.async(ts.bearer(tokenN(32))))
		}
		waitFor(t, "two holders", func() bool { return ts.inFlight() == 2 })
		time.Sleep(50 * time.Millisecond)
		if n := ts.inFlight(); n != 2 {
			t.Errorf("%d entered, want exactly 2", n)
		}
		release2()
		for _, o := range outs {
			within(t, "o", o)
		}
		if ts.Auth.Calls() != 2+0+3 {
			t.Errorf("Lookup calls %d: the canceled waiter looked up", ts.Auth.Calls())
		}
	})

	t.Run("no_slot_needed", func(t *testing.T) {
		ts := boundServer(t, 2*time.Second, 10*time.Second)
		release, done := ts.holdBoth(tokenN(40))
		defer func() {
			release()
			for _, d := range done {
				within(t, "d", d)
			}
		}()
		start := time.Now()
		want401(t, "malformed", ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer x"))))
		want401(t, "no token", ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withoutToken())))
		for _, tc := range []struct {
			name, method, target, auth string
			status                     int
		}{
			{"livez", "GET", "/livez", "", 200},
			{"getHealth", "GET", concretePath(opByID(t, "getHealth")), "", 501},
			{"registerClient", "POST", concretePath(opByID(t, "registerClient")), "Bearer " + tokenN(41), 501},
			{"issueToken", "POST", concretePath(opByID(t, "issueToken")), "Basic YTpi", 501},
		} {
			opt := withoutToken()
			if tc.auth != "" {
				opt = withHeader("Authorization", tc.auth)
			}
			if rec := ts.ServeDirect(ts.NewRequest("", tc.method, tc.target, nil, opt)); rec.Code != tc.status {
				t.Errorf("%s: %d, want %d", tc.name, rec.Code, tc.status)
			}
		}
		if el := time.Since(start); el > time.Second {
			t.Errorf("answered after %v: a slot was awaited", el)
		}
	})
}

// timeoutShapes are the forms in which a driver reports the lookup's own
// deadline: the context's error, go-ora's connection break and ORA-01013,
// the last two classified Other.
var timeoutShapes = map[string]error{
	"context error": nil, // the hook returns ctx.Err()
	"conn reset":    network.ErrConnReset,
	"ORA-01013":     &network.OracleError{ErrCode: 1013},
}

func TestRule_api_34_Timeout(t *testing.T) {
	ts := boundServer(t, time.Second, 50*time.Millisecond)
	for i, name := range []string{"context error", "conn reset", "ORA-01013"} {
		tok := tokenN(60 + i)
		shape := timeoutShapes[name]
		ts.Auth.Hook(tok, func(ctx context.Context) (access.Principal, error) {
			<-ctx.Done()
			if shape == nil {
				return access.Principal{}, ctx.Err()
			}
			return access.Principal{}, shape
		})
		wantBusy(t, name, ts.bearer(tok)(), "store unreachable")
	}
	if !warned(t, ts, "token lookup timed out", "Other") {
		t.Errorf("no warning for a timed out lookup: %s", ts.Log)
	}
	// A lookup that succeeds only after its deadline is a timeout too: the
	// valid principal it returns late never reaches the handler.
	tok := tokenN(63)
	ts.Auth.Hook(tok, func(ctx context.Context) (access.Principal, error) {
		<-ctx.Done()
		return access.NewPrincipal(1, "late", access.Agent, false, nil, time.Time{}), nil
	})
	before := len(ts.Stub.CallsOf("listChannels"))
	wantBusy(t, "late success", ts.bearer(tok)(), "store unreachable")
	if n := len(ts.Stub.CallsOf("listChannels")) - before; n != 0 {
		t.Errorf("late success reached the handler %d times", n)
	}
}

func TestRule_api_34_StoreClasses(t *testing.T) {
	ts := boundServer(t, time.Second, time.Second)
	for i, code := range []string{"53300", "55P03", "40001", "40P01", "28P01"} { // SessionLimit, LockTimeout, Serialization, Deadlock, LoginRefused
		tok := tokenN(70 + i)
		pgErr := &pgconn.PgError{Code: code}
		ts.Auth.Hook(tok, func(context.Context) (access.Principal, error) { return access.Principal{}, pgErr })
		wantBusy(t, code, ts.bearer(tok)(), "store unreachable")
	}
	if !warned(t, ts, "token lookup unavailable", "SessionLimit") {
		t.Errorf("no warning for an unavailable store: %s", ts.Log)
	}
}

func warned(t *testing.T, ts *testServer, msg, class string) bool {
	t.Helper()
	return slices.ContainsFunc(ts.Log.Lines(t), func(l map[string]any) bool {
		return l["msg"] == msg && l["level"] == "warn" && l["error_class"] == class
	})
}

func TestRule_api_34_CanceledWaiter(t *testing.T) {
	// A request already gone when a slot is free never enters Lookup.
	ts := boundServer(t, time.Second, time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+tokenN(83))).WithContext(ctx)
	wantGone(t, ts, ts.ServeDirect(r))
	if n := ts.Auth.Calls(); n != 0 {
		t.Errorf("Lookup calls %d for a canceled request, want 0", n)
	}
	twoEnter(t, ts, tokenN(80)) // the slot was given back
}

// The competing case (#205): the client leaves as a slot comes free. It is
// recorded as gone, not as "server busy", and never looked up.
func TestRule_api_34_CanceledWaiterCompeting(t *testing.T) {
	ts := boundServer(t, time.Minute, time.Minute)
	release, done := ts.holdBoth(tokenN(84))
	ctx, cancel := context.WithCancel(t.Context())
	r := ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+tokenN(85))).WithContext(ctx)
	waiter := ts.async(func() *httptest.ResponseRecorder { return ts.ServeDirect(r) })
	cancel()
	release()
	wantGone(t, ts, within(t, "canceled waiter", waiter))
	for _, d := range done {
		within(t, "held", d)
	}
	if n := ts.Auth.Calls(); n != 2 {
		t.Errorf("Lookup calls %d, want the 2 holders only", n)
	}
	twoEnter(t, ts, tokenN(86)) // no slot leaked
}

// wantGone checks a request recorded as 499: no body, no problem code and no
// line above info.
func wantGone(t *testing.T, ts *testServer, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != 499 || rec.Body.Len() != 0 {
		t.Errorf("%d %s, want 499 and no body", rec.Code, rec.Body)
	}
	if !slices.ContainsFunc(ts.Log.Lines(t), func(l map[string]any) bool {
		return l["msg"] == "request" && l["status"] == float64(499) && l["level"] == "info" && l["code"] == nil
	}) {
		t.Errorf("no 499 request line: %s", ts.Log)
	}
}

// TestRule_api_34_CanceledCall: a canceled store call is answered as its error
// says while the client waits, with the class in the log, and is 499 once the
// client has left (#205, #250): Oracle's driver gives ORA-01013, Postgres'
// the context's error.
func TestRule_api_34_CanceledCall(t *testing.T) {
	for _, tc := range []struct {
		err   error
		gone  bool
		want  int
		class string
	}{
		{&network.OracleError{ErrCode: 1013}, true, 499, ""},
		{&network.OracleError{ErrCode: 1013}, false, 500, "Other"},
		{context.Canceled, true, 499, ""},
		{context.DeadlineExceeded, false, 503, "LostConnection"},
		{store.ErrCommitUnknown, true, 503, "Other"},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		ts := newTestServer(t, func(d *Deps) {
			d.Impl = canceledImpl{Stub: handlerstest.New(), err: tc.err, during: func() {
				if tc.gone {
					cancel()
				}
			}}
		})
		ts.Auth.Add(tokenN(87), access.NewPrincipal(1, "a", access.Agent, false, nil, time.Time{}))
		r := ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+tokenN(87))).WithContext(ctx)
		rec := ts.ServeDirect(r)
		if tc.want == 499 {
			wantGone(t, ts, rec)
		} else if rec.Code != tc.want || !strings.Contains(ts.Log.String(), `"error_class":"`+tc.class+`"`) {
			t.Errorf("%v, client gone %v: %d, want %d and the class %s logged: %s", tc.err, tc.gone, rec.Code, tc.want, tc.class, ts.Log)
		}
		cancel()
	}
}

type canceledImpl struct {
	*handlerstest.Stub
	err    error
	during func()
}

func (i canceledImpl) ListChannels(context.Context, api.ListChannelsRequestObject) (api.ListChannelsResponseObject, error) {
	i.during()
	return nil, kit.Problem(kit.Deps{}, kit.Problem(kit.Deps{}, i.err)) // twice, as some handlers do
}

func TestRule_api_34_ClientGoneNotError(t *testing.T) {
	ts := boundServer(t, time.Second, time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	tok := tokenN(81)
	ts.Auth.Hook(tok, func(context.Context) (access.Principal, error) {
		cancel() // the client goes away mid-lookup
		return access.Principal{}, errors.New("driver gave up")
	})
	r := ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+tok)).WithContext(ctx)
	wantGone(t, ts, ts.ServeDirect(r))
	for _, l := range ts.Log.Lines(t) {
		if l["msg"] == "token lookup failed" && l["level"] == "error" {
			t.Errorf("an error-level line for a client that went away: %v", l)
		}
	}
}

func TestRule_health_03_Bound(t *testing.T) {
	ts := boundServer(t, 50*time.Millisecond, 10*time.Second)
	release, done := ts.holdBoth(tokenN(50))
	start := time.Now()
	r := ts.NewRequest("", "GET", concretePath(opByID(t, "getHealth")), nil, withHeader("Authorization", "Bearer "+tokenN(51)))
	rec := within(t, "getHealth", ts.async(func() *httptest.ResponseRecorder { return ts.ServeDirect(r) }))
	wantBusy(t, "getHealth", rec, "server busy")
	if el := time.Since(start); el < 50*time.Millisecond {
		t.Errorf("answered after %v, before the wait", el)
	}
	release()
	for _, d := range done {
		within(t, "d", d)
	}
}

func TestRule_api_34_LookupErrorLogged(t *testing.T) {
	ts := newTestServer(t)
	tok := "amtok_SENTINELSENTINELSENTINELSENTINELSENTINEL123"
	ts.Auth.Hook(tok, func(context.Context) (access.Principal, error) {
		return access.Principal{}, fmt.Errorf("SENTINEL %s", credential.Hash(tok))
	})
	rec := ts.ServeDirect(ts.NewRequest("", "GET", pathChannels, nil, withHeader("Authorization", "Bearer "+tok)))
	if rec.Code != 500 || codeOf(t, rec) != "internal" {
		t.Errorf("unexpected kind: %d %s", rec.Code, rec.Body)
	}
	out := ts.Log.String()
	if !strings.Contains(out, `"error_class":"Other"`) || strings.Contains(out, "error_type") {
		t.Errorf("want the class logged, not the type: %s", out)
	}
	if strings.Contains(out, "SENTINEL") || strings.Contains(out, credential.Hash(tok)) || strings.Contains(rec.Body.String(), "SENTINEL") {
		t.Errorf("token or hash leaked: %s", out)
	}
}

func TestStoreProblem(t *testing.T) {
	cases := []struct {
		c             dialect.Class
		commitUnknown bool
		code          problem.Code
		retryable     bool
	}{
		{dialect.LockTimeout, false, problem.Unavailable, true},
		{dialect.LostConnection, false, problem.Unavailable, true},
		{dialect.SessionLimit, false, problem.Unavailable, true},
		{dialect.Serialization, false, problem.Unavailable, true},
		{dialect.Deadlock, false, problem.Unavailable, true},
		{dialect.LoginRefused, false, problem.Unavailable, true},
		{dialect.LostConnection, true, problem.Unavailable, false},
		{dialect.Other, true, problem.Unavailable, false},
		{dialect.UniqueViolation, false, problem.Conflict, false},
		{dialect.Constraint, false, problem.ValidationFailed, false},
		{dialect.Privilege, false, problem.Internal, true},
		{dialect.TxAborted, false, problem.Internal, true},
		{dialect.Other, false, problem.Internal, true},
		{dialect.Class(99), false, problem.Internal, true},
	}
	for _, tc := range cases {
		p := middleware.StoreProblem(tc.c, tc.commitUnknown)
		if p.Code != tc.code || p.Retryable != tc.retryable || problem.Status(p.Code) != map[problem.Code]int{
			problem.Unavailable: 503, problem.Conflict: 409, problem.ValidationFailed: 400, problem.Internal: 500,
		}[tc.code] {
			t.Errorf("%v (commit unknown %v): %v retryable %v; want %v %v", tc.c, tc.commitUnknown, p.Code, p.Retryable, tc.code, tc.retryable)
		}
	}
}

func TestNew_RefusesBadAuthBound(t *testing.T) {
	ts := newTestServer(t)
	for name, mod := range map[string]func(*Deps){
		"AuthLookups":       func(d *Deps) { d.AuthLookups = 0 },
		"AuthLookupWait":    func(d *Deps) { d.AuthLookupWait = -1 },
		"AuthLookupTimeout": func(d *Deps) { d.AuthLookupTimeout = -1 },
		"StoreClass":        func(d *Deps) { d.StoreClass = nil },
	} {
		d := ts.Deps
		mod(&d)
		if _, err := New(d); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: New = %v", name, err)
		}
	}
}
