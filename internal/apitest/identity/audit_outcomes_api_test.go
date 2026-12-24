//go:build apitest

package identity_test

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

// auditLines returns the instance's audit records for one operation.
func auditLines(t *testing.T, in *apitest.Instance, operation string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(in.LogText(), "\n") {
		var rec map[string]any
		if line == "" || json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if rec["audit"] == true && rec["operation"] == operation {
			out = append(out, rec)
		}
	}
	return out
}

// wantAudit asserts that the operation has exactly n audit lines and that the
// last has the outcome, actor and target.
func wantAudit(t *testing.T, in *apitest.Instance, label, operation string, n int, outcome, actor, target string) {
	t.Helper()
	got := auditLines(t, in, operation)
	if len(got) != n {
		t.Fatalf("%s: %d %s audit lines, want %d: %v", label, len(got), operation, n, got)
	}
	if n == 0 {
		return
	}
	last := got[len(got)-1]
	if last["outcome"] != outcome || last["actor"] != actor || last["target"] != target {
		t.Fatalf("%s: audit line %v, want outcome %q actor %q target %q", label, last, outcome, actor, target)
	}
}

// TestRule_log_05_Outcomes_CreateIdentity: Decision 34. An administrator's
// attempt writes one line whatever the result; a non-administrator, none.
func TestRule_log_05_Outcomes_CreateIdentity(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	non := fixture.NewAgent(t, in.Env)
	const op = "create_identity"
	create := func(a *fixture.Agent, body map[string]any) int {
		st, _ := in.Do(t, "POST", "/v1/identities", a, body)
		return st
	}

	taken := in.Env.Unique("aud-taken")
	var made struct {
		Identity struct {
			ID int64 `json:"id"`
		} `json:"identity"`
	}
	if st := in.JSON(t, "POST", "/v1/identities", &adm, map[string]any{"name": taken, "kind": "agent"}, &made); st != 201 {
		t.Fatalf("create: %d", st)
	}
	wantAudit(t, in, "success", op, 1, "ok", adm.Name, strconv.FormatInt(made.Identity.ID, 10))
	wantName := func(want any) {
		t.Helper()
		if got := auditLines(t, in, op); got[len(got)-1]["target_name"] != want {
			t.Fatalf("audit line %v, want target_name %v", got[len(got)-1], want)
		}
	}
	wantName(taken)

	// A name already taken: conflict, no id, the validated name in target_name.
	if st := create(&adm, map[string]any{"name": taken, "kind": "agent"}); st != 409 {
		t.Fatalf("duplicate: %d, want 409", st)
	}
	wantAudit(t, in, "conflict", op, 2, "conflict", adm.Name, "")
	wantName(taken)

	// A reserved name passes the schema and fails name.Valid in the handler:
	// validation, and the name that failed is never logged.
	if st := create(&adm, map[string]any{"name": "server", "kind": "agent"}); st != 400 {
		t.Fatalf("reserved name: %d, want 400", st)
	}
	wantAudit(t, in, "validation", op, 3, "validation", adm.Name, "")
	wantName(nil)

	// A request the OpenAPI middleware refuses never reaches the handler: no line.
	if st := create(&adm, map[string]any{"name": in.Env.Unique("aud-schema"), "kind": "nope"}); st != 400 {
		t.Fatalf("schema refusal: %d, want 400", st)
	}
	if got := auditLines(t, in, op); len(got) != 3 {
		t.Fatalf("a middleware refusal wrote a line: %d lines, want 3", len(got))
	}

	// An unknown scope: not_found.
	fresh := in.Env.Unique("aud-scope")
	if st := create(&adm, map[string]any{"name": fresh, "kind": "agent", "scope": 999999999}); st != 404 {
		t.Fatalf("unknown scope: %d, want 404", st)
	}
	wantAudit(t, in, "not_found", op, 4, "not_found", adm.Name, "")
	wantName(fresh)

	// A non-administrator and an unauthenticated caller write nothing.
	if st := create(&non, map[string]any{"name": in.Env.Unique("aud-non"), "kind": "agent"}); st != 403 {
		t.Fatalf("non-admin: %d, want 403", st)
	}
	if st := create(nil, map[string]any{"name": in.Env.Unique("aud-anon"), "kind": "agent"}); st != 401 {
		t.Fatalf("anonymous: %d, want 401", st)
	}
	if got := auditLines(t, in, op); len(got) != 4 {
		t.Fatalf("refused callers changed the audit lines: %d, want 4", len(got))
	}
}

