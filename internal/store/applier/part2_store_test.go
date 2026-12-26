//go:build store

package applier_test

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/schema"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// seeded reads what the schema seeds: the counters rows with their clock,
// the lock rows and the identities, as comparable strings.
func (f *fx) seeded() map[string][]string {
	f.t.Helper()
	out := map[string][]string{}
	ctx := f.t.Context()
	rows, err := f.x.Owner.QueryContext(ctx, "SELECT name, value, last_created_at FROM counters")
	if err != nil {
		f.t.Fatalf("read counters: %s", f.safe(err))
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		var value int64
		var at time.Time
		if err := rows.Scan(&name, &value, &at); err != nil {
			f.t.Fatalf("read counters: %s", f.safe(err))
		}
		out["counters"] = append(out["counters"], fmt.Sprintf("%s=%d@%d", name, value, at.UnixMilli()))
	}
	if err := rows.Err(); err != nil {
		f.t.Fatalf("read counters: %s", f.safe(err))
	}
	out["lock_rows"] = f.strings("SELECT name FROM lock_rows")
	out["identities"] = f.strings("SELECT name || ':' || kind FROM identities")
	for _, v := range out {
		slices.Sort(v)
	}
	return out
}

// TestSchema_ApplyTwice shares one real fresh apply and one immediate second
// apply per engine on isolated extra owner 1. Subtests must stay serial (never
// call t.Parallel) and must never read the live owner through f: they use only
// the values captured before the first t.Run.
func TestSchema_ApplyTwice(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("")
		first := f.mustApply(f.opts("fresh", files))
		freshLease := f.lease()
		freshSnap := f.snapshot()
		freshSeeds := f.seeded()

		second := f.mustApply(f.opts("again", files))
		secondSnap := f.snapshot()
		secondSeeds := f.seeded()

		t.Run("fresh_result_and_seeds", func(t *testing.T) {
			if first.FromVersion != 0 || first.ToVersion != schema.Version() {
				t.Fatalf("fresh apply = %+v, want 0 to schema.Version %d", first, schema.Version())
			}
			if got := freshSeeds["lock_rows"]; !slices.Equal(got, []string{"admins", "bootstrap"}) {
				t.Fatalf("lock rows %q, want admins and bootstrap", got)
			}
			if got := freshSeeds["identities"]; !slices.Equal(got, []string{"server:server"}) {
				t.Fatalf("identities %q, want the server identity alone", got)
			}
			if len(freshSeeds["counters"]) != 3 {
				t.Fatalf("counters %q, want three rows", freshSeeds["counters"])
			}
		})

		t.Run("fresh_releases_lease", func(t *testing.T) {
			if freshLease.Holder.Valid {
				t.Errorf("after fresh apply the holder is %q, want NULL", freshLease.Holder.String)
			}
		})

		t.Run("second_run_applies_nothing", func(t *testing.T) {
			if second.Statements != 0 || second.FromVersion != schema.Version() || second.ToVersion != schema.Version() {
				t.Fatalf("second apply = %+v, want no statements at version %d", second, schema.Version())
			}
			if !reflect.DeepEqual(secondSnap, freshSnap) {
				t.Errorf("the catalog changed on the second apply")
			}
			if !reflect.DeepEqual(secondSeeds, freshSeeds) {
				t.Errorf("the seeds changed on the second apply:\n got %v\nwant %v", secondSeeds, freshSeeds)
			}
		})
	})
}
