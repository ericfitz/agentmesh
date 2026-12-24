//go:build apitest

package delivery

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

const sessionsPath = "/v1/sessions"

// Never include the request, response or resume token in a test failure.
func openSession(t *testing.T, in *apitest.Instance, a fixture.Agent, body any, want int) api.Session {
	t.Helper()
	status, raw := in.Do(t, "POST", sessionsPath, &a, body)
	if status != want {
		t.Fatalf("open: HTTP %d, want %d", status, want)
	}
	var out api.Session
	if json.Unmarshal(raw, &out) != nil || out.Id == "" || out.DisplayName == "" || time.Time(out.LeaseExpiresAt).IsZero() || out.Resumed != (want == 200) ||
		!credential.WellFormed(credential.ResumeToken, out.ResumeToken) || bytes.Count(raw, []byte(out.ResumeToken)) != 1 || !bytes.Contains(raw, []byte(`"resumed"`)) {
		t.Fatal("invalid session response")
	}
	return out
}

func sessionRowID(t *testing.T, v api.Session) int64 {
	t.Helper()
	id, err := strconv.ParseInt(v.Id, 10, 64)
	if err != nil || id <= 0 || v.Id != strconv.FormatInt(id, 10) {
		t.Fatal("bad session id")
	}
	return id
}

func TestRule_delivery_01_Open(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	v := openSession(t, in, a, map[string]string{"hint": "worker"}, 201)
	if v.DisplayName != a.Name+"/worker" {
		t.Error("hint missing from display name")
	}
	db := in.Env.DB
	var hash string
	var expiry time.Time
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT resume_hash,lease_expires_at FROM sessions WHERE id="+db.Dialect().Placeholder(1), sessionRowID(t, v)).Scan(&hash, &expiry); err != nil {
		t.Fatal(err)
	}
	if hash != credential.Hash(v.ResumeToken) || !time.Time(v.LeaseExpiresAt).Equal(expiry) {
		t.Fatal("stored resume hash or expiry mismatch")
	}
	status, raw := in.Do(t, "POST", sessionsPath, &a, map[string]any{"context": map[string]string{"tool": "demo"}})
	if status != 501 || !bytes.Contains(raw, []byte("context")) {
		t.Fatalf("context: HTTP %d, want 501 naming context", status)
	}
}

func TestRule_delivery_47_SessionCap(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		if c.MaxSessionsPerIdentity != 10 {
			t.Fatalf("session limit default=%d, want 10", c.MaxSessionsPerIdentity)
		}
		c.MaxSessionsPerIdentity = 1
	})
	a := fixture.NewAgent(t, in.Env)
	first := openSession(t, in, a, nil, 201)
	conflict := func(body any) {
		t.Helper()
		status, raw := in.Do(t, "POST", sessionsPath, &a, body)
		var problem struct {
			Code      string
			Status    int
			Retryable *bool
			RequestID string `json:"request_id"`
			Detail    string
		}
		if status != 409 || json.Unmarshal(raw, &problem) != nil || problem.Code != "conflict" || problem.Status != 409 || problem.Retryable == nil || *problem.Retryable || problem.RequestID == "" || !strings.HasPrefix(problem.Detail, "The live-session limit") || bytes.Contains(raw, []byte("resume_token")) || bytes.Contains(raw, []byte(first.ResumeToken)) {
			t.Fatalf("open: HTTP %d, want non-retryable conflict without a token", status)
		}
	}
	conflict(nil)
	resumed := openSession(t, in, a, map[string]string{"resume_token": first.ResumeToken}, 200)
	if resumed.Id != first.Id {
		t.Fatal("live resume returned a different session")
	}
	conflict(map[string]string{"resume_token": first.ResumeToken})
	setAPILease(t, in, resumed, -time.Minute)
	other := openSession(t, in, a, nil, 201)
	params := map[string]string{"resume_token": resumed.ResumeToken}
	conflict(params)
	if status, _ := in.Do(t, "DELETE", sessionsPath+"/"+other.Id, &a, nil); status != 204 {
		t.Fatalf("close: HTTP %d", status)
	}
	if got := openSession(t, in, a, params, 200); got.Id != resumed.Id {
		t.Fatal("refused token no longer resumed its session")
	}
}

