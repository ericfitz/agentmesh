//go:build store

package sharedsettings_test

import (
	"database/sql"
	"sync"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/sharedsettings"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

func TestSharedSettings_Record(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		a, b := env.Unique("ss_a"), env.Unique("ss_b")
		rec := func(m map[string]string) []sharedsettings.Mismatch {
			t.Helper()
			got, err := sharedsettings.Record(ctx, env.DB, m)
			if err != nil {
				t.Fatal(env.DB.Describe("record", err))
			}
			return got
		}
		if got := rec(map[string]string{a: "one", b: "x"}); len(got) != 0 {
			t.Fatalf("a first call reported %v", got)
		}
		if got := rec(map[string]string{a: "one", b: "x"}); len(got) != 0 {
			t.Fatalf("the same values reported %v", got)
		}
		got := rec(map[string]string{a: "two", b: "x"})
		if len(got) != 1 || got[0] != (sharedsettings.Mismatch{Name: a, Recorded: "one", Mine: "two"}) {
			t.Fatalf("a changed value reported %v", got)
		}
		if got := rec(map[string]string{a: "two", b: "x"}); len(got) != 0 {
			t.Fatalf("a recorded change reported again: %v", got)
		}
		// An empty set records nothing and reports nothing.
		if got := rec(nil); len(got) != 0 {
			t.Fatalf("no values reported %v", got)
		}
	})
}

func TestSharedSettings_Record_TwoPoolsAtOnce(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		second := env.SecondPool(t)
		for round := range 5 {
			n1, n2 := env.Unique("ss_p"), env.Unique("ss_q")
			vals := map[string]string{n1: "v", n2: "w"}
			errs := make([]error, 2)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); _, errs[0] = sharedsettings.Record(ctx, env.DB, vals) }()
			go func() { defer wg.Done(); _, errs[1] = sharedsettings.Record(ctx, second, vals) }()
			wg.Wait()
			for i, err := range errs {
				if err != nil {
					t.Fatalf("round %d, pool %d: %v", round, i, env.DB.Describe("record", err))
				}
			}
			// Both agreed: a third call sees no difference.
			got, err := sharedsettings.Record(ctx, env.DB, vals)
			if err != nil || len(got) != 0 {
				t.Fatalf("round %d: after two at once, %v, %v", round, got, err)
			}
		}
	})
}

// A value Oracle would store as NULL or either engine would refuse is refused first.
func TestSharedSettings_Record_RefusesBadInput(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		for name, m := range map[string]map[string]string{
			"empty value": {env.Unique("ss"): ""},
			"empty name":  {"": "v"},
			"long name":   {string(make([]byte, 64)): "v"},
		} {
			if _, err := sharedsettings.Record(t.Context(), env.DB, m); err == nil {
				t.Errorf("%s: accepted", name)
			}
		}
		long := make([]byte, 257)
		for i := range long {
			long[i] = 'a'
		}
		if _, err := sharedsettings.Record(t.Context(), env.DB, map[string]string{env.Unique("ss"): string(long)}); err == nil {
			t.Error("a 257-byte value: accepted")
		}
	})
}

// Two sessions insert one new name: the loser waits for the winner's uncommitted
// key, then runs again and reports the difference against the committed value.
func TestSharedSettings_Record_WaitsForUncommittedInsert(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		second := env.SecondPool(t)
		name := env.Unique("ss_w")
		d := second.Dialect()
		inserted, release := make(chan struct{}), make(chan struct{})
		held := make(chan error, 1)
		go func() {
			held <- second.InTx(ctx, func(tx *sql.Tx) error {
				q := "INSERT INTO shared_settings (name, value, updated_at) VALUES (" + d.Placeholder(1) + ", " + d.Placeholder(2) + ", " + d.Now() + ")" //nolint:gosec // dialect text only; the values are bound
				if _, err := tx.ExecContext(ctx, q, name, "committed"); err != nil {
					return err
				}
				close(inserted)
				<-release
				return nil
			})
		}()
		select {
		case <-inserted:
		case err := <-held:
			t.Fatalf("the holder ended early: %v", err)
		}
		type result struct {
			got []sharedsettings.Mismatch
			err error
		}
		done := make(chan result, 1)
		recErr := make(chan error, 1)
		go func() {
			got, err := sharedsettings.Record(ctx, env.DB, map[string]string{name: "mine"})
			recErr <- err
			done <- result{got, err}
		}()
		env.WaitForLockWaiter(t, recErr)
		close(release)
		if err := <-held; err != nil {
			t.Fatal(second.Describe("holder", err))
		}
		r := <-done
		if r.err != nil {
			t.Fatal(env.DB.Describe("record", r.err))
		}
		if len(r.got) != 1 || r.got[0] != (sharedsettings.Mismatch{Name: name, Recorded: "committed", Mine: "mine"}) {
			t.Fatalf("reported %v", r.got)
		}
	})
}

// Two pools recording different values of one name at once report one
// difference in total: one wins the insert, the other sees it.
func TestSharedSettings_Record_DifferentValuesAtOnce(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		second := env.SecondPool(t)
		for round := range 5 {
			name := env.Unique("ss_d")
			var wg sync.WaitGroup
			var got [2][]sharedsettings.Mismatch
			var errs [2]error
			wg.Add(2)
			go func() {
				defer wg.Done()
				got[0], errs[0] = sharedsettings.Record(ctx, env.DB, map[string]string{name: "one"})
			}()
			go func() {
				defer wg.Done()
				got[1], errs[1] = sharedsettings.Record(ctx, second, map[string]string{name: "two"})
			}()
			wg.Wait()
			if errs[0] != nil || errs[1] != nil {
				t.Fatalf("round %d: %v, %v", round, errs[0], errs[1])
			}
			if n := len(got[0]) + len(got[1]); n != 1 {
				t.Fatalf("round %d: %d differences reported (%v, %v), want 1", round, n, got[0], got[1])
			}
		}
	})
}
