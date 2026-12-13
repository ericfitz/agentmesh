package storetest

import "testing"

// The pair arithmetic: with the budget, the pools leave the worst case within it.
func TestPair_Sizing(t *testing.T) {
	env := &Env{}
	env.Config.MaxOpenConns = runtimePoolCap
	pool := env.PairPoolSize()
	if pool < 2 {
		t.Fatalf("pool size %d: db_max_open_conns is at least 2", pool)
	}
	if got := env.PairSessions(pool); got > PairSessionBudget {
		t.Errorf("worst case %d over the budget %d", got, PairSessionBudget)
	}
	if got := env.PairSessions(pool + 1); got <= PairSessionBudget {
		t.Errorf("a larger pool (%d sessions) would still fit: the size is not the largest", got)
	}
	if got := env.PairSessions(pool); got != 2*(pool+1)+ownerPoolCap+runtimePoolCap+AdminSessions {
		t.Errorf("worst case %d does not count both pollers, the owner pool, the runtime pool and the admin", got)
	}
	// A second suite at once still fits under the documented cap.
	if got := env.PairSessions(pool) + ConcurrentSuiteSessions; got > OracleSessionCap {
		t.Errorf("a pair and one more suite hold %d, over the cap %d", got, OracleSessionCap)
	}
	// Two pairs at once fit under the cap, and a pair leaves 16 for a store suite.
	if got := 2 * env.PairSessions(pool); got > OracleSessionCap {
		t.Errorf("two pairs hold %d, over the cap %d", got, OracleSessionCap)
	}
	if left := OracleSessionCap - env.PairSessions(pool); left < 16 {
		t.Errorf("a pair leaves %d sessions for a store suite, want at least 16", left)
	}
}
