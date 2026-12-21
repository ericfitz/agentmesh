//go:build apitest

package delivery

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

func TestRule_log_02_ReceiveSession(t *testing.T) {
	checkSessionLog(t, "receive")
}

func TestRule_log_02_WatchSession(t *testing.T) {
	checkSessionLog(t, "watch")
}

func checkSessionLog(t *testing.T, operation string) {
	t.Helper()
	in := apitest.StartReal(t)
	owner, other := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	v := openSession(t, in, owner, nil, 201)
	// A visible filter needs no subscription. Keep the name out of setup logs.
	ch := fixture.NewChannel(t, in.Env, owner)
	row, err := channels.NewStore(in.Env.DB).Get(t.Context(), in.Env.DB.SQL(), ch)
	if err != nil {
		t.Fatal(err)
	}
	const absent = "9007199254740991"
	// Keep the problem's request ID fixed for byte comparisons. Each log
	// assertion looks only at the lines emitted by its own request.
	const rid = "da000001-0000-4000-8000-000000000001"
	var invalidTimeout []byte
	request := func(a fixture.Agent, id string, want int, code string) map[string]any {
		t.Helper()
		method := "POST"
		path := sessionsPath + "/" + id + "/" + operation
		var body any = map[string][]int64{"channels": {ch}}
		if operation == "watch" {
			timeout := 1
			if want == 400 {
				timeout = 51 // Valid in the schema, above StartReal's 50.
			}
			method, body = "GET", nil
			path += fmt.Sprintf("?channels=%d&timeout=%d", ch, timeout)
		}
		start := len(in.LogText())
		status, raw := in.Do(t, method, path, &a, body, "X-Request-Id", rid)
		if want != 200 {
			expectSubProblem(t, in, status, raw, want, code)
		} else if status != want {
			t.Fatalf("%s HTTP %d, want 200", operation, status)
		}
		if operation == "watch" && want == 200 {
			watchAnswer{status: status, raw: raw}.checkTimeout(t)
		}
		if want == 400 {
			_, _, errs := in.Problem(t, raw)
			if len(errs) != 1 || errs[0]["member"] != "timeout" {
				t.Fatal("validation must identify timeout")
			}
			if invalidTimeout == nil {
				invalidTimeout = raw
			} else if !bytes.Equal(invalidTimeout, raw) {
				t.Fatal("invalid timeout distinguishes sessions")
			}
		}
		line := sessionAccessLine(t, in.LogText()[start:], rid)
		if line["operation"] != operation || line["path"] != sessionsPath+"/{session_id}/"+operation || line["status"] != float64(want) {
			t.Fatalf("%s access log does not match HTTP %d", operation, want)
		}
		if _, ok := line["channel"]; ok {
			t.Fatal("session request logged a filter channel")
		}
		session, ok := line["session"]
		if want == 404 || want == 400 {
			if ok {
				t.Fatal("refusal before authorization logged a session")
			}
		} else if session != v.Id {
			t.Fatal("own session missing from access log")
		}
		return line
	}
	request(owner, v.Id, 200, "")
	foreign := request(other, v.Id, 404, "not_found")
	missing := request(other, absent, 404, "not_found")
	if !reflect.DeepEqual(foreign, missing) {
		t.Error("access log distinguishes foreign and missing sessions")
	}
	if operation == "watch" {
		request(owner, v.Id, 400, "validation")
		request(other, v.Id, 400, "validation")
		request(other, absent, 400, "validation")
	}
	setAPILease(t, in, v, -time.Minute)
	if operation == "watch" {
		request(owner, v.Id, 400, "validation")
	}
	request(owner, v.Id, 409, "session_lapsed")
	log := in.LogText()
	for _, private := range []string{row.View.Name(), v.ResumeToken, owner.Token, other.Token, sessionsPath + "/" + v.Id + "/", sessionsPath + "/" + absent + "/"} {
		if strings.Contains(log, private) {
			t.Fatal("log exposed a channel name, credential or raw session path")
		}
	}
}

// Strip only values that change between otherwise identical requests.
func sessionAccessLine(t *testing.T, log, rid string) map[string]any {
	t.Helper()
	var match map[string]any
	for line := range strings.Lines(log) {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal("malformed log line")
		}
		if rec["request_id"] != rid || rec["msg"] != "request" {
			continue
		}
		if match != nil {
			t.Fatal("duplicate access log line")
		}
		match = rec
	}
	if match == nil {
		t.Fatal("missing access log line")
	}
	delete(match, "time")
	delete(match, "duration_ms")
	delete(match, "request_id")
	return match
}
