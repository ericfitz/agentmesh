//go:build store

package tasks

import (
	"errors"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// freeLease sets the lease row to no holder and a passed time.
func freeLease(t *testing.T, env *storetest.Env) {
	t.Helper()
	d := env.DB.Dialect()
	ownerExec(t, env, "UPDATE maintenance_lease SET holder = NULL, expires_at = "+d.NowPlusMillis(d.Placeholder(1)), int64(-1000)) //nolint:gosec // dialect text only
}

func TestRule_health_05_Lease(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		freeLease(t, env)
		t.Cleanup(func() { freeLease(t, env) })
		s, d := newStore(env), env.DB.Dialect()
		takes := func(holder string, want bool) {
			t.Helper()
			got, err := s.TakeLease(t.Context(), holder, time.Minute)
			check(t, err)
			if got != want {
				t.Fatalf("take by %s = %v, want %v", holder, got, want)
			}
		}
		held := func(holder string) bool {
			return ownerInt(t, env, "SELECT COUNT(*) FROM maintenance_lease WHERE holder = "+d.Placeholder(1), holder) == 1
		}
		takes("one", true)
		// expires_at is the database clock plus the time to live.
		within := "SELECT COUNT(*) FROM maintenance_lease WHERE expires_at > " + d.NowPlusMillis(d.Placeholder(1))
		within += " AND expires_at <= " + d.NowPlusMillis(d.Placeholder(2))
		if ownerInt(t, env, within, int64(59_000), int64(61_000)) != 1 {
			t.Fatal("expires_at is not a minute ahead")
		}
		takes("one", true)
		takes("two", false)
		check(t, s.ReleaseLease(t.Context(), "two"))
		if !held("one") {
			t.Fatal("another holder's release freed the lease")
		}
		takes("two", false)
		ownerExec(t, env, "UPDATE maintenance_lease SET expires_at = "+d.NowPlusMillis(d.Placeholder(1)), int64(-1000)) //nolint:gosec // dialect text only
		takes("two", true)
		check(t, s.ReleaseLease(t.Context(), "two"))
		if ownerInt(t, env, "SELECT COUNT(holder) FROM maintenance_lease") != 0 {
			t.Fatal("a release left a holder")
		}
		takes("one", true)
	})
}

func TestRule_health_05_Pass(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := fixture.NewAgent(t, env)
		list, other := fixture.NewCleanedTaskList(t, env, x), fixture.NewCleanedTaskList(t, env, x)
		a, s := actor(t, env, x), newStore(env)
		abandoned := func(on int64) int64 {
			t.Helper()
			id := running(t, env, on, a, fixture.NewAgent(t, env).ID, nil)
			age(t, env, id, time.Hour)
			return id
		}
		gone := abandoned(list)
		later := time.Now().UTC().Add(time.Hour)
		deferred := add(t, env, other, a, NewTask{Subject: "s", Deferral: Deferral{Until: &later}})
		passDeferral(t, env, deferred)

		_, err := s.Current(t.Context())
		check(t, err)
		if head(t, env, gone).Revision != 2 || head(t, env, deferred).Revision != 1 {
			t.Fatal("a Current of no list wrote")
		}
		check(t, s.Pass(t.Context()))
		server := ownerInt(t, env, "SELECT id FROM identities WHERE name = 'server'")
		if r := head(t, env, gone); r.Status != "pending" || r.OwnerID != nil || r.UpdatedBy != server {
			t.Errorf("the abandoned task = %+v", r)
		}
		if r := head(t, env, deferred); r.DeferredUntil != nil || r.Revision != 2 || r.UpdatedBy != server {
			t.Errorf("the deferred task = %+v", r)
		}
		want := [2][3]int64{rows(t, env, list), rows(t, env, other)}
		check(t, s.Pass(t.Context()))
		if got := [2][3]int64{rows(t, env, list), rows(t, env, other)}; got != want {
			t.Errorf("a second pass wrote: %v, want %v", got, want)
		}

		// The unfinished list has the lower id, so it is swept first.
		first, second := abandoned(list), abandoned(list)
		third := abandoned(other)
		s.batch, s.sweeps = 1, 1
		if err := s.Pass(t.Context()); !errors.Is(err, ErrUnfinished) {
			t.Fatalf("Pass = %v", err)
		}
		if head(t, env, first).Status != "pending" || head(t, env, second).Status != "in_progress" || head(t, env, third).Status != "pending" {
			t.Fatal("Pass did not sweep one of the first list and the other list")
		}
		s.sweeps = 2
		check(t, s.Pass(t.Context()))
		if head(t, env, second).Status != "pending" {
			t.Error("the next pass did not go on")
		}
	})
}
