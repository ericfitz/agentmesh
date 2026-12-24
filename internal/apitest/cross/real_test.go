//go:build apitest

package cross

import (
	"testing"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

const taskPath = "/v1/channels/1/tasks/1"

func TestStartReal_Liveness(t *testing.T) {
	in := apitest.StartReal(t)
	if status, _ := in.Do(t, "GET", "/livez", nil, nil); status != 200 {
		t.Errorf("/livez: %d", status)
	}
	a := fixture.NewAgent(t, in.Env)
	// updateTask stays outside the slice: 501 with the agent's token, 401 without.
	status, raw := in.Do(t, "PATCH", taskPath, &a, map[string]any{}, "Content-Type", "application/merge-patch+json")
	if status != 501 {
		t.Fatalf("updateTask with a token: %d %s", status, apitest.Redact(raw))
	}
	if code, retryable, _ := in.Problem(t, raw); code != "not_implemented" || retryable {
		t.Errorf("updateTask: code %q retryable %v", code, retryable)
	}
	if status, _ := in.Do(t, "PATCH", taskPath, nil, map[string]any{}, "Content-Type", "application/merge-patch+json"); status != 401 {
		t.Errorf("updateTask without a token: %d", status)
	}
}

// A pair's pools, pollers and the owner connection stay within the budget, and
// both instances serve.
func TestStartRealPair_SessionBudget(t *testing.T) {
	a, b := apitest.StartRealPair(t)
	if n := apitest.PairWorstCase(a, b); n > apitest.PairSessionBudget {
		t.Errorf("a pair holds up to %d sessions, budget %d", n, apitest.PairSessionBudget)
	}
	if a.MaxConns < 2 || b.MaxConns < 2 {
		t.Errorf("pools of %d and %d", a.MaxConns, b.MaxConns)
	}
	for name, in := range map[string]*apitest.Instance{"a": a, "b": b} {
		if status, _ := in.Do(t, "GET", "/livez", nil, nil); status != 200 {
			t.Errorf("instance %s /livez: %d", name, status)
		}
	}
	ag := fixture.NewAgent(t, a.Env)
	if status, _ := b.Do(t, "PATCH", taskPath, &ag, map[string]any{}, "Content-Type", "application/merge-patch+json"); status != 501 {
		t.Errorf("the second instance authenticates a token minted through the store: %d", status)
	}
}

// The issuer (identity-29) of a real instance is the origin it serves.
func TestStartReal_IssuerIsItsOrigin(t *testing.T) {
	in := apitest.StartReal(t)
	if in.Issuer == "" || in.Issuer != in.URL {
		t.Errorf("issuer %q, base URL %q", in.Issuer, in.URL)
	}
	a, b := apitest.StartRealPair(t)
	if a.Issuer != a.URL || b.Issuer != b.URL || a.Issuer == b.Issuer {
		t.Errorf("pair issuers %q %q, URLs %q %q", a.Issuer, b.Issuer, a.URL, b.URL)
	}
}
