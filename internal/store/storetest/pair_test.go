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
	// 3+3 pools, 2 pollers, owner 2, runtime 4.
	if got := env.PairSessions(pool); got != 2*(pool+1)+ownerPoolCap+runtimePoolCap {
		t.Errorf("worst case %d does not count both pollers, the owner pool and the runtime pool", got)
	}
}
