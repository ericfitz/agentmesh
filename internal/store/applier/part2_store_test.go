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

// hasGraceObjects reports whether snap's reg_tokens table has the grace_until
// column and the non-unique regt_grace_ix index on (identity_id, grace_until).
func hasGraceObjects(t *testing.T, snap dialect.Snapshot) (column, index bool) {
	t.Helper()
	tbl, ok := snap.Table("reg_tokens")
	if !ok {
		t.Fatal("reg_tokens is missing")
	}
	for _, c := range tbl.Columns {
		column = column || c.Name == "grace_until"
	}
	for _, ix := range tbl.Indexes {
		index = index || (ix.Name == "regt_grace_ix" && slices.Equal(ix.Columns, []string{"identity_id", "grace_until"}) && !ix.Unique)
	}
	return column, index
}

// TestSchema_ApplyTwice shares one real fresh apply and one immediate second
// apply per engine on isolated extra owner 1. Subtests must stay serial (never
// call t.Parallel) and must never read the live owner through f: read-only
// subtests use only the values captured before the first t.Run, and mutating
// subtests start by wiping extra owner 1 via newFx(t, env).
func TestSchema_ApplyTwice(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("")
		if len(files) != 5 {
			t.Fatalf("the product schema has %d files, want 5", len(files))
		}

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
			if len(freshSeeds["counters"]) != 2 {
				t.Fatalf("counters %q, want two rows", freshSeeds["counters"])
			}
		})

		t.Run("fresh_releases_lease", func(t *testing.T) {
			if freshLease.Holder.Valid {
				t.Errorf("after fresh apply the holder is %q, want NULL", freshLease.Holder.String)
			}
		})

		t.Run("0003_grace_objects", func(t *testing.T) {
			if c, i := hasGraceObjects(t, freshSnap); !c || !i {
				t.Fatalf("fresh apply: column %v, index %v, want both", c, i)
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

		t.Run("0002_upgrade_from_0001", func(t *testing.T) {
			sf := newFx(t, env)
			one := sf.mustApply(sf.opts("one", files[:1]))
			if one.ToVersion != 1 {
				t.Fatalf("0001 alone = %+v, want version 1", one)
			}
			up := sf.mustApply(sf.opts("up", files))
			if want := statementsFrom(files, 1); up.FromVersion != 1 || up.ToVersion != schema.Version() || up.Statements != want {
				t.Fatalf("upgrade = %+v, want 1 to %d with %d statements", up, schema.Version(), want)
			}
			if got := sf.snapshot(); !reflect.DeepEqual(got, freshSnap) {
				t.Errorf("the upgraded catalog differs from a fresh apply's")
			}
			upSeeds := sf.seeded()
			for _, k := range []string{"lock_rows", "identities"} {
				if !reflect.DeepEqual(upSeeds[k], freshSeeds[k]) {
					t.Errorf("%s after the upgrade = %v, want %v", k, upSeeds[k], freshSeeds[k])
				}
			}
			if len(upSeeds["counters"]) != 2 {
				t.Errorf("counters after the upgrade = %v, want two rows with a clock", upSeeds["counters"])
			}
			for _, p := range sf.progress() {
				if !p.Completed {
					t.Errorf("progress of file %d: %+v, want completed", p.Version, p)
				}
			}
			if got := sf.version(); got != schema.Version() {
				t.Errorf("version %d, want %d", got, schema.Version())
			}
		})

		t.Run("0003_upgrade_from_0002", func(t *testing.T) {
			sf := newFx(t, env)
			sf.mustApply(sf.opts("two", files[:2]))
			if c, i := hasGraceObjects(t, sf.snapshot()); c || i {
				t.Fatalf("at 0002: column %v, index %v, want neither", c, i)
			}
			up := sf.mustApply(sf.opts("up", files))
			if want := statementsFrom(files, 2); up.FromVersion != 2 || up.ToVersion != schema.Version() || up.Statements != want {
				t.Fatalf("upgrade = %+v, want 2 to %d with %d statements", up, schema.Version(), want)
			}
			if !reflect.DeepEqual(sf.snapshot(), freshSnap) {
				t.Errorf("the upgraded catalog differs from a fresh apply's")
			}
		})

		// Leftovers: each run stops before statement n of a file after 0002, which is then
		// run by hand without being recorded; the next run tolerates it.
		for version := 3; version <= len(files); version++ {
			file := files[version-1]
			for n := 1; n <= len(file.Statements); n++ {
				t.Run(fmt.Sprintf("%04d_leftover_%d", version, n), func(t *testing.T) {
					sf := newFx(t, env)
					sf.mustApply(sf.opts("previous", files[:version-1]))
					stop := func(_ context.Context, p applier.HookPoint, _ dialect.Execer, name string, i int) error {
						if p == applier.HookBefore && name == file.Name && i == n {
							return errBoom
						}
						return nil
					}
					if _, err := sf.apply(applier.WithHook(sf.opts("stopped", files), stop)); !errors.Is(err, errBoom) {
						t.Fatalf("statement %d: stopped run = %s", n, sf.safe(err))
					}
					sf.byHand(file, n)
					var rec recorder
					res, err := sf.apply(applier.WithHook(sf.opts("resume", files), rec.hook(nil)))
					if err != nil || res.ToVersion != schema.Version() {
						t.Fatalf("statement %d: resume = %+v, %s; want version %d", n, res, sf.safe(err), schema.Version())
					}
					if tol := rec.at(applier.HookTolerated); !reflect.DeepEqual(tol, []int{n}) {
						t.Errorf("statement %d: tolerated = %v, want [%d]", n, tol, n)
					}
					if !reflect.DeepEqual(sf.snapshot(), freshSnap) {
						t.Errorf("statement %d: the resumed catalog differs from a fresh apply's", n)
					}
				})
			}
		}
	})
}

// statementsFrom counts the statements in files[i:].
func statementsFrom(files []schema.File, i int) int {
	n := 0
	for _, f := range files[i:] {
		n += len(f.Statements)
	}
	return n
}