// Exercise the five operation-specific CATS exceptions against the real
// server. Empty optional strings normalize away, while an undeclared
// query parameter or a body on touch must fail before any state change.
func TestSession_RequestShape(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	v := openSession(t, in, a, map[string]string{"hint": "", "resume_token": ""}, 201)
	if v.DisplayName != a.Name {
		t.Fatal("empty hint changed the display name")
	}
	path := sessionsPath + "/" + v.Id
	setAPILease(t, in, v, 10*time.Second)
	before := readAPILease(t, in, v)
	for _, body := range []string{"{}", `"{}"`} {
		status, raw := in.Do(t, "POST", path+"/touch", &a, body)
		expectSubProblem(t, in, status, raw, 400, "validation")
	}
	if !readAPILease(t, in, v).Equal(before) {
		t.Fatal("refused touch changed the lease")
	}
	status, raw := in.Do(t, "DELETE", path+"?extra=true", &a, nil)
	expectSubProblem(t, in, status, raw, 400, "validation")
	if !bytes.Contains(raw, []byte("extra")) {
		t.Error("missing unknown parameter name")
	}
	if status, _ := in.Do(t, "POST", path+"/touch", &a, nil); status != 200 {
		t.Fatalf("refused close ended session, touch returned %d", status)
	}
	if status, raw := in.Do(t, "DELETE", path, &a, nil, "Content-Type", "text/plain"); status != 204 || len(raw) != 0 {
		t.Fatalf("bodyless close: HTTP %d", status)
	}
}

func TestRule_delivery_42_SessionLimit(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	for _, n := range []int{0, 10001} {
		status, raw := in.Do(t, "POST", sessionsPath, &a, map[string]int{"catchup_messages": n})
		if status != 400 || !bytes.Contains(raw, []byte("catchup_messages")) {
			t.Errorf("limit %d: HTTP %d, want validation naming catchup_messages", n, status)
		}
	}
	for _, n := range []int{1, 10000} {
		openSession(t, in, a, map[string]int{"catchup_messages": n}, 201)
	}
}

func TestOpenSession_ResumeTokenNeverLogged(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) { c.LogLevel = slog.LevelDebug })
	a := fixture.NewAgent(t, in.Env)
	sentinel, _, err := credential.New(credential.ResumeToken)
	if err != nil {
		t.Fatal(err)
	}
	v := openSession(t, in, a, map[string]string{"resume_token": sentinel.Reveal()}, 201)
	next := openSession(t, in, a, map[string]string{"resume_token": v.ResumeToken}, 200)
	status, raw := in.Do(t, "POST", sessionsPath, &a, map[string]any{"resume_token": next.ResumeToken, "catchup_messages": -1})
	if status != 400 {
		t.Fatalf("bad request: HTTP %d", status)
	}
	check := func(where, text string) {
		t.Helper()
		for _, s := range []string{sentinel.Reveal(), v.ResumeToken, next.ResumeToken} {
			if strings.Contains(text, s) {
				t.Fatalf("resume token leaked in %s", where)
			}
		}
	}
	check("problem", string(raw))
	check("log", in.LogText())
	dir, err := storetest.OutDir()
	if err != nil {
		t.Fatal(err)
	}
	if dir != "" {
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if !e.Type().IsRegular() || (!strings.HasSuffix(e.Name(), ".json") && !strings.HasSuffix(e.Name(), ".txt")) {
				continue
			}
			data, err := root.ReadFile(e.Name())
			if err != nil {
				t.Fatal(err)
			}
			check("test artifact", string(data))
		}
	}
}

func TestSession_ResumeAfterRestart(t *testing.T) {
	var a fixture.Agent
	var v api.Session
	// Returning from the first subtest shuts its server, poller and pool down.
	if !t.Run("before", func(t *testing.T) {
		in := apitest.StartReal(t)
		a = fixture.NewAgent(t, in.Env)
		v = openSession(t, in, a, nil, 201)
	}) {
		return
	}
	in := apitest.StartReal(t)
	next := openSession(t, in, a, map[string]string{"resume_token": v.ResumeToken, "hint": "ignored", "backlog": "none"}, 200)
	if next.Id != v.Id || next.DisplayName != v.DisplayName || next.ResumeToken == v.ResumeToken {
		t.Error("resume lost session identity or failed to rotate token")
	}
	fresh := openSession(t, in, a, map[string]string{"resume_token": v.ResumeToken}, 201)
	if fresh.Id == v.Id {
		t.Error("old token reused")
	}
}

