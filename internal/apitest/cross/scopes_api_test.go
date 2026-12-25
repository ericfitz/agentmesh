//go:build apitest

package cross

import (
	"strconv"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

const scopesPath = "/v1/scopes"

func TestRule_access_33_CreateScope(t *testing.T) {
	in := apitest.StartReal(t)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	name := in.Env.Unique("team")
	before := len(in.LogText())
	var scope api.Scope
	if st := in.JSON(t, "POST", scopesPath, &admin, map[string]string{"name": name}, &scope); st != 201 {
		t.Fatalf("create HTTP %d", st)
	}
	if scope.Id <= 0 || scope.Name != name || scope.State != "open" || time.Time(scope.CreatedAt).IsZero() || scope.DoneAt != nil || scope.RetiredAt != nil {
		t.Fatalf("scope %+v", scope)
	}
	// Before any channel exists under it, so the name itself is what is taken.
	st, raw := in.Do(t, "POST", scopesPath, &admin, map[string]string{"name": name})
	requireProblem(t, st, raw, 409, "conflict", false)
	audits := auditLinesFrom(t, in.LogText()[before:])
	if len(audits) != 2 || audits[0]["outcome"] != "ok" || audits[0]["target"] != strconv.FormatInt(scope.Id, 10) ||
		audits[1]["operation"] != "create_scope" || audits[1]["outcome"] != "conflict" || audits[1]["target_name"] != name {
		t.Fatalf("audit lines %v, want ok for scope %d, then one conflict", audits, scope.Id)
	}
	// The scope is usable at once: the controller provisions a team in it.
	var ch api.Channel
	if st := in.JSON(t, "POST", "/v1/channels", &admin, map[string]string{"name": name + "/chat", "kind": "chat"}, &ch); st != 201 || ch.Scope == nil || *ch.Scope != scope.Id {
		t.Fatalf("channel in the new scope: HTTP %d %+v", st, ch)
	}
	prefix := in.Env.Unique("used")
	createChat(t, in, admin, prefix+"/chat")
	for _, tc := range []struct {
		label, name, code string
		status            int
	}{
		{"channel prefix", prefix, "conflict", 409},
		{"reserved", "general", "validation", 400},
	} {
		t.Run(tc.label, func(t *testing.T) {
			st, raw := in.Do(t, "POST", scopesPath, &admin, map[string]string{"name": tc.name})
			requireProblem(t, st, raw, tc.status, tc.code, false)
		})
	}
}

// An administrator demoted while the request waits for its locks creates nothing.
func TestCreateScope_AfterActorDemoted(t *testing.T) {
	in := apitest.StartReal(t)
	fixture.NewAgent(t, in.Env, fixture.WithAdmin()) // preserve a live administrator
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	name := in.Env.Unique("demoted")
	st, raw := pausedDo(t, in, admin, "POST", scopesPath, map[string]string{"name": name}, "chat.create_scope.before_lock",
		func() { changeAdmin(t, in, admin, false) })
	requireProblem(t, st, raw, 403, "forbidden", false)
	checkCount(t, in, 0, "SELECT COUNT(*) FROM scopes WHERE name="+in.Env.DB.Dialect().Placeholder(1), name)
}

// A scope created while a channel under its name is being created waits for it
// and is refused (access-33). TestChannels_NewScopeClaimsPrefix is the other order.
func TestRule_access_33_ChannelClaimsPrefix(t *testing.T) {
	in := apitest.StartReal(t)
	// Two callers, so the wait is for the prefix and not for one caller's row.
	a, b := fixture.NewAgent(t, in.Env, fixture.WithAdmin()), fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	name := in.Env.Unique("race")
	second, waiting := make(chan raceOutcome, 1), make(chan error, 1)
	st, _ := pausedDo(t, in, a, "POST", "/v1/channels", map[string]string{"name": name + "/chat", "kind": "chat"}, "channels.create.after_insert", func() {
		go func() {
			st, raw, err := in.TryDo(t.Context(), "POST", scopesPath, &b, map[string]string{"name": name})
			second <- raceOutcome{st, raw, err}
			waiting <- err
		}()
		in.Env.WaitForLockWaiter(t, waiting)
	})
	if st != 201 {
		t.Fatalf("channel HTTP %d, want 201", st)
	}
	r := <-second
	if r.err != nil {
		t.Fatal("create_scope: transport failed")
	}
	requireProblem(t, r.status, r.raw, 409, "conflict", false)
	checkCount(t, in, 0, "SELECT COUNT(*) FROM scopes WHERE name="+in.Env.DB.Dialect().Placeholder(1), name)
}
