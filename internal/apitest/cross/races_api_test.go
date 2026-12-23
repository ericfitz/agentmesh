//go:build apitest

package cross

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

func TestRule_api_20_RegistrationLimit(t *testing.T) {
	for _, limit := range []int{middleware.OAuthBodyBytes, 4096} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			in := apitest.StartReal(t, func(c *config.Config) { c.Registration = config.RegistrationOpen; c.MaxRequestBytes = int64(limit) })
			body := fmt.Sprintf(`{"client_name":%q}`, in.Env.Unique("limit"))
			body += strings.Repeat(" ", limit-len(body))
			if st, _ := in.Do(t, "POST", "/oauth/register", nil, body+" "); st != 413 {
				t.Fatalf("limit+1: HTTP %d, want 413", st)
			}
			if st, _ := in.Do(t, "POST", "/oauth/register", nil, body); st != 201 {
				t.Fatalf("limit: HTTP %d, want 201", st)
			}
		})
	}
}

func TestRule_api_20_OAuthBoundReal(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
		c.Registration = config.RegistrationOpen
	})
	var reg api.ClientRegistration
	regName := in.Env.Unique("bnd20")
	if st := in.JSON(t, http.MethodPost, "/oauth/register", nil, map[string]any{"client_name": regName}, &reg); st != http.StatusCreated {
		t.Fatalf("seed registerClient = HTTP %d, want 201", st)
	}

	const over = middleware.OAuthBodyBytes + 1 // 65537 bytes
	formBody := append([]byte("grant_type=client_credentials&pad="), bytes.Repeat([]byte("a"), over-len("grant_type=client_credentials&pad="))...)
	jsonPrefix := []byte(`{"client_name":"` + regName + `","pad":"`)
	jsonSuffix := []byte(`"}`)
	jsonBody := make([]byte, 0, over)
	jsonBody = append(jsonBody, jsonPrefix...)
	jsonBody = append(jsonBody, bytes.Repeat([]byte("b"), over-len(jsonPrefix)-len(jsonSuffix))...)
	jsonBody = append(jsonBody, jsonSuffix...)
	if len(formBody) != over || len(jsonBody) != over {
		t.Fatalf("bad body lengths: form=%d json=%d want=%d", len(formBody), len(jsonBody), over)
	}

	endpoints := []struct {
		name        string
		method      string
		path        string
		contentType string
		auth        string
		body        []byte
	}{
		{"issueToken", http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", "", formBody},
		{"revokeToken", http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded", "", formBody},
		{"registerClient", http.MethodPost, "/oauth/register", "application/json", "", jsonBody},
		{"updateClient", http.MethodPut, "/oauth/register/" + regName, "application/json", "Bearer " + reg.RegistrationAccessToken, jsonBody},
	}

	for _, ep := range endpoints {
		for _, chunked := range []bool{false, true} {
			mode := "declared"
			if chunked {
				mode = "chunked"
			}
			t.Run(ep.name+"/"+mode, func(t *testing.T) {
				var rd io.Reader = bytes.NewReader(ep.body)
				if chunked {
					// Mask *bytes.Reader so net/http sends chunked transfer encoding (ContentLength == -1).
					rd = struct{ io.Reader }{bytes.NewReader(ep.body)}
				}
				req, err := http.NewRequestWithContext(t.Context(), ep.method, in.URL+ep.path, rd)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", ep.contentType)
				if ep.auth != "" {
					req.Header.Set("Authorization", ep.auth)
				}
				resp, err := in.Client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				raw, rerr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if rerr != nil {
					t.Fatal(rerr)
				}
				if resp.StatusCode != http.StatusRequestEntityTooLarge {
					t.Fatalf("%s/%s: HTTP %d, want 413", ep.name, mode, resp.StatusCode)
				}
				if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
					t.Errorf("%s/%s: Content-Type = %q, want application/problem+json", ep.name, mode, ct)
				}
				code, retryable, _ := in.Problem(t, raw)
				if code != string(problem.PayloadTooLarge) || retryable {
					t.Fatalf("%s/%s: code=%q retryable=%v, want payload_too_large retryable=false", ep.name, mode, code, retryable)
				}
			})
		}
	}
}