func setAPILease(t *testing.T, in *apitest.Instance, v api.Session, offset time.Duration) {
	t.Helper()
	fixture.MoveSessionLease(t, in.Env, sessionRowID(t, v), offset)
}

func readAPILease(t *testing.T, in *apitest.Instance, v api.Session) time.Time {
	t.Helper()
	return fixture.ReadSessionLease(t, in.Env.DB, sessionRowID(t, v))
}

func TestRule_delivery_06_OtherIdentity(t *testing.T) {
	in := apitest.StartReal(t)
	a, b := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	v := openSession(t, in, a, nil, 201)
	path := sessionsPath + "/" + v.Id
	for _, offset := range []time.Duration{time.Minute, -time.Minute, -48 * time.Hour} {
		setAPILease(t, in, v, offset)
		before := readAPILease(t, in, v)
		status, raw := in.Do(t, "DELETE", path, &b, nil)
		expectSubProblem(t, in, status, raw, 404, "not_found")
		status, raw = in.Do(t, "POST", path+"/touch", &b, nil)
		expectSubProblem(t, in, status, raw, 404, "not_found")
		if !before.Equal(readAPILease(t, in, v)) {
			t.Error("foreign request renewed lease")
		}
	}
}

func TestRule_access_40_SessionVisibility(t *testing.T) {
	in := apitest.StartReal(t)
	a, b := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	v := openSession(t, in, a, nil, 201)
	path := fmt.Sprintf("/v1/channels/%d/messages", fixture.NewChannel(t, in.Env, b))
	for _, offset := range []time.Duration{time.Minute, -time.Minute} {
		setAPILease(t, in, v, offset)
		status, raw := in.Do(t, "POST", path, &b, map[string]string{"content": "hidden"}, "Agentmesh-Session", v.Id)
		expectSubProblem(t, in, status, raw, 404, "not_found")
	}
	for _, id := range []string{"unknown", "0", "0" + v.Id, "9007199254740991"} {
		status, raw := in.Do(t, "DELETE", sessionsPath+"/"+id, &a, nil)
		expectSubProblem(t, in, status, raw, 404, "not_found")
	}
}

func TestSession_UnclosedLimit(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	v := openSession(t, in, a, nil, 201)
	fixture.FillLapsed(t, in.Env, a.ID, 200)
	status, raw := in.Do(t, "POST", sessionsPath, &a, map[string]string{})
	expectSubProblem(t, in, status, raw, 409, "conflict")
	var body struct{ Detail string }
	if err := json.Unmarshal(raw, &body); err != nil || strings.Contains(body.Detail, "200") {
		t.Fatal("conflict disclosed limit")
	}
	if !strings.HasPrefix(body.Detail, "The unclosed-session limit") {
		t.Fatalf("detail=%q, want the unclosed cap", body.Detail)
	}
	// A retry after losing the resume response uses the old token. It
	// needs a new slot and must leave the rotated session intact.
	req := map[string]string{"resume_token": v.ResumeToken}
	resumed := openSession(t, in, a, req, 200)
	status, raw = in.Do(t, "POST", sessionsPath, &a, req)
	expectSubProblem(t, in, status, raw, 409, "conflict")
	for _, forbidden := range []string{`"id"`, `"session_id"`, `"resume_token"`, v.ResumeToken, resumed.ResumeToken} {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Fatal("retry conflict disclosed a session or token")
		}
	}
	db := in.Store
	var count int
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sessions WHERE closed_at IS NULL AND identity_id="+db.Dialect().Placeholder(1), a.ID).Scan(&count); err != nil || count != 200 {
		t.Fatalf("unclosed sessions after retry=%d, want 200, err=%v", count, err)
	}
	if got := openSession(t, in, a, map[string]string{"resume_token": resumed.ResumeToken}, 200); got.Id != v.Id {
		t.Fatal("retry invalidated the rotated session")
	}
}