func TestRule_log_05_Outcomes_EnrollmentTokens(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	non := fixture.NewAgent(t, in.Env)
	const create, revoke = "create_enrollment_token", "revoke_enrollment_token"

	var made struct {
		EnrollmentToken struct {
			ID int64 `json:"id"`
		} `json:"enrollment_token"`
	}
	if st := in.JSON(t, "POST", "/v1/enrollment-tokens", &adm, map[string]any{"uses": 1}, &made); st != 201 {
		t.Fatalf("create: %d", st)
	}
	id := strconv.FormatInt(made.EnrollmentToken.ID, 10)
	wantAudit(t, in, "create ok", create, 1, "ok", adm.Name, id)

	// A reserved identity_name passes the schema and fails name.Valid in the handler.
	if st, _ := in.Do(t, "POST", "/v1/enrollment-tokens", &adm, map[string]any{"uses": 1, "identity_name": "server"}); st != 400 {
		t.Fatalf("reserved identity_name: %d, want 400", st)
	}
	wantAudit(t, in, "create validation", create, 2, "validation", adm.Name, "")
	// A schema refusal (expires_in 0) never reaches the handler: no line.
	if st, _ := in.Do(t, "POST", "/v1/enrollment-tokens", &adm, map[string]any{"uses": 1, "expires_in": 0}); st != 400 {
		t.Fatalf("expires_in 0: %d, want 400", st)
	}
	if got := auditLines(t, in, create); len(got) != 2 {
		t.Fatalf("a middleware refusal wrote a line: %d lines, want 2", len(got))
	}
	if st, _ := in.Do(t, "POST", "/v1/enrollment-tokens", &adm, map[string]any{"uses": 1, "scope": 999999999}); st != 404 {
		t.Fatalf("unknown scope: %d, want 404", st)
	}
	wantAudit(t, in, "create not_found", create, 3, "not_found", adm.Name, "")

	if st, _ := in.Do(t, "POST", "/v1/enrollment-tokens", &non, map[string]any{"uses": 1}); st != 403 {
		t.Fatalf("non-admin create: %d, want 403", st)
	}
	if st, _ := in.Do(t, "POST", "/v1/enrollment-tokens", nil, map[string]any{"uses": 1}); st != 401 {
		t.Fatalf("anonymous create: %d, want 401", st)
	}
	if got := auditLines(t, in, create); len(got) != 3 {
		t.Fatalf("refused callers changed the create lines: %d, want 3", len(got))
	}

	// Revoke: unknown token, success, a non-administrator.
	if st, _ := in.Do(t, "POST", "/v1/enrollment-tokens/999999999/revoke", &adm, nil); st != 404 {
		t.Fatalf("revoke unknown: %d, want 404", st)
	}
	wantAudit(t, in, "revoke not_found", revoke, 1, "not_found", adm.Name, "999999999")
	if st, _ := in.Do(t, "POST", fmt.Sprintf("/v1/enrollment-tokens/%s/revoke", id), &non, nil); st != 403 {
		t.Fatalf("non-admin revoke: %d, want 403", st)
	}
	if st, _ := in.Do(t, "POST", fmt.Sprintf("/v1/enrollment-tokens/%s/revoke", id), nil, nil); st != 401 {
		t.Fatalf("anonymous revoke: %d, want 401", st)
	}
	wantAudit(t, in, "revoke refused callers", revoke, 1, "not_found", adm.Name, "999999999")
	if st, _ := in.Do(t, "POST", fmt.Sprintf("/v1/enrollment-tokens/%s/revoke", id), &adm, nil); st != 200 {
		t.Fatalf("revoke: %d, want 200", st)
	}
	wantAudit(t, in, "revoke ok", revoke, 2, "ok", adm.Name, id)
}

func TestRule_log_05_Outcomes_ResetCredential(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	non := fixture.NewAgent(t, in.Env)
	retired := fixture.NewAgent(t, in.Env)
	const op = "reset_credential"
	p := in.Store.Dialect().Placeholder
	if _, err := in.Store.SQL().ExecContext(t.Context(),
		"UPDATE identities SET retired_at = "+in.Store.Dialect().Now()+" WHERE id = "+p(1), retired.ID); err != nil { //nolint:gosec // dialect text and placeholder only; id is bound
		t.Fatal(err)
	}
	reset := func(a *fixture.Agent, id string) int {
		st, _ := in.Do(t, "POST", "/v1/identities/"+id+"/reset-credential", a, nil)
		return st
	}

	if st := reset(&adm, strconv.FormatInt(retired.ID, 10)); st != 409 {
		t.Fatalf("retired: %d, want 409", st)
	}
	wantAudit(t, in, "conflict", op, 1, "conflict", adm.Name, strconv.FormatInt(retired.ID, 10))
	if st := reset(&adm, "999999999"); st != 404 {
		t.Fatalf("missing: %d, want 404", st)
	}
	wantAudit(t, in, "not_found", op, 2, "not_found", adm.Name, "999999999")
	// A bad session header is refused after the target is known.
	if st, _ := in.Do(t, "POST", "/v1/identities/999999999/reset-credential", &adm, nil, "Agentmesh-Session", "999999999"); st != 404 {
		t.Fatalf("bad session: %d, want 404", st)
	}
	wantAudit(t, in, "bad session", op, 3, "not_found", adm.Name, "999999999")
	// Id 0 is refused by the schema before the handler: no line.
	if st := reset(&adm, "0"); st != 400 {
		t.Fatalf("id 0: %d, want 400", st)
	}
	if got := auditLines(t, in, op); len(got) != 3 {
		t.Fatalf("a middleware refusal wrote a line: %d lines, want 3", len(got))
	}

	live := fixture.NewAgent(t, in.Env)
	if st := reset(&non, strconv.FormatInt(live.ID, 10)); st != 403 {
		t.Fatalf("non-admin: %d, want 403", st)
	}
	if st := reset(nil, strconv.FormatInt(live.ID, 10)); st != 401 {
		t.Fatalf("anonymous: %d, want 401", st)
	}
	if got := auditLines(t, in, op); len(got) != 3 {
		t.Fatalf("refused callers changed the audit lines: %d, want 3", len(got))
	}
	if st := reset(&adm, strconv.FormatInt(live.ID, 10)); st != 200 {
		t.Fatalf("success: %d, want 200", st)
	}
	wantAudit(t, in, "ok", op, 4, "ok", adm.Name, strconv.FormatInt(live.ID, 10))
	if got := auditLines(t, in, op); got[3]["target_name"] != live.Name {
		t.Fatalf("success line %v, want target_name %q", got[3], live.Name)
	} else if got[0]["target_name"] != nil {
		t.Fatalf("a failed attempt logged target_name: %v", got[0])
	}
}