type raceOutcome struct {
	status int
	raw    []byte
	err    error
}

// The one access-log line of the request with this id.
func singleRequestLine(t *testing.T, recs []map[string]any, rid, label string) map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, r := range recs {
		if r["msg"] == "request" && r["request_id"] == rid {
			lines = append(lines, r)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("%s: request log lines = %d, want 1", label, len(lines))
	}
	return lines[0]
}

// Report only the label of a leaked value, never the value.
func assertNoSecretInLog(t *testing.T, rawLog string, forbidden map[string]string) {
	t.Helper()
	for label, val := range forbidden {
		if val == "" || strings.Contains(rawLog, val) {
			t.Errorf("log output leaked or probe empty: %s", label)
		}
	}
}

func requireProblem(t *testing.T, status int, raw []byte, wantStatus int, wantCode string) {
	t.Helper()
	var p struct {
		Code string `json:"code"`
	}
	if status != wantStatus || json.Unmarshal(raw, &p) != nil || p.Code != wantCode {
		t.Fatalf("HTTP %d code=%q, want %d %s", status, p.Code, wantStatus, wantCode)
	}
}

func TestRule_api_72_NameRaces(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
		c.Registration = config.RegistrationOpen
	})
	adm := fixture.NewAgent(t, a.Env, fixture.WithAdmin())
	ag := fixture.NewAgent(t, a.Env)
	p := a.Env.DB.Dialect().Placeholder

	type reqResult struct {
		status int
		raw    []byte
		err    error
	}

	runPairRace := func(t *testing.T, hookPoint, method, path string, actor *fixture.Agent, body any) (resA, resB reqResult) {
		t.Helper()
		reached, release := hook.Pause(t, hookPoint)
		defer release()

		doneA := make(chan reqResult, 1)
		go func() {
			st, raw, err := a.TryDo(t.Context(), method, path, actor, body)
			doneA <- reqResult{status: st, raw: raw, err: err}
		}()

		select {
		case <-reached:
		case res := <-doneA:
			t.Fatalf("replica A returned before %s: HTTP %d err=%v", hookPoint, res.status, res.err)
		case <-time.After(15 * time.Second):
			t.Fatalf("replica A did not reach %s", hookPoint)
		}

		// Replica B runs while replica A is paused before its lock.
		stB, rawB, errB := b.TryDo(t.Context(), method, path, actor, body)
		resB = reqResult{status: stB, raw: rawB, err: errB}

		release()
		select {
		case resA = <-doneA:
		case <-time.After(15 * time.Second):
			t.Fatalf("replica A did not finish after releasing %s", hookPoint)
		}
		if resA.err != nil || resB.err != nil {
			t.Fatalf("transport error: A=%v B=%v", resA.err, resB.err)
		}
		return resA, resB
	}

	t.Run("createChannel", func(t *testing.T) {
		chName := a.Env.Unique("race72ch")
		resA, resB := runPairRace(t, "chat.create_channel.before_lock", http.MethodPost, "/v1/channels", &ag,
			map[string]any{"name": chName, "kind": "chat"})
		if resB.status != http.StatusCreated {
			t.Fatalf("replica B createChannel = HTTP %d, want 201", resB.status)
		}
		codeA, retryA, _ := a.Problem(t, resA.raw)
		if resA.status != http.StatusConflict || codeA != string(problem.Conflict) || retryA {
			t.Fatalf("replica A createChannel = HTTP %d code=%q retryable=%v, want 409 conflict retryable=false", resA.status, codeA, retryA)
		}
		var n int
		if err := a.Env.DB.SQL().QueryRowContext(t.Context(),
			"SELECT count(*) FROM channels WHERE live_name = "+p(1), chName).Scan(&n); err != nil || n != 1 {
			t.Fatalf("channels row count for %s = (%d, %v), want 1", chName, n, err)
		}
	})

	t.Run("createIdentity", func(t *testing.T) {
		idName := a.Env.Unique("race72id")
		resA, resB := runPairRace(t, "identity.create.before_lock", http.MethodPost, "/v1/identities", &adm,
			map[string]any{"name": idName, "kind": "agent"})
		if resB.status != http.StatusCreated {
			t.Fatalf("replica B createIdentity = HTTP %d, want 201", resB.status)
		}
		codeA, retryA, _ := a.Problem(t, resA.raw)
		if resA.status != http.StatusConflict || codeA != string(problem.Conflict) || retryA {
			t.Fatalf("replica A createIdentity = HTTP %d code=%q retryable=%v, want 409 conflict retryable=false", resA.status, codeA, retryA)
		}
		var n int
		if err := a.Env.DB.SQL().QueryRowContext(t.Context(),
			"SELECT count(*) FROM identities WHERE name = "+p(1), idName).Scan(&n); err != nil || n != 1 {
			t.Fatalf("identities row count for %s = (%d, %v), want 1", idName, n, err)
		}
	})

	t.Run("registerClient", func(t *testing.T) {
		regName := a.Env.Unique("race72reg")
		resA, resB := runPairRace(t, "identity.register.before_lock", http.MethodPost, "/oauth/register", nil,
			map[string]any{"client_name": regName})
		if resB.status != http.StatusCreated {
			t.Fatalf("replica B registerClient = HTTP %d, want 201", resB.status)
		}
		var oerr struct {
			Error string `json:"error"`
		}
		if resA.status != http.StatusConflict || json.Unmarshal(resA.raw, &oerr) != nil || oerr.Error != "invalid_client_metadata" {
			t.Fatalf("replica A registerClient = HTTP %d oauth error=%q, want 409 invalid_client_metadata", resA.status, oerr.Error)
		}
		var n int
		if err := a.Env.DB.SQL().QueryRowContext(t.Context(),
			"SELECT count(*) FROM identities WHERE name = "+p(1), regName).Scan(&n); err != nil || n != 1 {
			t.Fatalf("identities row count for %s = (%d, %v), want 1", regName, n, err)
		}
	})
}

