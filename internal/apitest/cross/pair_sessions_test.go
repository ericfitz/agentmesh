//go:build apitest

package cross

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// A pair under concurrent load holds no more sessions than PairSessionBudget:
// the run users' sessions, counted in GV$SESSION as the test admin, plus the
// admin's own pinned sessions. The count must be readable: the test fails when
// it is not, and never passes having checked nothing.
func TestStartRealPair_OracleSessionCount(t *testing.T) {
	e, err := apitest.Engine()
	if err != nil {
		t.Fatal(err)
	}
	if e != "oracle" {
		t.Skip("sessions are counted in GV$SESSION on Oracle only")
	}
	a, b := apitest.StartRealPair(t)
	env := a.Env
	agent := fixture.NewAgent(t, env)

	var peak atomic.Int64
	sample := func() {
		n, err := env.CountSessions(t.Context(), env.RunUsers()...)
		if err != nil {
			t.Errorf("the session count could not be read: %v", err)
			return
		}
		for {
			old := peak.Load()
			if int64(n) <= old || peak.CompareAndSwap(old, int64(n)) {
				return
			}
		}
	}
	sample()

	stop := make(chan struct{})
	var sampler sync.WaitGroup
	sampler.Add(1)
	go func() {
		defer sampler.Done()
		for {
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
				sample()
			}
		}
	}()

	var load sync.WaitGroup
	for w := range 32 {
		load.Add(1)
		go func() {
			defer load.Done()
			in := a
			if w%2 == 1 {
				in = b
			}
			for range 15 {
				// Authenticated: every request takes a token lookup on the pool.
				in.Do(t, "PATCH", taskPath, &agent, map[string]any{}, "Content-Type", "application/merge-patch+json")
			}
		}()
	}
	load.Wait()
	close(stop)
	sampler.Wait()
	sample()

	total := int(peak.Load()) + storetest.AdminSessions
	t.Logf("peak %d run-user sessions + %d admin = %d; budget %d, worst case %d, documented cap %d",
		peak.Load(), storetest.AdminSessions, total, apitest.PairSessionBudget, apitest.PairWorstCase(a, b), storetest.OracleSessionCap)
	if peak.Load() == 0 {
		t.Fatal("the count saw no run-user session: it checked nothing")
	}
	if total > apitest.PairSessionBudget {
		t.Errorf("the pair held %d sessions under load, over PairSessionBudget %d", total, apitest.PairSessionBudget)
	}
}
