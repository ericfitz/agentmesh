//go:build store

package storetest

import "testing"

// The pair's worst case stays within the database's real session limits:
// UNVERIFIED until this runs on the ADB (PairSessionBudget's comment).
func TestPair_OracleSessionLimit(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		if env.Engine != "oracle" {
			t.Skip("the session limits are an Oracle matter")
		}
		lim, err := env.OracleSessionLimits(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range lim.Notes {
			t.Log(n)
		}
		t.Logf("profile limit %d, instance sessions %d (-1 unlimited, -2 not read)", lim.Profile, lim.Instance)
		worst := int64(env.PairSessions(env.PairPoolSize()))
		smallest := int64(-1)
		for _, l := range []int64{lim.Profile, lim.Instance} {
			if l >= 0 && (smallest < 0 || l < smallest) {
				smallest = l
			}
		}
		if lim.Profile == -2 && lim.Instance == -2 {
			t.Fatal("neither session limit could be read as the test admin: the budget stays unverified")
		}
		if smallest >= 0 && worst > smallest {
			t.Errorf("a pair's worst case %d sessions exceeds the smaller limit %d: lower PairSessionBudget", worst, smallest)
		}
		if int64(PairSessionBudget) > smallest && smallest >= 0 {
			t.Errorf("PairSessionBudget %d exceeds the smaller limit %d", PairSessionBudget, smallest)
		}
	})
}