// Decision 24 as amended by #179. Reset closes the session. Update and
// revoke leave a watch that may still answer, but can never hand out data.
func TestWatch_HeldAfterTokenDies(t *testing.T) {
	// Use one unknown-token reference per operation across all five cases.
	reference := make(map[string][]byte)
	for _, tc := range []struct{ trigger, outcome string }{
		{"resetCredential", "replaced"},
		{"updateClient", "timeout"}, {"updateClient", "wake"},
		{"revokeToken", "timeout"}, {"revokeToken", "wake"},
	} {
		t.Run(tc.trigger+"/"+tc.outcome, func(t *testing.T) {
			testDeadWatch(t, tc.trigger, tc.outcome, reference)
		})
	}
}

func testDeadWatch(t *testing.T, trigger, outcome string, reference map[string][]byte) {
	in := apitest.StartReal(t)
	if in.WatchIdle == nil {
		t.Fatal("missing watch registry probe")
	}
	in.Client.Timeout = 20 * time.Second
	peer := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	client := registerForExchange(t, in)
	basic := base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(client.ClientId) + ":" + url.QueryEscape(*client.ClientSecret)))
	const form = "application/x-www-form-urlencoded"
	var tok api.TokenResponse
	if st := in.JSON(t, "POST", "/oauth/token", nil, "grant_type=client_credentials", &tok, "Content-Type", form, "Authorization", "Basic "+basic); st != 200 || tok.AccessToken == "" {
		t.Fatalf("issueToken HTTP %d or missing token", st)
	}
	agent := fixture.Agent{Token: tok.AccessToken}
	var who api.WhoAmI
	if st := in.JSON(t, "GET", "/v1/whoami", &agent, nil, &who); st != 200 || who.Id <= 0 || who.Name != client.ClientId {
		t.Fatalf("whoami HTTP %d or wrong caller", st)
	}
	agent.ID = who.Id
	sid := fixture.OpenSession(t, in.Env, agent)
	channelName := "general/" + in.Env.Unique("held")
	ch := createChat(t, in, peer, channelName)
	requests := channelRequests(ch)
	if st, _ := requests["subscribe"].do(t, in, &agent); st != 200 {
		t.Fatalf("subscribe HTTP %d", st)
	}

	const seconds = 8
	const timeout = seconds * time.Second
	const rid = "da000002-0000-4000-8000-000000000000"
	target := fmt.Sprintf("/v1/sessions/%s/watch?timeout=%d&channels=%d", sid, seconds, ch)
	arm, start := hook.Pause(t, "delivery.watch.before_hold")
	held, release := hook.Pause(t, "delivery.watch.held")
	ctx, cancel := context.WithTimeout(t.Context(), timeout+10*time.Second)
	done := make(chan struct{})
	// Closing done publishes both the answer and the time of HTTP receipt.
	var answer raceOutcome
	var end time.Time
	go func() {
		defer close(done)
		answer.status, answer.raw, answer.err = in.TryDo(ctx, "GET", target, &agent, nil, "X-Request-Id", rid)
		end = time.Now()
	}()
	defer func() {
		start()
		release()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("failed to drain watch")
		}
		if !in.WatchIdle() {
			t.Error("watch remained registered")
		}
	}()
	wait := func(point <-chan struct{}) {
		t.Helper()
		select {
		case <-point:
		case <-done:
			t.Fatalf("watch ended before held, HTTP %d", answer.status)
		case <-ctx.Done():
			t.Fatal("watch never reached barrier")
		}
	}
	wait(arm)
	before := readWatchState(t, in, sid)
	if before.closed.Valid || before.generation < 1 {
		t.Fatal("watch not armed on live session")
	}
	// The arm has committed. Hold starts its own timeout on entry.
	began := time.Now()
	start()
	wait(held)
	release()

	earliest := time.Now()
	var st int
	switch trigger {
	case "resetCredential":
		st, _ = in.Do(t, "POST", fmt.Sprintf("/v1/identities/%d/reset-credential", agent.ID), &peer, nil)
	case "updateClient":
		st, _ = updateRegistration(t, in, client.ClientId, client.RegistrationAccessToken)
	case "revokeToken":
		st, _ = in.Do(t, "POST", "/oauth/revoke", nil, "token="+url.QueryEscape(agent.Token), "Content-Type", form)
	}
	died := time.Now()
	if st != 200 {
		t.Fatalf("%s HTTP %d", trigger, st)
	}
	checkDeadRequest(t, in, agent, "whoami", accessRequest{"GET", "/v1/whoami", nil}, 1, reference)

	const sentinel = "post-death-message-must-not-escape"
	var sent api.SendResult
	if outcome == "wake" {
		earliest = time.Now()
		if st := in.JSON(t, "POST", requests["sendMessage"].path, &peer, map[string]string{"content": sentinel}, &sent); st != 201 || sent.Seq <= 0 {
			t.Fatalf("peer send HTTP %d or missing seq", st)
		}
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("held watch did not finish")
	}
	if answer.err != nil || len(answer.raw) == 0 {
		t.Fatal("held watch transport error or empty body")
	}
	if end.Before(earliest) {
		t.Fatal("watch ended before its trigger")
	}
	apitest.CheckShape(t, "watch", answer.status, answer.raw)
	const hangBound = 30 * time.Second
	elapsed, after := end.Sub(began), end.Sub(died)
	t.Logf("watch elapsed=%v after_trigger=%v", elapsed, after)
	if outcome == "replaced" {
		requireProblem(t, answer.status, answer.raw, 409, "replaced")
		if after > hangBound {
			t.Fatal("reset did not end the watch")
		}
	} else {
		// A generous hang bound only; ADR 0007 Decision 2 forbids elapsed-time targets.
		if after < 0 || after > timeout+hangBound || elapsed > timeout+hangBound || (outcome == "timeout" && elapsed < timeout) {
			t.Fatal("watch ended outside its original hold window")
		}
		if answer.status != 200 || !watchMetadataOnly(answer.raw, outcome, ch, sent.Seq) {
			t.Fatalf("held watch HTTP %d, want exact %s metadata", answer.status, outcome)
		}
	}
	// In particular, even the wake's seq grants no subsequent read.
	ops := sessionRequests(sid)
	checkDeadRequest(t, in, agent, "receive", ops["receive"], 2, reference)
	checkDeadRequest(t, in, agent, "watch", ops["watch"], 3, reference)
	now := readWatchState(t, in, sid)
	if outcome == "replaced" {
		if !now.closed.Valid {
			t.Error("reset left session open")
		}
	} else if now.closed.Valid || !now.lease.Equal(before.lease) || now.generation != before.generation {
		t.Error("dead token changed watch generation or lease, or closed the session")
	}
	log := in.LogText()
	line := singleRequestLine(t, parseJSONLogLines(t, log), rid, "held watch")
	if _, found := line["channel"]; found || line["session"] != sid || line["operation"] != "watch" || line["path"] != "/v1/sessions/{session_id}/watch" || line["status"] != float64(answer.status) {
		t.Error("held watch exit line lacks session-only context")
	}
	// Setup and send may name this channel; the held watch must not.
	encoded, err := json.Marshal(line)
	if err != nil {
		t.Fatal("invalid watch log")
	}
	assertNoSecretInLog(t, string(encoded), map[string]string{"filter name": channelName})
	assertNoSecretInLog(t, log, map[string]string{
		"raw session path": "/v1/sessions/" + sid + "/", "content": sentinel, "basic": basic,
		"server token": "amtok_", "client secret": "amsec_", "registration token": "amreg_", "enrollment token": "amenr_",
	})
}

