//go:build apitest

package delivery

import (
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
	const operation = "receive"
	in := apitest.StartReal(t)
	owner, other := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	v := openSession(t, in, owner, nil, 201)
	// A visible filter needs no subscription. Keep the name out of setup logs.
	ch := fixture.NewChannel(t, in.Env, owner)
	row, err := channels.NewStore(in.Env.DB).Get(t.Context(), in.Env.DB.SQL(), ch)
	if err != nil {
		t.Fatal(err)
	}
	body := map[string][]int64{"channels": {ch}}
	const absent = "9007199254740991"
	n := 0
	request := func(a fixture.Agent, id string, want int, code string) map[string]any {
		t.Helper()
		n++
		rid := fmt.Sprintf("da000001-0000-4000-8000-%012d", n)
		path := sessionsPath + "/" + id + "/" + operation
		status, raw := in.Do(t, "POST", path, &a, body, "X-Request-Id", rid)
		if want != 200 {
			expectSubProblem(t, in, status, raw, want, code)
		} else if status != want {
			t.Fatalf("%s HTTP %d, want 200", operation, status)
		}
		line := sessionAccessLine(t, in.LogText(), rid)
		if line["operation"] != operation || line["path"] != sessionsPath+"/{session_id}/"+operation || line["status"] != float64(want) {
			t.Fatalf("%s access log does not match request %d", operation, n)
		}
		if _, ok := line["channel"]; ok {
			t.Fatal("session request logged a filter channel")
		}
		session, ok := line["session"]
		if want == 404 {
			if ok {
				t.Fatal("refused session lookup logged a session")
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
	setAPILease(t, in, v, -time.Minute)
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
