//go:build apitest

package cross

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

const authMethodJWT = "private_key_jwt" //nolint:gosec // OAuth 2.0 auth method name, not a secret

var logTimePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$`)

func parseJSONLogLines(t *testing.T, text string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for raw := range strings.SplitSeq(text, "\n") {
		if raw == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err != nil {
			t.Fatalf("log line is not a JSON object (%v): %q", err, raw)
		}
		lines = append(lines, obj)
	}
	return lines
}

func auditLinesFrom(t *testing.T, text string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range parseJSONLogLines(t, text) {
		if line["audit"] == true {
			out = append(out, line)
		}
	}
	return out
}

func openCrossSession(t *testing.T, in *apitest.Instance, a fixture.Agent, body any) api.Session {
	t.Helper()
	var out api.Session
	status := in.JSON(t, http.MethodPost, "/v1/sessions", &a, body, &out)
	if status != http.StatusCreated {
		t.Fatalf("openSession = HTTP %d, want 201", status)
	}
	return out
}

func ed25519JWK(t *testing.T, kid string) map[string]any {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	j := map[string]any{
		"kty": "OKP",
		"crv": "Ed25519",
		"alg": "EdDSA",
		"x":   base64.RawURLEncoding.EncodeToString(pub),
	}
	if kid != "" {
		j["kid"] = kid
	}
	return j
}

func TestRule_log_01_JSONLines(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	ag := fixture.NewAgent(t, in.Env)

	if st, _ := in.Do(t, http.MethodGet, "/livez", nil, nil); st != http.StatusOK {
		t.Fatalf("/livez = %d", st)
	}
	chName := in.Env.Unique("log01ch")
	var ch api.Channel
	if st := in.JSON(t, http.MethodPost, "/v1/channels", &ag, map[string]any{"name": chName, "kind": "chat"}, &ch); st != http.StatusCreated {
		t.Fatalf("createChannel = %d", st)
	}
	if st, _ := in.Do(t, http.MethodPost, fmt.Sprintf("/v1/channels/%d/messages", ch.Id), &ag, map[string]any{"content": "hello"}); st != http.StatusCreated {
		t.Fatalf("sendMessage = %d", st)
	}
	_ = openCrossSession(t, in, ag, map[string]any{"hint": "log01"})
	// Trigger a few refusals (401, 403, 404, 400) so error log lines are also verified.
	if st, _ := in.Do(t, http.MethodGet, "/v1/whoami", nil, nil); st != http.StatusUnauthorized {
		t.Fatalf("unauth whoami = %d", st)
	}
	if st, _ := in.Do(t, http.MethodPost, "/v1/identities", &ag, map[string]any{"name": in.Env.Unique("forbid"), "kind": "agent"}); st != http.StatusForbidden {
		t.Fatalf("non-admin createIdentity = %d", st)
	}
	if st, _ := in.Do(t, http.MethodGet, "/v1/channels/999999999", &adm, nil); st != http.StatusNotFound {
		t.Fatalf("missing channel = %d", st)
	}
	if st, _ := in.Do(t, http.MethodPost, fmt.Sprintf("/v1/channels/%d/messages", ch.Id), &ag, map[string]any{"content": ""}); st != http.StatusBadRequest {
		t.Fatalf("empty content = %d", st)
	}

	lines := parseJSONLogLines(t, in.LogText())
	if len(lines) < 7 {
		t.Fatalf("expected at least 7 JSON log lines, got %d", len(lines))
	}
	for i, line := range lines {
		ts, _ := line["time"].(string)
		if !logTimePattern.MatchString(ts) {
			t.Errorf("line %d: time %q does not match RFC3339 UTC ms", i, ts)
		}
		if lvl, _ := line["level"].(string); lvl == "" {
			t.Errorf("line %d: missing level", i)
		}
		if msg, _ := line["msg"].(string); msg == "" {
			t.Errorf("line %d: missing msg", i)
		}
	}
}

func TestRule_api_11_NewCodes(t *testing.T) {
	in := apitest.StartReal(t)
	ag := fixture.NewAgent(t, in.Env)

	// 1. conflict (409, retryable=false): duplicate channel name.
	chName := in.Env.Unique("api11dup")
	if st, _ := in.Do(t, http.MethodPost, "/v1/channels", &ag, map[string]any{"name": chName, "kind": "chat"}); st != http.StatusCreated {
		t.Fatalf("first createChannel = %d, want 201", st)
	}
	st, raw := in.Do(t, http.MethodPost, "/v1/channels", &ag, map[string]any{"name": chName, "kind": "chat"})
	code, retryable, _ := in.Problem(t, raw)
	if st != http.StatusConflict || code != string(problem.Conflict) || retryable {
		t.Fatalf("duplicate createChannel = HTTP %d code=%q retryable=%v, want 409 conflict retryable=false", st, code, retryable)
	}

	// 2. session_lapsed (409, retryable=false): touch on a lapsed session.
	sess := openCrossSession(t, in, ag, nil)
	sessID, err := strconv.ParseInt(sess.Id, 10, 64)
	if err != nil {
		t.Fatalf("parse session id %q: %v", sess.Id, err)
	}
	fixture.MoveSessionLease(t, in.Env, sessID, -time.Minute)
	st, raw = in.Do(t, http.MethodPost, "/v1/sessions/"+sess.Id+"/touch", &ag, nil)
	code, retryable, _ = in.Problem(t, raw)
	if st != http.StatusConflict || code != string(problem.SessionLapsed) || retryable {
		t.Fatalf("lapsed touchSession = HTTP %d code=%q retryable=%v, want 409 session_lapsed retryable=false", st, code, retryable)
	}

	// 3. replaced (409, retryable=false): watch is the sole HTTP producer. Pin
	// api-11's problem table entry, then close a held watch's session.
	rp := problem.New(problem.Replaced, "A newer watch on the session ended this one.")
	if problem.Status(rp.Code) != http.StatusConflict || rp.Code != problem.Replaced || rp.Retryable {
		t.Fatalf("problem.Replaced = (%d, %q, retryable=%v), want (409, replaced, false)", problem.Status(rp.Code), rp.Code, rp.Retryable)
	}

	t.Run("replaced", func(t *testing.T) {
		sid := fixture.OpenSession(t, in.Env, ag)
		path := "/v1/sessions/" + sid
		held, release := hook.Pause(t, "delivery.watch.held")
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		done := make(chan struct{})
		var result raceOutcome
		go func() {
			defer close(done)
			result.status, result.raw, result.err = in.TryDo(ctx, "GET", path+"/watch?timeout=9", &ag, nil)
		}()
		defer func() {
			release()
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("failed to drain watch")
			}
		}()
		select {
		case <-held:
		case <-done:
			t.Fatalf("watch returned early, HTTP %d", result.status)
		case <-ctx.Done():
			t.Fatal("watch did not arm")
		}
		release()
		if st, _, err := in.TryDo(ctx, "DELETE", path, &ag, nil); err != nil || st != 204 {
			t.Fatalf("close HTTP %d", st)
		}
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("watch did not end after close")
		}
		if result.err != nil {
			t.Fatal("watch transport failed")
		}
		apitest.CheckShape(t, "watch", result.status, result.raw)
		requireProblem(t, result.status, result.raw, 409, "replaced")
	})
}

func TestRule_api_06_OperationNames(t *testing.T) {
	in := apitest.StartReal(t)
	ag := fixture.NewAgent(t, in.Env)
	chName := in.Env.Unique("api06ch")
	var ch api.Channel
	if st := in.JSON(t, http.MethodPost, "/v1/channels", &ag, map[string]any{"name": chName, "kind": "chat"}, &ch); st != http.StatusCreated {
		t.Fatalf("createChannel = %d", st)
	}
	sess := openCrossSession(t, in, ag, nil)
	if st, _ := in.Do(t, http.MethodPost, fmt.Sprintf("/v1/channels/%d/messages", ch.Id), &ag,
		map[string]any{"content": "op name"}, "Agentmesh-Session", sess.Id); st != http.StatusCreated {
		t.Fatalf("sendMessage = %d", st)
	}
	if st, _ := in.Do(t, http.MethodGet, "/v1/channels/999999999", &ag, nil); st != http.StatusNotFound {
		t.Fatalf("getChannel missing = %d", st)
	}
	seen := map[string]bool{}
	for _, l := range parseJSONLogLines(t, in.LogText()) {
		if op, ok := l["operation"].(string); ok && l["audit"] != true {
			seen[op] = true
		}
	}
	for _, want := range []string{"create_channel", "open_session", "send_message", "get_channel"} {
		if !seen[want] {
			t.Errorf("missing snake_case operation %q in access logs (seen=%v)", want, seen)
		}
	}
}

func TestRule_log_02_Fields(t *testing.T) {
	in := apitest.StartReal(t)
	ag := fixture.NewAgent(t, in.Env)
	chName := in.Env.Unique("log02ch")
	var ch api.Channel
	if st := in.JSON(t, http.MethodPost, "/v1/channels", &ag, map[string]any{"name": chName, "kind": "chat"}, &ch); st != http.StatusCreated {
		t.Fatalf("createChannel = %d", st)
	}
	sess := openCrossSession(t, in, ag, nil)

	before := len(in.LogText())
	if st, _ := in.Do(t, http.MethodPost, fmt.Sprintf("/v1/channels/%d/messages", ch.Id), &ag,
		map[string]any{"content": "with session"}, "Agentmesh-Session", sess.Id); st != http.StatusCreated {
		t.Fatalf("sendMessage = %d, want 201", st)
	}
	afterSend := in.LogText()[before:]
	var sendLine map[string]any
	for _, l := range parseJSONLogLines(t, afterSend) {
		if l["operation"] == "send_message" && l["audit"] != true {
			sendLine = l
			break
		}
	}
	if sendLine == nil {
		t.Fatalf("missing send_message access log line")
	}
	if ts, _ := sendLine["time"].(string); !logTimePattern.MatchString(ts) {
		t.Errorf("time = %q, want RFC3339 UTC ms", ts)
	}
	if sendLine["identity"] != ag.Name {
		t.Errorf("identity = %v, want %q", sendLine["identity"], ag.Name)
	}
	if sendLine["session"] != sess.Id {
		t.Errorf("session = %v, want %q", sendLine["session"], sess.Id)
	}
	if sendLine["channel"] != chName {
		t.Errorf("channel = %v, want %q", sendLine["channel"], chName)
	}
	if _, hasEmail := sendLine["email"]; hasEmail {
		t.Errorf("log line must not carry email")
	}
	if reqID, _ := sendLine["request_id"].(string); reqID == "" {
		t.Errorf("missing request_id")
	}

	beforeRefusal := len(in.LogText())
	if st, _ := in.Do(t, http.MethodGet, "/v1/channels/999999999", &ag, nil); st != http.StatusNotFound {
		t.Fatalf("missing channel = %d, want 404", st)
	}
	afterRefusal := in.LogText()[beforeRefusal:]
	var refLine map[string]any
	for _, l := range parseJSONLogLines(t, afterRefusal) {
		if l["operation"] == "get_channel" && l["audit"] != true {
			refLine = l
			break
		}
	}
	if refLine == nil {
		t.Fatalf("missing get_channel access log line")
	}
	if refLine["code"] != string(problem.NotFound) {
		t.Errorf("refusal code = %v, want not_found", refLine["code"])
	}
}

func TestRule_log_05_Coverage(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
		c.Registration = config.RegistrationOpen
	})
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	nonAdm := fixture.NewAgent(t, in.Env)

	expectAudit := func(t *testing.T, label, wantOp, wantActor, wantOutcome string, wantTargetNonEmpty bool, call func()) {
		t.Helper()
		before := len(in.LogText())
		call()
		audits := auditLinesFrom(t, in.LogText()[before:])
		if len(audits) != 1 {
			t.Fatalf("%s: got %d audit lines, want 1 (%v)", label, len(audits), audits)
		}
		a := audits[0]
		if a["operation"] != wantOp {
			t.Errorf("%s: operation = %v, want %q", label, a["operation"], wantOp)
		}
		if wantActor != "" {
			if a["actor"] != wantActor {
				t.Errorf("%s: actor = %v, want %q", label, a["actor"], wantActor)
			}
		} else if _, hasActor := a["actor"]; hasActor {
			t.Errorf("%s: unexpected actor = %v on unauthenticated/OAuth audit line", label, a["actor"])
		}
		if a["outcome"] != wantOutcome {
			t.Errorf("%s: outcome = %v, want %q", label, a["outcome"], wantOutcome)
		}
		tgt, _ := a["target"].(string)
		if wantTargetNonEmpty && tgt == "" {
			t.Errorf("%s: target is empty (%v)", label, a)
		}
	}

	// Non-administrator refused with forbidden writes zero audit lines (log-05).
	beforeForbid := len(in.LogText())
	if st, _ := in.Do(t, http.MethodPost, "/v1/identities", &nonAdm, map[string]any{"name": in.Env.Unique("noaud"), "kind": "agent"}); st != http.StatusForbidden {
		t.Fatalf("non-admin createIdentity = %d, want 403", st)
	}
	if audits := auditLinesFrom(t, in.LogText()[beforeForbid:]); len(audits) != 0 {
		t.Fatalf("non-admin refusal wrote %d audit lines, want 0", len(audits))
	}

	// 1. create_identity: ok + refused (conflict).
	agName := in.Env.Unique("audid")
	var created api.CreatedIdentity
	expectAudit(t, "create_identity/ok", "create_identity", adm.Name, "ok", true, func() {
		if st := in.JSON(t, http.MethodPost, "/v1/identities", &adm, map[string]any{"name": agName, "kind": "agent"}, &created); st != http.StatusCreated {
			t.Fatalf("createIdentity = %d, want 201", st)
		}
	})
	expectAudit(t, "create_identity/conflict", "create_identity", adm.Name, "conflict", true, func() {
		if st, _ := in.Do(t, http.MethodPost, "/v1/identities", &adm, map[string]any{"name": agName, "kind": "agent"}); st != http.StatusConflict {
			t.Fatalf("duplicate createIdentity = %d, want 409", st)
		}
	})

	// 2. reset_credential: ok + refused (not_found).
	expectAudit(t, "reset_credential/ok", "reset_credential", adm.Name, "ok", true, func() {
		if st, _ := in.Do(t, http.MethodPost, fmt.Sprintf("/v1/identities/%d/reset-credential", created.Identity.Id), &adm, nil); st != http.StatusOK {
			t.Fatalf("resetCredential = %d, want 200", st)
		}
	})
	expectAudit(t, "reset_credential/not_found", "reset_credential", adm.Name, "not_found", true, func() {
		if st, _ := in.Do(t, http.MethodPost, "/v1/identities/999999999/reset-credential", &adm, nil); st != http.StatusNotFound {
			t.Fatalf("missing resetCredential = %d, want 404", st)
		}
	})

	// 3. retire_identity: ok + refused (not_found).
	expectAudit(t, "retire_identity/ok", "retire_identity", adm.Name, "ok", true, func() {
		if st, _ := in.Do(t, http.MethodPost, fmt.Sprintf("/v1/identities/%d/retire", created.Identity.Id), &adm, nil); st != http.StatusOK {
			t.Fatalf("retireIdentity = %d, want 200", st)
		}
	})
	expectAudit(t, "retire_identity/not_found", "retire_identity", adm.Name, "not_found", true, func() {
		if st, _ := in.Do(t, http.MethodPost, "/v1/identities/999999999/retire", &adm, nil); st != http.StatusNotFound {
			t.Fatalf("missing retireIdentity = %d, want 404", st)
		}
	})

	// 4. register_client: ok (open registration; actor is empty for unauthenticated registration).
	regName := in.Env.Unique("audreg")
	var regResp api.ClientRegistration
	expectAudit(t, "register_client/ok", "register_client", "", "ok", true, func() {
		if st := in.JSON(t, http.MethodPost, "/oauth/register", nil, map[string]any{"client_name": regName}, &regResp); st != http.StatusCreated {
			t.Fatalf("registerClient = %d, want 201", st)
		}
	})

	// 5. update_client: ok + refused after passing registration access token auth
	// (OAuth registration-token auth sets target/target_identity_id, not bearer actor).
	var updResp api.ClientRegistration
	expectAudit(t, "update_client/ok", "update_client", "", "ok", true, func() {
		if st := in.JSON(t, http.MethodPut, "/oauth/register/"+regName, nil,
			map[string]any{"client_id": regName, "token_endpoint_auth_method": "client_secret_basic"},
			&updResp, "Authorization", "Bearer "+regResp.RegistrationAccessToken); st != http.StatusOK {
			t.Fatalf("updateClient = %d, want 200", st)
		}
	})
	expectAudit(t, "update_client/refused", "update_client", "", "invalid_client_metadata", true, func() {
		if st, _ := in.Do(t, http.MethodPut, "/oauth/register/"+regName, nil,
			map[string]any{"client_id": regName, "token_endpoint_auth_method": authMethodJWT},
			"Authorization", "Bearer "+updResp.RegistrationAccessToken); st != http.StatusBadRequest {
			t.Fatalf("updateClient missing jwks = %d, want 400", st)
		}
	})

	// 6. create_enrollment_token: ok + refused (not_found scope).
	var etok api.CreatedEnrollmentToken
	expectAudit(t, "create_enrollment_token/ok", "create_enrollment_token", adm.Name, "ok", true, func() {
		if st := in.JSON(t, http.MethodPost, "/v1/enrollment-tokens", &adm, map[string]any{"uses": 1}, &etok); st != http.StatusCreated {
			t.Fatalf("createEnrollmentToken = %d, want 201", st)
		}
	})
	expectAudit(t, "create_enrollment_token/not_found", "create_enrollment_token", adm.Name, "not_found", false, func() {
		if st, _ := in.Do(t, http.MethodPost, "/v1/enrollment-tokens", &adm, map[string]any{"uses": 1, "scope": 999999999}); st != http.StatusNotFound {
			t.Fatalf("createEnrollmentToken bad scope = %d, want 404", st)
		}
	})

	// 7. revoke_enrollment_token: ok + refused (not_found).
	expectAudit(t, "revoke_enrollment_token/ok", "revoke_enrollment_token", adm.Name, "ok", true, func() {
		if st, _ := in.Do(t, http.MethodPost, fmt.Sprintf("/v1/enrollment-tokens/%d/revoke", etok.EnrollmentToken.Id), &adm, nil); st != http.StatusOK {
			t.Fatalf("revokeEnrollmentToken = %d, want 200", st)
		}
	})
	expectAudit(t, "revoke_enrollment_token/not_found", "revoke_enrollment_token", adm.Name, "not_found", true, func() {
		if st, _ := in.Do(t, http.MethodPost, "/v1/enrollment-tokens/999999999/revoke", &adm, nil); st != http.StatusNotFound {
			t.Fatalf("revokeEnrollmentToken missing = %d, want 404", st)
		}
	})
}