type watchState struct {
	lease      time.Time
	generation int64
	closed     sql.NullTime
}

func readWatchState(t *testing.T, in *apitest.Instance, sid string) watchState {
	t.Helper()
	id, err := strconv.ParseInt(sid, 10, 64)
	if err != nil {
		t.Fatal("invalid session id")
	}
	db := in.Env.DB
	var v watchState
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT lease_expires_at,watch_generation,closed_at FROM sessions WHERE id="+db.Dialect().Placeholder(1), id).Scan(&v.lease, &v.generation, &v.closed); err != nil {
		t.Fatal(db.Describe("read armed watch", err))
	}
	return v
}

func watchMetadataOnly(raw []byte, outcome string, ch, seq int64) bool {
	want := `{"outcome":"timeout"}`
	if outcome == "wake" {
		want = fmt.Sprintf(`{"channels":[%d],"count":1,"count_capped":false,"highest_seq":%d,"outcome":"wake"}`, ch, seq)
	}
	// Ignore member order and whitespace but reject duplicate and extra keys.
	v := jsontext.Value(raw)
	return v.Format(jsontext.ReorderRawObjects(true)) == nil && string(v) == want
}

func checkDeadRequest(t *testing.T, in *apitest.Instance, agent fixture.Agent, op string, r accessRequest, n int, reference map[string][]byte) {
	t.Helper()
	// Fix the request ID for byte equality across triggering operations.
	rid := fmt.Sprintf("da000002-0000-4000-8000-%012d", n)
	request := func(a fixture.Agent) []byte {
		t.Helper()
		st, raw := in.Do(t, r.method, r.path, &a, r.body, "X-Request-Id", rid)
		requireProblem(t, st, raw, 401, "unauthenticated")
		return raw
	}
	raw := request(agent)
	line := singleRequestLine(t, parseJSONLogLines(t, in.LogText()), rid, op)
	_, session := line["session"]
	_, channel := line["channel"]
	if session || channel || line["status"] != float64(401) || line["operation"] != op {
		t.Errorf("%s wrong dead-token log context", op)
	}
	if reference[op] == nil {
		unknown, _, err := credential.New(credential.ServerToken)
		if err != nil {
			t.Fatal("cannot create unknown token")
		}
		reference[op] = request(fixture.Agent{Token: unknown.Reveal()})
	}
	if !bytes.Equal(raw, reference[op]) {
		t.Errorf("%s disclosed token death in refusal", op)
	}
}
