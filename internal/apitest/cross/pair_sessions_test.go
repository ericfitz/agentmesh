//go:build apitest

package cross

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// A pair under concurrent load holds no more sessions than PairSessionBudget:
// the run users' sessions, counted in GV$SESSION as the test admin, plus the
// admin's own pinned sessions. The count must be readable: the test fails when
// it is not, and never passes having checked nothing.
//
// What it proves: no unaccounted session (an extra pool, a leak). The request
// handler used here answers 501 without taking a connection, so each pool
// reaches only AuthLookups of its connections (half the pool) plus its poller;
// the pool caps themselves are database/sql limits. Each request takes a token
// lookup, so a 501 shows authentication ran on the pool.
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

	// The load matches each instance's token-lookup slots (api-34): more
	// concurrent requests than slots are refused with 503 by design, which
	// would prove nothing about the pool. Every request must reach the 501
	// handler, so every one took a token lookup on its instance's pool.
	slots := config.Config{DBMaxOpenConns: a.MaxConns}.AuthLookups()
	workers := 2 * slots
	const perWorker = 60
	requests := workers * perWorker
	var load sync.WaitGroup
	var bad atomic.Int64
	var firstBad atomic.Value
	for w := range workers {
		load.Add(1)
		go func() {
			defer load.Done()
			in := a
			if w%2 == 1 {
				in = b
			}
			for range perWorker {
				// Authenticated: every request takes a token lookup on the pool.
				status, _, err := in.TryDo(t.Context(), "PATCH", taskPath, &agent, map[string]any{}, "Content-Type", "application/merge-patch+json")
				if err != nil || status != http.StatusNotImplemented {
					bad.Add(1)
					firstBad.CompareAndSwap(nil, fmt.Sprintf("status %d, error %v", status, err))
				}
			}
		}()
	}
	load.Wait()
	close(stop)
	sampler.Wait()
	sample()
	if n := bad.Load(); n > 0 {
		t.Errorf("%d of %d requests did not answer 501 (the first: %v): the load did not reach the token lookup", n, requests, firstBad.Load())
	}

	// Idle sessions stay pooled after the load: both instances' lookups and
	// pollers must be visible in the last count.
	if n, err := env.CountSessions(t.Context(), env.RunUsers()...); err != nil {
		t.Errorf("the session count could not be read: %v", err)
	} else if want := 2 * (slots + 1); n < want {
		t.Errorf("%d run-user sessions after the load, want at least %d: the load did not use both instances' pools", n, want)
	}

	total := int(peak.Load()) + storetest.AdminSessions
	t.Logf("peak %d run-user sessions + %d admin = %d; budget %d, worst case %d, documented cap %d",
		peak.Load(), storetest.AdminSessions, total, apitest.PairSessionBudget, apitest.PairWorstCase(a, b), storetest.OracleSessionCap)
	if total > apitest.PairSessionBudget {
		t.Errorf("the pair held %d sessions under load, over PairSessionBudget %d", total, apitest.PairSessionBudget)
	}
}
