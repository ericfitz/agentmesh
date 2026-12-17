//go:build store

package applier_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/applier"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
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
// already at the current version changes no catalog row and no seeded row,
// and a schema built from 0001 alone reaches the current version with the
// catalog of a fresh apply. Its constants follow the embedded files: with
// 0003 embedded they are 3, and the upgrade from 0001 runs 0002 and 0003.
func TestSchema_0002ApplyTwice(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("")
		if len(files) != 3 {
			t.Fatalf("the product schema has %d files, want 3", len(files))
		}
		first := f.mustApply(f.opts("fresh", files))
		if first.FromVersion != 0 || first.ToVersion != 3 {
			t.Fatalf("fresh apply = %+v, want 0 to 3", first)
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

		// Second run on a schema at version 3: nothing runs, nothing changes.
		second := f.mustApply(f.opts("again", files))
		if second.Statements != 0 || second.FromVersion != 3 || second.ToVersion != 3 {
			t.Fatalf("second apply = %+v, want no statements at version 3", second)
		}
		if got := f.snapshot(); !reflect.DeepEqual(got, freshSnap) {
			t.Errorf("the catalog changed on the second apply")
		}
		if got := f.seeded(); !reflect.DeepEqual(got, freshSeeds) {
			t.Errorf("the seeds changed on the second apply:\n got %v\nwant %v", got, freshSeeds)
		}

		// A schema built from 0001 alone reaches version 3.
		f.wipe()
		one := f.mustApply(f.opts("one", files[:1]))
		if one.ToVersion != 1 {
			t.Fatalf("0001 alone = %+v, want version 1", one)
		}
		up := f.mustApply(f.opts("up", files))
		if want := len(files[1].Statements) + len(files[2].Statements); up.FromVersion != 1 || up.ToVersion != 3 || up.Statements != want {
			t.Fatalf("upgrade = %+v, want 1 to 3 with %d statements", up, want)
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

// graceObjects reports whether reg_tokens has the grace_until column and
// regt_grace_ix on (identity_id, grace_until).
func (f *fx) graceObjects() (column, index bool) {
	f.t.Helper()
	tbl, ok := f.snapshot().Table("reg_tokens")
	if !ok {
		f.t.Fatal("reg_tokens is missing")
	}
	for _, c := range tbl.Columns {
		column = column || c.Name == "grace_until"
	}
	for _, ix := range tbl.Indexes {
		index = index || (ix.Name == "regt_grace_ix" && slices.Equal(ix.Columns, []string{"identity_id", "grace_until"}) && !ix.Unique)
	}
	return column, index
}

// TestSchema_0003ApplyTwice: 0003 adds reg_tokens.grace_until and
// regt_grace_ix; a second apply runs nothing; an upgrade from 0002 reaches
// the catalog of a fresh apply; and a run that stopped before either
// statement, whose statement was then run by hand (the unrecorded-statement
// leftover), resumes and counts it done.
func TestSchema_0003ApplyTwice(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("")
		if len(files) != 3 {
			t.Fatalf("the product schema has %d files, want 3", len(files))
		}
		f.mustApply(f.opts("fresh", files))
		if c, i := f.graceObjects(); !c || !i {
			t.Fatalf("fresh apply: column %v, index %v, want both", c, i)
		}
		freshSnap := f.snapshot()
		if second := f.mustApply(f.opts("again", files)); second.Statements != 0 || second.FromVersion != 3 || second.ToVersion != 3 {
			t.Fatalf("second apply = %+v, want no statements at version 3", second)
		}
		if !reflect.DeepEqual(f.snapshot(), freshSnap) {
			t.Errorf("the catalog changed on the second apply")
		}

		// An upgrade from 0002 alone.
		f.wipe()
		f.mustApply(f.opts("two", files[:2]))
		if c, i := f.graceObjects(); c || i {
			t.Fatalf("at 0002: column %v, index %v, want neither", c, i)
		}
		up := f.mustApply(f.opts("up", files))
		if up.FromVersion != 2 || up.ToVersion != 3 || up.Statements != len(files[2].Statements) {
			t.Fatalf("upgrade = %+v, want 2 to 3 with %d statements", up, len(files[2].Statements))
		}
		if !reflect.DeepEqual(f.snapshot(), freshSnap) {
			t.Errorf("the upgraded catalog differs from a fresh apply's")
		}

		// Leftovers: the run stops before statement n, which is then run by
		// hand without being recorded; the next run tolerates it.
		for n := 1; n <= len(files[2].Statements); n++ {
			f.wipe()
			f.mustApply(f.opts("two", files[:2]))
			stop := func(_ context.Context, p applier.HookPoint, _ dialect.Execer, file string, i int) error {
				if p == applier.HookBefore && file == "0003_reg_token_grace.sql" && i == n {
					return errBoom
				}
				return nil
			}
			if _, err := f.apply(applier.WithHook(f.opts("stopped", files), stop)); !errors.Is(err, errBoom) {
				t.Fatalf("statement %d: stopped run = %s", n, f.safe(err))
			}
			f.byHand(files[2], n)
			var rec recorder
			res, err := f.apply(applier.WithHook(f.opts("resume", files), rec.hook(nil)))
			if err != nil || res.ToVersion != 3 {
				t.Fatalf("statement %d: resume = %+v, %s; want version 3", n, res, f.safe(err))
			}
			if tol := rec.at(applier.HookTolerated); !reflect.DeepEqual(tol, []int{n}) {
				t.Errorf("statement %d: tolerated = %v, want [%d]", n, tol, n)
			}
			if !reflect.DeepEqual(f.snapshot(), freshSnap) {
				t.Errorf("statement %d: the resumed catalog differs from a fresh apply's", n)
			}
		}
	})
}