func TestSession_TouchAndClose(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	v := openSession(t, in, a, nil, 201)
	path := sessionsPath + "/" + v.Id
	setAPILease(t, in, v, -time.Minute)
	status, raw := in.Do(t, "POST", path+"/touch", &a, nil)
	expectSubProblem(t, in, status, raw, 409, "session_lapsed")
	if status, _ := in.Do(t, "DELETE", path, &a, nil); status != 204 {
		t.Fatalf("lapsed close: %d", status)
	}
	v = openSession(t, in, a, map[string]string{"resume_token": v.ResumeToken}, 201)
	if path == sessionsPath+"/"+v.Id || v.Resumed {
		t.Fatal("closed lapsed session resumed")
	}
	path = sessionsPath + "/" + v.Id
	setAPILease(t, in, v, 10*time.Second)
	old := readAPILease(t, in, v)
	var touch api.SessionLease
	if status := in.JSON(t, "POST", path+"/touch", &a, nil, &touch); status != 200 || !time.Time(touch.LeaseExpiresAt).After(old) || !time.Time(touch.LeaseExpiresAt).Equal(readAPILease(t, in, v)) {
		t.Fatalf("touch: HTTP %d, expiry %v", status, touch.LeaseExpiresAt)
	}
	for _, key := range []string{"abc", "abc", "def"} {
		if status, raw := in.Do(t, "DELETE", path, &a, nil, "Idempotency-Key", key); status != 204 || len(raw) != 0 {
			t.Fatalf("close: %d", status)
		}
	}
	status, raw = in.Do(t, "POST", path+"/touch", &a, nil)
	expectSubProblem(t, in, status, raw, 404, "not_found")
}

func TestRule_delivery_08_SendNamesSession(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	v := openSession(t, in, a, nil, 201)
	path := fmt.Sprintf("/v1/channels/%d/messages", fixture.NewChannel(t, in.Env, a))
	send := func() (int, []byte) {
		return in.Do(t, "POST", path, &a, map[string]string{"content": "session write"}, "Agentmesh-Session", v.Id)
	}
	setAPILease(t, in, v, 10*time.Second)
	before := readAPILease(t, in, v)
	if status, _ := send(); status != 201 || !readAPILease(t, in, v).After(before) {
		t.Fatalf("send: HTTP %d or lease not renewed", status)
	}
	setAPILease(t, in, v, -time.Minute)
	status, raw := send()
	expectSubProblem(t, in, status, raw, 409, "session_lapsed")
	var page api.HistoryPage
	if status := in.JSON(t, "GET", path, &a, nil, &page); status != 200 || len(page.Items) != 1 {
		t.Fatalf("history HTTP %d, %d items", status, len(page.Items))
	}
	m := page.Items[0]
	if m.Session == nil || *m.Session != v.Id || m.DisplayName == nil || *m.DisplayName != v.DisplayName {
		t.Error("session stamp missing")
	}
}

func TestSession_DeniedWriteDoesNotRenew(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	v := openSession(t, in, a, nil, 201)
	setAPILease(t, in, v, 10*time.Second)
	before := readAPILease(t, in, v)
	status, raw := in.Do(t, "POST", "/v1/enrollment-tokens", &a, map[string]int{"uses": 1}, "Agentmesh-Session", v.Id)
	expectSubProblem(t, in, status, raw, 403, "forbidden")
	if !readAPILease(t, in, v).Equal(before) {
		t.Error("refused operation renewed session before authorization")
	}
}

func TestOpen_AfterCallerRetired(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	reached, release := hook.Pause(t, "delivery.open.before_lock")
	defer release()
	var status int
	var raw []byte
	done := make(chan error, 1)
	go func() {
		var err error
		status, raw, err = in.TryDo(t.Context(), "POST", sessionsPath, &a, nil)
		done <- err
	}()
	select {
	case <-reached:
	case err := <-done:
		t.Fatalf("early open HTTP %d: %v", status, err)
	case <-time.After(30 * time.Second):
		t.Fatal("did not reach lock")
	}
	db := in.Env.DB
	d := db.Dialect()
	if _, err := db.SQL().ExecContext(t.Context(), "UPDATE identities SET retired_at="+d.Now()+" WHERE id="+d.Placeholder(1), a.ID); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	expectSubProblem(t, in, status, raw, 401, "unauthenticated")
	var n int
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sessions WHERE identity_id="+d.Placeholder(1), a.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("sessions=%d: %v", n, err)
	}
}
