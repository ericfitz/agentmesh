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

// seeded reads what 0001 and 0002 seed: the counters rows with their clock,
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

// TestSchema_0002ApplyTwice: applying the embedded files to a schema that is
// already at version 2 changes no catalog row and no seeded row, and a
// schema built from 0001 alone reaches version 2 with the catalog of a fresh
// apply.
func TestSchema_0002ApplyTwice(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("")
		if len(files) != 2 {
			t.Fatalf("the product schema has %d files, want 2", len(files))
		}
		first := f.mustApply(f.opts("fresh", files))
		if first.FromVersion != 0 || first.ToVersion != 2 {
			t.Fatalf("fresh apply = %+v, want 0 to 2", first)
		}
		freshSnap, freshSeeds := f.snapshot(), f.seeded()
		if got := freshSeeds["lock_rows"]; !slices.Equal(got, []string{"admins", "bootstrap"}) {
			t.Fatalf("lock rows %q, want admins and bootstrap", got)
		}
		if got := freshSeeds["identities"]; !slices.Equal(got, []string{"server:server"}) {
			t.Fatalf("identities %q, want the server identity alone", got)
		}
		if len(freshSeeds["counters"]) != 2 {
			t.Fatalf("counters %q, want two rows", freshSeeds["counters"])
		}

		// Second run on a schema at version 2: nothing runs, nothing changes.
		second := f.mustApply(f.opts("again", files))
		if second.Statements != 0 || second.FromVersion != 2 || second.ToVersion != 2 {
			t.Fatalf("second apply = %+v, want no statements at version 2", second)
		}
		if got := f.snapshot(); !reflect.DeepEqual(got, freshSnap) {
			t.Errorf("the catalog changed on the second apply")
		}
		if got := f.seeded(); !reflect.DeepEqual(got, freshSeeds) {
			t.Errorf("the seeds changed on the second apply:\n got %v\nwant %v", got, freshSeeds)
		}

		// A schema built from 0001 alone reaches version 2.
		f.wipe()
		one := f.mustApply(f.opts("one", files[:1]))
		if one.ToVersion != 1 {
			t.Fatalf("0001 alone = %+v, want version 1", one)
		}
		up := f.mustApply(f.opts("up", files))
		if up.FromVersion != 1 || up.ToVersion != 2 || up.Statements != len(files[1].Statements) {
			t.Fatalf("upgrade = %+v, want 1 to 2 with %d statements", up, len(files[1].Statements))
		}
		if got := f.snapshot(); !reflect.DeepEqual(got, freshSnap) {
			t.Errorf("the upgraded catalog differs from a fresh apply's")
		}
		upSeeds := f.seeded()
		for _, k := range []string{"lock_rows", "identities"} {
			if !reflect.DeepEqual(upSeeds[k], freshSeeds[k]) {
				t.Errorf("%s after the upgrade = %v, want %v", k, upSeeds[k], freshSeeds[k])
			}
		}
		if len(upSeeds["counters"]) != 2 {
			t.Errorf("counters after the upgrade = %v, want two rows with a clock", upSeeds["counters"])
		}
		for _, p := range f.progress() {
			if !p.Completed {
				t.Errorf("progress of file %d: %+v, want completed", p.Version, p)
			}
		}
		if got := f.version(); got != schema.Version() {
			t.Errorf("version %d, want %d", got, schema.Version())
		}
	})
}
