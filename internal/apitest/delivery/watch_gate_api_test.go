//go:build apitest

package delivery

import (
	"testing"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

// api-30 charges a watch to the identity, shared across its sessions.
// api-32's per-address limit applies to the OAuth endpoints only.
func TestRule_api_30_WatchRequests(t *testing.T) {
	in := apitest.StartRealWithAddressLimit(t, 1, func(c *config.Config) { c.RateRequestsPerMinute = 1 })
	a, b := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	first := fixture.OpenSession(t, in.Env, a)
	second := fixture.OpenSession(t, in.Env, a)
	other := fixture.OpenSession(t, in.Env, b)
	watch := func(who *fixture.Agent, id string) (int, []byte) {
		return in.Do(t, "GET", sessionsPath+"/"+id+"/watch?timeout=1", who, nil)
	}
	firstStatus, firstRaw := watch(&a, first)
	watchAnswer{status: firstStatus, raw: firstRaw}.checkTimeout(t)
	status, raw := watch(&a, second)
	if status != 429 {
		t.Fatalf("same identity, another session: HTTP %d, want 429", status)
	}
	if code, retry, _ := in.Problem(t, raw); code != "rate_limited" || !retry {
		t.Fatalf("rate response code=%q retryable=%v", code, retry)
	}
	status, raw = watch(&b, other)
	watchAnswer{status: status, raw: raw}.checkTimeout(t)
}
