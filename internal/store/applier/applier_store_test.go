//go:build store

package applier_test

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/applier"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/schema"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{ExtraOwners: 1}) }

// fx is one test's owner: extra owner 1, emptied of every table first.
type fx struct {
	t   *testing.T
	env *storetest.Env
	x   storetest.ExtraOwner
	d   dialect.Dialect
	c   dialect.Catalog
}

func newFx(t *testing.T, env *storetest.Env) *fx {
	t.Helper()
	x := env.ExtraOwner(t, 1)
	f := &fx{t: t, env: env, x: x, d: env.DB.Dialect(), c: env.DB.Dialect().Catalog(x.Name)}
	f.wipe()
	return f
}

// safe formats err with the store's describer: code or class, never text.
func (f *fx) safe(err error) string {
	if err == nil {
		return "<nil>"
	}
	return f.env.DB.Describe("error", err).Error()
}

// wipe drops every table of the owner and, on Oracle, its text preferences.
func (f *fx) wipe() {
	f.t.Helper()
	ctx := f.t.Context()
	var q, drop string
	var args []any
	switch f.env.Engine {
	case dialect.Postgres:
		q, args, drop = "SELECT tablename FROM pg_tables WHERE schemaname = $1", []any{f.x.Name}, `DROP TABLE IF EXISTS "%s" CASCADE`
	case dialect.Oracle:
		q, drop = "SELECT table_name FROM user_tables WHERE dropped = 'NO' AND secondary = 'N'", `DROP TABLE "%s" CASCADE CONSTRAINTS PURGE`
	}
	for _, n := range f.strings(q, args...) {
		if _, err := f.x.Owner.ExecContext(ctx, strings.Replace(drop, "%s", n, 1)); err != nil {
			f.t.Fatalf("wipe: drop %s: %s", n, f.safe(err))
		}
	}
	if f.env.Engine == dialect.Oracle {
		for _, n := range f.strings("SELECT pre_name FROM ctx_user_preferences") {
			f.ddl("BEGIN CTX_DDL.DROP_PREFERENCE('" + n + "'); END;")
		}
	}
}

// strings runs q and returns its one string column.
func (f *fx) strings(q string, args ...any) []string {
	f.t.Helper()
	rows, err := f.x.Owner.QueryContext(f.t.Context(), q, args...)
	if err != nil {
		f.t.Fatalf("query: %s", f.safe(err))
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			f.t.Fatalf("query: %s", f.safe(err))
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatalf("query: %s", f.safe(err))
	}
	return out
}

// load loads a fixture directory under testdata, or the product schema for "".
func (f *fx) load(dir string) []schema.File {
	f.t.Helper()
	var files []schema.File
	var err error
	if dir == "" {
		files, err = schema.Load(f.env.Engine)
	} else {
		files, err = schema.LoadFS(os.DirFS("testdata/"+dir), f.env.Engine)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return files
}

func (f *fx) opts(holder string, files []schema.File) applier.Options {
	return applier.Options{Owner: f.x.Name, RuntimeRole: f.env.RuntimeRole, Holder: holder, Files: files}
}

func (f *fx) apply(o applier.Options) (applier.Result, error) {
	return applier.Apply(f.t.Context(), f.x.Owner, f.d, f.c, o)
}

func (f *fx) mustApply(o applier.Options) applier.Result {
	f.t.Helper()
	res, err := f.apply(o)
	if err != nil {
		f.t.Fatalf("Apply: %s", f.safe(err))
	}
	return res
}

// failAt returns o with a hook that fails before statement n runs.
var errBoom = errors.New("boom (test hook)")

func failAt(o applier.Options, n int) applier.Options {
	return applier.WithHook(o, func(_ context.Context, p applier.HookPoint, _ dialect.Execer, _ string, i int) error {
		if p == applier.HookBefore && i == n {
			return errBoom
		}
		return nil
	})
}

// recorder is a hook that records the statements it sees at each point.
type recorder struct {
	mu   sync.Mutex
	seen map[applier.HookPoint][]int
}

func (r *recorder) hook(next func(context.Context, applier.HookPoint, dialect.Execer, string, int) error) func(context.Context, applier.HookPoint, dialect.Execer, string, int) error {
	return func(ctx context.Context, p applier.HookPoint, q dialect.Execer, file string, i int) error {
		r.mu.Lock()
		if r.seen == nil {
			r.seen = map[applier.HookPoint][]int{}
		}
		r.seen[p] = append(r.seen[p], i)
		r.mu.Unlock()
		if next != nil {
			return next(ctx, p, q, file, i)
		}
		return nil
	}
}

func (r *recorder) at(p applier.HookPoint) []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.seen[p]...)
}

// exec runs a statement as the owner: DML in a transaction of its own.
func (f *fx) exec(q string, args ...any) {
	f.t.Helper()
	ctx := f.t.Context()
	tx, err := f.x.Owner.BeginTx(ctx, nil)
	if err != nil {
		f.t.Fatalf("exec: %s", f.safe(err))
	}
	if _, err := tx.ExecContext(ctx, q, args...); err != nil {
		_ = tx.Rollback()
		f.t.Fatalf("exec %q: %s", q, f.safe(err))
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatalf("exec commit: %s", f.safe(err))
	}
}

// ddl runs a statement as the owner outside a transaction.
func (f *fx) ddl(q string) {
	f.t.Helper()
	if _, err := f.x.Owner.ExecContext(f.t.Context(), q); err != nil {
		f.t.Fatalf("ddl %q: %s", q, f.safe(err))
	}
}

// setLease sets the lease row: holder (nil for free) and an expiry ms
// milliseconds from the database's now.
func (f *fx) setLease(holder any, ms int64) {
	f.t.Helper()
	p := f.d.Placeholder
	f.exec("UPDATE schema_lease SET holder = "+p(1)+", expires_at = "+f.d.NowPlusMillis(p(2))+" WHERE id = 1", holder, ms)
}

type leaseRow struct {
	Holder  sql.NullString
	Expires time.Time
}

func (f *fx) lease() leaseRow {
	f.t.Helper()
	var l leaseRow
	if err := f.x.Owner.QueryRowContext(f.t.Context(), "SELECT holder, expires_at FROM schema_lease WHERE id = 1").Scan(&l.Holder, &l.Expires); err != nil {
		f.t.Fatalf("read lease: %s", f.safe(err))
	}
	return l
}

type progressRow struct {
	Version, Done int
	Completed     bool
	Checksum      string
}

func (f *fx) progress() []progressRow {
	f.t.Helper()
	//nolint:gosec // G202: only a placeholder written in code is concatenated, never input
	rows, err := f.x.Owner.QueryContext(f.t.Context(),
		"SELECT file_version, statements_done, CASE WHEN completed = "+f.d.Placeholder(1)+" THEN 1 ELSE 0 END, checksum FROM schema_progress ORDER BY file_version",
		f.d.Bool(true))
	if err != nil {
		f.t.Fatalf("read progress: %s", f.safe(err))
	}
	defer func() { _ = rows.Close() }()
	var out []progressRow
	for rows.Next() {
		var p progressRow
		var c int
		if err := rows.Scan(&p.Version, &p.Done, &c, &p.Checksum); err != nil {
			f.t.Fatalf("read progress: %s", f.safe(err))
		}
		p.Completed = c == 1
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatalf("read progress: %s", f.safe(err))
	}
	return out
}

// done is file 1's statements_done (0 without a record).
func (f *fx) done() int {
	f.t.Helper()
	for _, p := range f.progress() {
		if p.Version == 1 {
			return p.Done
		}
	}
	return 0
}

func (f *fx) version() int {
	f.t.Helper()
	var v int
	if err := f.x.Owner.QueryRowContext(f.t.Context(), "SELECT version FROM schema_version WHERE id = 1").Scan(&v); err != nil {
		f.t.Fatalf("read version: %s", f.safe(err))
	}
	return v
}

func (f *fx) snapshot() dialect.Snapshot {
	f.t.Helper()
	s, err := f.c.Snapshot(f.t.Context(), f.x.Owner)
	if err != nil {
		f.t.Fatalf("snapshot: %s", f.safe(err))
	}
	return s
}

// noTables asserts the owner has no table at all (nothing ran).
func (f *fx) noTables() {
	f.t.Helper()
	if s := f.snapshot(); len(s.Tables) != 0 {
		f.t.Errorf("the owner has %d tables, want none", len(s.Tables))
	}
}

// byHand runs statement n of file as the owner, as an operator would.
func (f *fx) byHand(file schema.File, n int) {
	f.t.Helper()
	s := file.Statements[n-1]
	q, err := schema.Substitute(s.SQL, f.env.RuntimeRole)
	if err != nil {
		f.t.Fatal(err)
	}
	f.ddl(q)
}

func TestApplier_FreshApply(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("")
		res := f.mustApply(f.opts("fresh", files))
		if res.FromVersion != 0 || res.ToVersion != schema.Version() {
			t.Errorf("Result = %+v, want from 0 to %d", res, schema.Version())
		}
		got := map[string]int{}
		for _, n := range f.strings("SELECT name FROM counters") {
			got[n]++
		}
		if want := map[string]int{"commit_order": 1, "task_graph": 1, "watch": 1}; !reflect.DeepEqual(got, want) {
			t.Errorf("seed rows = %v, want %v", got, want)
		}
		snap := f.snapshot()
		for _, name := range []string{"schema_version", "schema_lease", "schema_progress"} {
			tb, ok := snap.Table(name)
			if !ok {
				t.Errorf("no table %s", name)
				continue
			}
			for _, c := range tb.Columns {
				if strings.HasPrefix(c.Type, "other:") {
					t.Errorf("%s.%s reads as %q, outside the type mapping", name, c.Name, c.Type)
				}
			}
		}
		if l := f.lease(); l.Holder.Valid {
			t.Errorf("lease holder = %q after the run, want NULL", l.Holder.String)
		}
	})
}

func TestApplier_OverlappingRunNamesHolder(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("five")
		if _, err := f.apply(failAt(f.opts("setup", files), 1)); !errors.Is(err, errBoom) {
			t.Fatalf("setup = %s", f.safe(err))
		}
		f.setLease("h1", 10*60*1000)
		var rec recorder
		_, err := f.apply(applier.WithHook(f.opts("h2", files), rec.hook(nil)))
		var held *applier.LeaseHeldError
		if !errors.As(err, &held) || held.Holder != "h1" || held.Expired {
			t.Fatalf("Apply = %s, want *LeaseHeldError{h1, live}", f.safe(err))
		}
		if s := rec.at(applier.HookBefore); len(s) != 0 {
			t.Errorf("statements ran: %v", s)
		}
		if l := f.lease(); l.Holder.String != "h1" {
			t.Errorf("lease holder = %q, want h1", l.Holder.String)
		}
	})
}

func TestApplier_ExpiredHeldLeaseRefused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("five")
		if _, err := f.apply(failAt(f.opts("setup", files), 3)); !errors.Is(err, errBoom) {
			t.Fatalf("setup = %s", f.safe(err))
		}
		f.setLease("h1", -60*1000)
		lease, prog, ver := f.lease(), f.progress(), f.version()
		var rec recorder
		_, err := f.apply(applier.WithHook(f.opts("h2", files), rec.hook(nil)))
		var held *applier.LeaseHeldError
		if !errors.As(err, &held) || held.Holder != "h1" || !held.Expired {
			t.Fatalf("Apply = %s, want *LeaseHeldError{h1, expired}", f.safe(err))
		}
		if s := rec.at(applier.HookBefore); len(s) != 0 {
			t.Errorf("statements ran: %v", s)
		}
		if !reflect.DeepEqual(lease, f.lease()) || !reflect.DeepEqual(prog, f.progress()) || ver != f.version() {
			t.Errorf("the lease, progress or version changed")
		}
	})
}

func TestApplier_ReleasesLease(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("")
		if _, err := f.apply(failAt(f.opts("failed-run", files), 2)); !errors.Is(err, errBoom) {
			t.Fatalf("Apply with a failing hook = %s, want the hook's error", f.safe(err))
		}
		if l := f.lease(); l.Holder.Valid {
			t.Errorf("after a failure the holder is %q, want NULL", l.Holder.String)
		}
		res := f.mustApply(f.opts("next-run", files))
		if res.ToVersion != schema.Version() || f.version() != schema.Version() {
			t.Errorf("the next run reached %+v, want version %d", res, schema.Version())
		}
	})
}

func TestApplier_ConcurrentFirstRuns(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("")
		var wg sync.WaitGroup
		results := make([]applier.Result, 2)
		errs := make([]error, 2)
		for i, h := range []string{"c1", "c2"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i], errs[i] = f.apply(f.opts(h, files))
			}()
		}
		wg.Wait()
		ok := 0
		for i, err := range errs {
			var held *applier.LeaseHeldError
			switch {
			case err == nil:
				ok++
			case errors.As(err, &held):
			default:
				t.Errorf("run %d: %s, want nil or *LeaseHeldError", i+1, f.safe(err))
			}
		}
		if ok == 0 {
			t.Errorf("no run succeeded: %s, %s", f.safe(errs[0]), f.safe(errs[1]))
		}
		res := f.mustApply(f.opts("c3", files))
		if res.Statements != 0 || res.ToVersion != schema.Version() {
			t.Errorf("third run = %+v, want nothing applied at version %d", res, schema.Version())
		}
	})
}

func TestApplier_ResumeAfterDeath(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("five")
		die := func(_ context.Context, p applier.HookPoint, _ dialect.Execer, _ string, i int) error {
			if p == applier.HookAfterExec && i == 3 {
				return applier.ErrDie
			}
			return nil
		}
		if _, err := f.apply(applier.WithHook(f.opts("dead-run", files), die)); !errors.Is(err, applier.ErrDie) {
			t.Fatalf("Apply = %s, want the death", f.safe(err))
		}
		if l := f.lease(); l.Holder.String != "dead-run" {
			t.Fatalf("lease holder = %q after the death, want dead-run", l.Holder.String)
		}
		f.exec("UPDATE schema_lease SET expires_at = "+f.d.NowPlusMillis(f.d.Placeholder(1))+" WHERE id = 1", -1000)
		_, err := f.apply(f.opts("plain-run", files))
		var held *applier.LeaseHeldError
		if !errors.As(err, &held) || held.Holder != "dead-run" || !held.Expired {
			t.Fatalf("plain run = %s, want *LeaseHeldError{dead-run, expired}", f.safe(err))
		}
		var rec recorder
		o := f.opts("rescue-run", files)
		o.TakeOver = "dead-run"
		res, err := f.apply(applier.WithHook(o, rec.hook(nil)))
		if err != nil || res.ToVersion != 1 {
			t.Fatalf("take-over run = %+v, %s; want version 1", res, f.safe(err))
		}
		tol := rec.at(applier.HookTolerated)
		switch env.Engine {
		case dialect.Oracle:
			if !reflect.DeepEqual(tol, []int{3}) {
				t.Errorf("tolerated = %v, want [3] (the index was committed by its DDL)", tol)
			}
		case dialect.Postgres:
			if len(tol) != 0 {
				t.Errorf("tolerated = %v, want none (the statement was rolled back)", tol)
			}
		}
		if got := rec.at(applier.HookBefore); !reflect.DeepEqual(got, []int{3, 4, 5}) {
			t.Errorf("statements run = %v, want [3 4 5]", got)
		}
	})
}

func TestApplier_ResumeEachKind(t *testing.T) {
	targets := map[int]string{3: "table", 4: "column", 5: "not-null", 6: "null", 7: "index", 8: "constraint-pk",
		9: "constraint-unique", 10: "constraint-fk", 11: "grant", 12: "drop-constraint", 13: "drop-column", 14: "drop-table", 15: "drop-index"}
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		for _, n := range []int{3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15} {
			t.Run(targets[n], func(t *testing.T) {
				f := newFx(t, env)
				files := f.load("kinds")
				if _, err := f.apply(failAt(f.opts("prep", files), n)); !errors.Is(err, errBoom) {
					t.Fatalf("prep = %s", f.safe(err))
				}
				f.byHand(files[0], n)
				var rec recorder
				f.mustApply(applier.WithHook(f.opts("resume", files), rec.hook(nil)))
				if p := f.progress(); len(p) != 1 || p[0].Done != len(files[0].Statements) || !p[0].Completed {
					t.Errorf("progress = %+v, want all done", p)
				}
				noError := n == 11 || (env.Engine == dialect.Postgres && (n == 5 || n == 6))
				tol := rec.at(applier.HookTolerated)
				if noError && len(tol) != 0 {
					t.Errorf("tolerated = %v, want none (the second execution raises no error)", tol)
				}
				if !noError && !reflect.DeepEqual(tol, []int{n}) {
					t.Errorf("tolerated = %v, want [%d]", tol, n)
				}
			})
		}
	})
}

func TestApplier_ResumeCheckRefused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("check")
		if _, err := f.apply(failAt(f.opts("prep", files), 2)); !errors.Is(err, errBoom) {
			t.Fatalf("prep = %s", f.safe(err))
		}
		for _, pred := range []string{"n > 5", "n > 0"} {
			f.ddl("ALTER TABLE c_t ADD CONSTRAINT c_t_n_ck CHECK (" + pred + ")")
			_, err := f.apply(f.opts("resume", files))
			var uc *applier.UnverifiedCheckError
			if !errors.As(err, &uc) || uc.File != "0001_check.sql" || uc.Statement != 2 || uc.Constraint != "c_t_n_ck" {
				t.Errorf("with CHECK (%s): Apply = %s, want *UnverifiedCheckError", pred, f.safe(err))
			}
			if f.done() != 1 {
				t.Errorf("progress = %d, want 1", f.done())
			}
			f.ddl("ALTER TABLE c_t DROP CONSTRAINT c_t_n_ck")
		}
		res := f.mustApply(f.opts("final", files))
		if res.ToVersion != 1 || f.done() != 2 {
			t.Errorf("final run = %+v, done %d", res, f.done())
		}
	})
}

func TestApplier_ResumeCatalogMismatch(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		t.Run("table", func(t *testing.T) {
			f := newFx(t, env)
			files := f.load("kinds")
			if _, err := f.apply(failAt(f.opts("prep", files), 3)); !errors.Is(err, errBoom) {
				t.Fatalf("prep = %s", f.safe(err))
			}
			typ := "bigint"
			if env.Engine == dialect.Oracle {
				typ = "NUMBER(16)"
			}
			f.ddl("CREATE TABLE k_gone (id " + typ + " NOT NULL, x " + typ + ")")
			f.wantMismatch(files, 3)
		})
		t.Run("primary-key", func(t *testing.T) {
			f := newFx(t, env)
			files := f.load("kinds")
			if _, err := f.apply(failAt(f.opts("prep", files), 8)); !errors.Is(err, errBoom) {
				t.Fatalf("prep = %s", f.safe(err))
			}
			for _, c := range []struct{ name, def string }{
				{"k_t_other_pk", "PRIMARY KEY (id)"}, {"k_t_pk", "PRIMARY KEY (a)"},
			} {
				f.ddl("ALTER TABLE k_t ADD CONSTRAINT " + c.name + " " + c.def)
				f.wantMismatch(files, 8)
				f.ddl("ALTER TABLE k_t DROP CONSTRAINT " + c.name)
			}
		})
		t.Run("constraint", func(t *testing.T) {
			f := newFx(t, env)
			files := f.load("kinds")
			if _, err := f.apply(failAt(f.opts("prep", files), 10)); !errors.Is(err, errBoom) {
				t.Fatalf("prep = %s", f.safe(err))
			}
			for _, def := range []string{"UNIQUE (a)", "FOREIGN KEY (b) REFERENCES k_parent (id)", "FOREIGN KEY (a) REFERENCES k_gone (id)"} {
				f.ddl("ALTER TABLE k_t ADD CONSTRAINT k_t_parent_fk " + def)
				f.wantMismatch(files, 10)
				f.ddl("ALTER TABLE k_t DROP CONSTRAINT k_t_parent_fk")
			}
		})
	})
}

func (f *fx) wantMismatch(files []schema.File, n int) {
	f.t.Helper()
	_, err := f.apply(f.opts("resume", files))
	var cm *applier.CatalogMismatchError
	if !errors.As(err, &cm) || cm.File != files[0].Name || cm.Statement != n {
		f.t.Errorf("Apply = %s, want *CatalogMismatchError{%s, %d}", f.safe(err), files[0].Name, n)
	}
	if f.done() != n-1 {
		f.t.Errorf("progress = %d, want %d", f.done(), n-1)
	}
}

func TestApplier_AlreadyExistsElsewhereFails(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("five")
		if _, err := f.apply(failAt(f.opts("prep", files), 2)); !errors.Is(err, errBoom) {
			t.Fatalf("prep = %s", f.safe(err))
		}
		f.ddl("CREATE INDEX f_a_name_ix ON f_a (name)") // statement 3, ahead of the resume point (2)
		_, err := f.apply(f.opts("resume", files))
		if err == nil || !strings.Contains(err.Error(), "0001_five.sql statement 3") {
			t.Fatalf("Apply = %v, want an error naming statement 3", f.safe(err))
		}
		if f.done() != 2 {
			t.Errorf("progress = %d, want 2", f.done())
		}
	})
}

// midRun returns a hook that runs change, through the pool's second
// session, after statement 2 ran.
func (f *fx) midRun(rec *recorder, change func()) func(context.Context, applier.HookPoint, dialect.Execer, string, int) error {
	return rec.hook(func(_ context.Context, p applier.HookPoint, _ dialect.Execer, _ string, i int) error {
		if p == applier.HookAfterExec && i == 2 {
			change()
		}
		return nil
	})
}

func TestApplier_LeaseFencing(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("five")
		var rec recorder
		_, err := f.apply(applier.WithHook(f.opts("me", files), f.midRun(&rec, func() {
			f.exec("UPDATE schema_lease SET holder = 'other' WHERE id = 1")
		})))
		if !errors.Is(err, applier.ErrLeaseLost) {
			t.Fatalf("Apply = %s, want ErrLeaseLost", f.safe(err))
		}
		if got := rec.at(applier.HookBefore); !reflect.DeepEqual(got, []int{1, 2}) {
			t.Errorf("statements run = %v, want [1 2]", got)
		}
		if l := f.lease(); l.Holder.String != "other" {
			t.Errorf("lease holder = %q, want other (the release is conditional)", l.Holder.String)
		}
		// The fence is checked with statement 2's record: none was written.
		if d := f.done(); d != 1 {
			t.Errorf("progress = %d, want 1 (statement 2 not recorded)", d)
		}
		if env.Engine == dialect.Postgres {
			// Statement 2 (table f_b) rolled back with its fenced record.
			for _, tb := range f.snapshot().Tables {
				if tb.Name == "f_b" {
					t.Error("f_b exists: statement 2 did not roll back with its record")
				}
			}
		}
	})
}

func TestApplier_ExpiredLeaseCannotRenew(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("five")
		var rec recorder
		_, err := f.apply(applier.WithHook(f.opts("me", files), f.midRun(&rec, func() {
			f.exec("UPDATE schema_lease SET expires_at = "+f.d.NowPlusMillis(f.d.Placeholder(1))+" WHERE id = 1", -1000)
		})))
		if !errors.Is(err, applier.ErrLeaseLost) {
			t.Fatalf("Apply = %s, want ErrLeaseLost", f.safe(err))
		}
		if got := rec.at(applier.HookBefore); !reflect.DeepEqual(got, []int{1, 2}) {
			t.Errorf("statements run = %v, want [1 2]", got)
		}
		if d := f.done(); d != 1 {
			t.Errorf("progress = %d, want 1 (statement 2 not recorded)", d)
		}
		// The conditional release frees the run's own expired lease.
		if l := f.lease(); l.Holder.Valid {
			t.Errorf("lease holder = %q, want NULL (released)", l.Holder.String)
		}
		if res := f.mustApply(f.opts("next", files)); res.ToVersion != 1 {
			t.Errorf("the next plain run = %+v, want version 1", res)
		}
	})
}

func TestApplier_TakeOver(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("five")
		f.mustApply(f.opts("setup", files))
		takeOver := func() error {
			o := f.opts("rescuer", files)
			o.TakeOver = "h1"
			_, err := f.apply(o)
			return err
		}
		f.setLease("h1", -60*1000)
		if err := takeOver(); err != nil {
			t.Errorf("take-over of an expired h1 lease = %s", f.safe(err))
		}
		if l := f.lease(); l.Holder.Valid {
			t.Errorf("after the take-over run the holder is %q, want NULL", l.Holder.String)
		}
		for _, c := range []struct {
			name   string
			holder any
			ms     int64
		}{{"live h1", "h1", 10 * 60 * 1000}, {"expired h2", "h2", -60 * 1000}, {"free", nil, 0}} {
			f.setLease(c.holder, c.ms)
			before := f.lease()
			if err := takeOver(); !errors.Is(err, applier.ErrTakeOverRefused) {
				t.Errorf("%s: take-over = %s, want ErrTakeOverRefused", c.name, f.safe(err))
			}
			if after := f.lease(); !reflect.DeepEqual(before, after) {
				t.Errorf("%s: the lease row changed", c.name)
			}
		}
	})
}

func TestApplier_SeedAtomic(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("")
		seed := 0
		for _, s := range files[0].Statements {
			if s.Kind == dialect.KindSeed && strings.HasPrefix(s.SQL, "INSERT INTO counters") {
				seed = s.Index
				break
			}
		}
		if seed == 0 {
			t.Fatal("the product schema has no counters seed")
		}
		hook := func(_ context.Context, p applier.HookPoint, _ dialect.Execer, _ string, i int) error {
			if p == applier.HookAfterExec && i == seed {
				return errBoom
			}
			return nil
		}
		if _, err := f.apply(applier.WithHook(f.opts("seed-fail", files), hook)); !errors.Is(err, errBoom) {
			t.Fatalf("Apply = %s, want the hook's error", f.safe(err))
		}
		count := func() int {
			var n int
			if err := f.x.Owner.QueryRowContext(t.Context(), "SELECT count(*) FROM counters").Scan(&n); err != nil {
				t.Fatal(f.safe(err))
			}
			return n
		}
		if n := count(); n != 0 {
			t.Errorf("counters has %d rows after the failed seed, want 0", n)
		}
		if f.done() != seed-1 {
			t.Errorf("progress = %d, want %d", f.done(), seed-1)
		}
		f.mustApply(f.opts("seed-ok", files))
		if n := count(); n != 3 {
			t.Errorf("counters has %d rows, want 3", n)
		}
	})
}

// TestApplier_DDLLockTimeout: a statement blocked by another session's
// uncommitted change fails within LockWait plus 3 seconds, naming the
// statement, with class LockTimeout, and the lease is released. "column" is
// the kind Oracle's DDL_LOCK_TIMEOUT does not bound (the applier's own
// deadline does); "not-null" answers the engine's own lock timeout (ORA-00054, 55P03).
func TestApplier_DDLLockTimeout(t *testing.T) {
	cases := []struct{ name, dir, file string }{
		{"column", "lock", "0002_more.sql"},
		{"not-null", "locknn", "0002_notnull.sql"},
	}
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				f := newFx(t, env)
				files := f.load(c.dir)
				f.mustApply(f.opts("v1", files[:1]))
				ctx := t.Context()
				tx, err := f.x.Owner.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(f.safe(err))
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(ctx, "INSERT INTO l_t (id, a) VALUES (1, 1)"); err != nil {
					t.Fatal(f.safe(err))
				}
				o := f.opts("v2", files)
				o.LockWait = 300 * time.Millisecond
				if env.Engine == dialect.Oracle {
					o.LockWait = time.Second
				}
				var start time.Time
				o = applier.WithHook(o, func(_ context.Context, p applier.HookPoint, _ dialect.Execer, file string, _ int) error {
					if p == applier.HookBefore && file == c.file {
						start = time.Now()
					}
					return nil
				})
				_, err = f.apply(o)
				elapsed := time.Since(start)
				if err == nil || !strings.Contains(err.Error(), c.file+" statement 1") {
					t.Errorf("Apply = %v, want an error naming %s statement 1", err, c.file)
				}
				if start.IsZero() {
					t.Fatal("the blocked statement never ran")
				}
				// LockWait plus 3 seconds. Oracle's own ORA-00054 for a MODIFY on
				// the ADB comes after about 10.5 s at DDL_LOCK_TIMEOUT = 2, also
				// from a bare session (task 10 report): bounded, not by LockWait.
				bound := 5 * time.Second
				if env.Engine == dialect.Oracle && c.name == "not-null" {
					bound = o.LockWait + 15*time.Second
				}
				if elapsed > bound {
					t.Errorf("the statement failed after %v (%s), want under %v", elapsed, f.safe(err), bound)
				}
				if cl := f.env.DB.Class(err); cl != dialect.LockTimeout {
					t.Errorf("class = %s, want LockTimeout", cl)
				}
				_ = tx.Rollback()
				if l := f.lease(); l.Holder.Valid {
					t.Errorf("lease holder = %q after the timed-out run, want NULL", l.Holder.String)
				}
			})
		}
	})
}

// TestApplier_ResumeAfterCanceledAdd: an ADD COLUMN the applier's deadline
// canceled may still have completed on the server. That state is not made
// deterministically, so it is simulated as ResumeEachKind does: the run stops
// before the statement (its file's record at 0), the ADD is run by hand, and
// the next run resumes there, gets the already-exists answer, and counts it
// done once the catalog confirms the column.
func TestApplier_ResumeAfterCanceledAdd(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("lock")
		stop := func(_ context.Context, p applier.HookPoint, _ dialect.Execer, file string, i int) error {
			if p == applier.HookBefore && file == "0002_more.sql" && i == 1 {
				return errBoom
			}
			return nil
		}
		if _, err := f.apply(applier.WithHook(f.opts("first", files), stop)); !errors.Is(err, errBoom) {
			t.Fatalf("first = %s", f.safe(err))
		}
		f.byHand(files[1], 1)
		var rec recorder
		res, err := f.apply(applier.WithHook(f.opts("resume", files), rec.hook(nil)))
		if err != nil || res.ToVersion != 2 {
			t.Fatalf("resume = %+v, %s; want version 2", res, f.safe(err))
		}
		if tol := rec.at(applier.HookTolerated); !reflect.DeepEqual(tol, []int{1}) {
			t.Errorf("tolerated = %v, want [1]", tol)
		}
	})
}

func TestApplier_HeldLeaseRowTimesOut(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("five")
		f.mustApply(f.opts("setup", files))
		ctx := t.Context()
		tx, err := f.x.Owner.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(f.safe(err))
		}
		defer func() { _ = tx.Rollback() }()
		var id int
		if err := tx.QueryRowContext(ctx, "SELECT id FROM schema_lease WHERE id = 1 FOR UPDATE").Scan(&id); err != nil {
			t.Fatal(f.safe(err))
		}
		o := f.opts("blocked", files)
		o.LockWait = 300 * time.Millisecond
		if env.Engine == dialect.Oracle {
			o.LockWait = time.Second
		}
		start := time.Now()
		_, err = f.apply(o)
		elapsed := time.Since(start)
		if c := f.env.DB.Class(err); c != dialect.LockTimeout {
			t.Errorf("Apply = %s (class %s), want LockTimeout", f.safe(err), c)
		}
		if elapsed > 4*time.Second {
			t.Errorf("Apply took %v, want under 4s", elapsed)
		}
	})
}

func TestApplier_OneSession(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("")
		q := "SELECT pg_backend_pid()"
		if env.Engine == dialect.Oracle {
			q = "SELECT SYS_CONTEXT('USERENV', 'SID') FROM dual"
		}
		var ids []string
		hook := func(ctx context.Context, p applier.HookPoint, ex dialect.Execer, _ string, _ int) error {
			if p != applier.HookBefore {
				return nil
			}
			var id string
			if err := ex.QueryRowContext(ctx, q).Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
			return nil
		}
		f.mustApply(applier.WithHook(f.opts("one", files), hook))
		total := 0
		for _, file := range files {
			total += len(file.Statements)
		}
		if len(ids) != total {
			t.Fatalf("the hook saw %d statements, want %d", len(ids), total)
		}
		for _, id := range ids {
			if id != ids[0] {
				t.Errorf("session ids differ: %v", ids)
				break
			}
		}
	})
}

func TestApplier_ChangedFileRefused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		f.mustApply(f.opts("first", f.load("five")))
		mfs := fstest.MapFS{}
		src := os.DirFS("testdata/five")
		if err := fs.WalkDir(src, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := fs.ReadFile(src, p)
			if err != nil {
				return err
			}
			if strings.HasPrefix(p, string(env.Engine)+"/") {
				data = append(data, '\n') // one byte more, the statements unchanged
			}
			mfs[p] = &fstest.MapFile{Data: data}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		changed, err := schema.LoadFS(mfs, env.Engine)
		if err != nil {
			t.Fatal(err)
		}
		var rec recorder
		_, err = f.apply(applier.WithHook(f.opts("second", changed), rec.hook(nil)))
		var cf *applier.ChangedFileError
		if !errors.As(err, &cf) || cf.File != "0001_five.sql" {
			t.Errorf("Apply = %s, want *ChangedFileError{0001_five.sql}", f.safe(err))
		}
		if s := rec.at(applier.HookBefore); len(s) != 0 {
			t.Errorf("statements ran: %v", s)
		}
	})
}

func TestApplier_UnknownRole(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		o := f.opts("role", f.load("five"))
		o.RuntimeRole = "amtest_no_such_role"
		var rec recorder
		_, err := f.apply(applier.WithHook(o, rec.hook(nil)))
		if err == nil || !strings.Contains(err.Error(), `"amtest_no_such_role"`) {
			t.Errorf("Apply = %v, want an error naming the role", f.safe(err))
		}
		if s := rec.at(applier.HookBefore); len(s) != 0 {
			t.Errorf("statements ran: %v", s)
		}
	})
}

func TestApplier_BadRoleName(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		for _, role := range []string{"Bad-Role", "", "public", "select"} {
			o := f.opts("role", f.load("five"))
			o.RuntimeRole = role
			if _, err := f.apply(o); err == nil {
				t.Errorf("role %q: Apply = nil, want a refusal", role)
			}
		}
		f.noTables()
	})
}

func TestApplier_BuiltinRoleRefused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		roles := map[dialect.Engine][]string{
			dialect.Postgres: {"pg_write_all_data", "pg_read_all_data"},
			dialect.Oracle:   {"dba", "select_catalog_role", "dwrole"}, // resource and connect are reserved words, refused earlier
		}[env.Engine]
		for _, role := range roles {
			o := f.opts("role", f.load("five"))
			o.RuntimeRole = role
			_, err := f.apply(o)
			if err == nil || !strings.Contains(err.Error(), "built-in") {
				t.Errorf("role %q: Apply = %v, want a built-in refusal", role, f.safe(err))
			}
		}
		f.noTables()
	})
}

func TestApplier_NegativeWait(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("five")
		for _, c := range []struct {
			name            string
			lease, lockWait time.Duration
		}{{"lease", -time.Second, 0}, {"lock wait", 0, -time.Second}} {
			o := f.opts("neg", files)
			o.Lease, o.LockWait = c.lease, c.lockWait
			if _, err := f.apply(o); err == nil {
				t.Errorf("negative %s: Apply = nil, want a refusal", c.name)
			}
		}
		f.noTables()
		res := f.mustApply(f.opts("zero", files))
		if res.ToVersion != 1 {
			t.Errorf("zero waits: Result = %+v, want version 1", res)
		}
	})
}

func TestApplier_HolderRequired(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("five")
		for _, c := range []struct{ holder, takeOver string }{{"", ""}, {"Upper", ""}, {"ok", "Bad Holder"}} {
			o := f.opts(c.holder, files)
			o.TakeOver = c.takeOver
			if _, err := f.apply(o); err == nil {
				t.Errorf("holder %q, take-over %q: Apply = nil, want a refusal", c.holder, c.takeOver)
			}
		}
		f.noTables()
	})
}

// TestApplier_LoginRoleRefused: a runtime role that can log in (here the
// run's runtime user) is refused before any statement, on both engines.
func TestApplier_LoginRoleRefused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		o := f.opts("login", f.load("five"))
		o.RuntimeRole = env.RuntimeUser
		var rec recorder
		_, err := f.apply(applier.WithHook(o, rec.hook(nil)))
		if err == nil || !strings.Contains(err.Error(), "can log in") || !strings.Contains(err.Error(), `"`+env.RuntimeUser+`"`) {
			t.Errorf("Apply = %v, want a refusal naming the login", f.safe(err))
		}
		if s := rec.at(applier.HookBefore); len(s) != 0 {
			t.Errorf("statements ran: %v", s)
		}
		f.noTables()
	})
}

// TestApplier_RolesViewUnreadable: on Oracle, when DBA_ROLES cannot be read
// (simulated by a view name that does not exist, ORA-00942, class
// Privilege), the fixed list is the built-in check, a login is still refused
// through ALL_USERS, and the run's real role is accepted.
func TestApplier_RolesViewUnreadable(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("DBA_ROLES is Oracle's; Postgres reads pg_roles, which every role can read")
		}
		f := newFx(t, env)
		var n int
		if err := f.x.Owner.QueryRowContext(t.Context(), "SELECT count(*) FROM dba_roles WHERE ROWNUM = 1").Scan(&n); err != nil {
			t.Logf("the owner's branch: DBA_ROLES unreadable (%s): the fallback", f.safe(err))
		} else {
			t.Logf("the owner's branch: DBA_ROLES readable: ORACLE_MAINTAINED is checked")
		}
		files := f.load("five")
		o := applier.WithRolesView(f.opts("fallback", files), "amtest_no_such_view")
		o.RuntimeRole = env.RuntimeUser
		if _, err := f.apply(o); err == nil || !strings.Contains(err.Error(), "can log in") {
			t.Errorf("login as role, fallback: Apply = %v, want a refusal", f.safe(err))
		}
		f.noTables()
		o = applier.WithRolesView(f.opts("fallback", files), "amtest_no_such_view")
		o.RuntimeRole = "dwrole"
		if _, err := f.apply(o); err == nil || !strings.Contains(err.Error(), "built-in") {
			t.Errorf("dwrole, fallback: Apply = %v, want a built-in refusal", f.safe(err))
		}
		f.noTables()
		if res := f.mustApply(applier.WithRolesView(f.opts("fallback", files), "amtest_no_such_view")); res.ToVersion != 1 {
			t.Errorf("fallback with the run's role = %+v, want version 1", res)
		}
	})
}

// TestApplier_WrongSessionTarget: a pool whose sessions are another owner's
// is refused before any statement, naming the expected owner.
func TestApplier_WrongSessionTarget(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		// The run's owner holds the schema the harness applied: the refused
		// run must leave it as it was.
		other := func() dialect.Snapshot {
			t.Helper()
			s, err := f.d.Catalog(env.OwnerName).Snapshot(t.Context(), env.Owner)
			if err != nil {
				t.Fatal(f.safe(err))
			}
			return s
		}
		before := other()
		var rec recorder
		o := applier.WithHook(f.opts("wrong", f.load("five")), rec.hook(nil))
		_, err := applier.Apply(t.Context(), env.Owner, f.d, f.c, o)
		if err == nil || !strings.Contains(err.Error(), f.x.Name) {
			t.Errorf("Apply = %v, want a refusal naming %s", err, f.x.Name)
		}
		if s := rec.at(applier.HookBefore); len(s) != 0 {
			t.Errorf("statements ran: %v", s)
		}
		f.noTables()
		if after := other(); !reflect.DeepEqual(after, before) {
			t.Errorf("the other owner's schema changed:\n got %+v\nwant %+v", after, before)
		}
	})
}

// TestApplier_NonOwnerLoginRefused: on Postgres a login that does not own the
// target schema is refused before any statement even when its search_path sets
// current_schema() to that schema and it holds CREATE on the schema (#44).
func TestApplier_NonOwnerLoginRefused(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Postgres {
			t.Skip("Postgres only: Oracle SESSION_USER already matches the schema owner")
		}
		f := newFx(t, env)
		// Grant the runtime user USAGE and CREATE on the empty extra owner's
		// schema so it could create tables if checkTarget failed to verify
		// schema ownership.
		if _, err := f.x.Owner.ExecContext(t.Context(), `GRANT USAGE, CREATE ON SCHEMA "`+f.x.Name+`" TO "`+env.RuntimeUser+`"`); err != nil {
			t.Fatal(f.safe(err))
		}
		t.Cleanup(func() {
			_, _ = f.x.Owner.ExecContext(context.Background(), `REVOKE USAGE, CREATE ON SCHEMA "`+f.x.Name+`" FROM "`+env.RuntimeUser+`"`)
		})
		// Open a pool logged in as env.RuntimeUser with search_path set to
		// f.x.Name (f.x.Config). current_schema() is f.x.Name, but the login
		// does not own the schema.
		nonOwner, err := store.Open(t.Context(), f.x.Config)
		if err != nil {
			t.Fatal(f.safe(err))
		}
		t.Cleanup(func() { _ = nonOwner.Close() })

		var rec recorder
		o := applier.WithHook(f.opts("non-owner", f.load("five")), rec.hook(nil))
		_, err = applier.Apply(t.Context(), nonOwner.SQL(), f.d, f.c, o)
		if err == nil || !strings.Contains(err.Error(), f.x.Name) {
			t.Errorf("Apply as non-owner = %v, want a refusal naming %s", err, f.x.Name)
		}
		if s := rec.at(applier.HookBefore); len(s) != 0 {
			t.Errorf("statements ran under non-owner login: %v", s)
		}
		f.noTables()
	})
}

// TestApplier_RuntimeBoundary: the runtime user reads schema_version and
// nothing else of the applier's tables.
func TestApplier_RuntimeBoundary(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		f.mustApply(f.opts("boundary", f.load("five")))
		rt := env.DB.SQL()
		ctx := t.Context()
		q := f.x.Name + "."
		if env.Engine == dialect.Postgres {
			q = `"` + f.x.Name + `".`
		}
		var v int
		if err := rt.QueryRowContext(ctx, "SELECT version FROM "+q+"schema_version WHERE id = 1").Scan(&v); err != nil || v != 1 {
			t.Errorf("runtime SELECT schema_version = %d, %s; want 1", v, f.safe(err))
		}
		stmts := []string{
			"INSERT INTO " + q + "schema_version (id, version) VALUES (2, 0)",
			"UPDATE " + q + "schema_version SET version = 7",
			"DELETE FROM " + q + "schema_version",
		}
		for tb, col := range map[string]string{"schema_lease": "holder", "schema_progress": "checksum"} {
			stmts = append(stmts, "SELECT count(*) FROM "+q+tb, "UPDATE "+q+tb+" SET "+col+" = 'x'", "DELETE FROM "+q+tb)
		}
		stmts = append(stmts, "INSERT INTO "+q+"schema_lease (id, holder, expires_at) VALUES (2, NULL, "+f.d.Now()+")")
		for _, st := range stmts {
			tx, err := rt.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(f.safe(err))
			}
			if strings.HasPrefix(st, "SELECT") {
				var n int
				err = tx.QueryRowContext(ctx, st).Scan(&n)
			} else {
				_, err = tx.ExecContext(ctx, st)
			}
			_ = tx.Rollback()
			if c := env.DB.Class(err); c != dialect.Privilege {
				t.Errorf("runtime %q = %s (class %s), want Privilege", st, f.safe(err), c)
			}
		}
		if f.version() != 1 {
			t.Errorf("schema_version changed")
		}
	})
}

// TestApplier_BootstrapRowBlocked: another session holds an uncommitted
// insert of the lease row; a second initializer stops within the lock wait
// with class LockTimeout, naming the step, and a later apply continues.
func TestApplier_BootstrapRowBlocked(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("five")
		f.mustApply(f.opts("setup", files))
		f.exec("DELETE FROM schema_lease WHERE id = 1")
		ctx := t.Context()
		tx, err := f.x.Owner.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(f.safe(err))
		}
		defer func() { _ = tx.Rollback() }()
		//nolint:gosec // G202: only the dialect's now expression is concatenated, never input
		if _, err := tx.ExecContext(ctx, "INSERT INTO schema_lease (id, holder, expires_at) VALUES (1, NULL, "+f.d.Now()+")"); err != nil {
			t.Fatal(f.safe(err))
		}
		o := f.opts("second", files)
		o.LockWait = 300 * time.Millisecond
		if env.Engine == dialect.Oracle {
			o.LockWait = time.Second
		}
		start := time.Now()
		_, err = f.apply(o)
		elapsed := time.Since(start)
		if c := f.env.DB.Class(err); c != dialect.LockTimeout || !strings.Contains(err.Error(), "schema_lease row") {
			t.Errorf("Apply = %v (class %s), want LockTimeout naming the schema_lease row", err, c)
		}
		// The whole Apply is timed (no hook reaches the bootstrap step): the
		// run's setup round trips on the ADB come on top of the bound.
		if elapsed > o.LockWait+8*time.Second {
			t.Errorf("Apply took %v, want under %v", elapsed, o.LockWait+8*time.Second)
		}
		_ = tx.Rollback()
		if res := f.mustApply(f.opts("later", files)); res.Statements != 0 || res.ToVersion != 1 {
			t.Errorf("the later run = %+v, want nothing to apply", res)
		}
		if l := f.lease(); l.Holder.Valid {
			t.Errorf("lease holder = %q, want NULL", l.Holder.String)
		}
	})
}

// TestApplier_SeedBlocked: a seed blocked by another session's uncommitted
// conflicting row stops within the lock wait with class LockTimeout, naming
// the statement, releases the lease, and a later apply finishes.
func TestApplier_SeedBlocked(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("seed")
		if _, err := f.apply(failAt(f.opts("first", files), 2)); !errors.Is(err, errBoom) {
			t.Fatalf("first = %s", f.safe(err))
		}
		ctx := t.Context()
		tx, err := f.x.Owner.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(f.safe(err))
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, "INSERT INTO s_t (id, a) VALUES (1, 2)"); err != nil {
			t.Fatal(f.safe(err))
		}
		o := f.opts("blocked", files)
		o.LockWait = 300 * time.Millisecond
		if env.Engine == dialect.Oracle {
			o.LockWait = time.Second
		}
		var start time.Time // the seed's start, as in DDLLockTimeout: the run's setup is not timed
		o = applier.WithHook(o, func(_ context.Context, p applier.HookPoint, _ dialect.Execer, _ string, i int) error {
			if p == applier.HookBefore && i == 2 {
				start = time.Now()
			}
			return nil
		})
		_, err = f.apply(o)
		elapsed := time.Since(start)
		if c := f.env.DB.Class(err); c != dialect.LockTimeout || !strings.Contains(err.Error(), "0001_seed.sql statement 2") {
			t.Errorf("Apply = %v (class %s), want LockTimeout naming 0001_seed.sql statement 2", err, c)
		}
		if elapsed > 5*time.Second {
			t.Errorf("Apply took %v, want under 5s", elapsed)
		}
		_ = tx.Rollback()
		if l := f.lease(); l.Holder.Valid {
			t.Errorf("lease holder = %q, want NULL", l.Holder.String)
		}
		// No seed row without its record: the interrupted seed was not
		// committed by the release.
		var before int
		if err := f.x.Owner.QueryRowContext(ctx, "SELECT count(*) FROM s_t").Scan(&before); err != nil || before != 0 || f.done() != 1 {
			t.Errorf("after the timeout: s_t rows = %d (%s), progress = %d; want 0 and 1", before, f.safe(err), f.done())
		}
		if res := f.mustApply(f.opts("later", files)); res.ToVersion != 1 {
			t.Errorf("the later run = %+v, want version 1", res)
		}
		var n int
		if err := f.x.Owner.QueryRowContext(ctx, "SELECT count(*) FROM s_t").Scan(&n); err != nil || n != 1 {
			t.Errorf("s_t has %d rows (%s), want 1", n, f.safe(err))
		}
	})
}

// TestApplier_ConcurrentSameTakeOver: two runs with identical options (the
// same Holder, the same TakeOver of an expired lease) start at once. One
// takes the lease and finishes; the other is refused and leaves the
// winner's lease untouched (it releases only what it took).
func TestApplier_ConcurrentSameTakeOver(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("lock")
		f.mustApply(f.opts("setup", files[:1]))
		f.setLease("h1", -60*1000)
		loserDone := make(chan struct{})
		var midHolder sql.NullString
		var sawMid bool
		hook := func(_ context.Context, p applier.HookPoint, _ dialect.Execer, file string, _ int) error {
			if p == applier.HookBefore && file == "0002_more.sql" {
				select {
				case <-loserDone:
				case <-time.After(90 * time.Second):
				}
				midHolder, sawMid = f.lease().Holder, true
			}
			return nil
		}
		o := applier.WithHook(f.opts("same", files), hook)
		o.TakeOver = "h1"
		type out struct {
			res applier.Result
			err error
		}
		outs := make(chan out, 2)
		var once sync.Once
		for range 2 {
			go func() {
				res, err := f.apply(o)
				if err != nil {
					once.Do(func() { close(loserDone) })
				}
				outs <- out{res, err}
			}()
		}
		var won, lost int
		for range 2 {
			r := <-outs
			var held *applier.LeaseHeldError
			switch {
			case r.err == nil && r.res.ToVersion == 2:
				won++
			case errors.Is(r.err, applier.ErrTakeOverRefused) || errors.As(r.err, &held):
				lost++
			default:
				t.Errorf("Apply = %+v, %s", r.res, f.safe(r.err))
			}
		}
		if won != 1 || lost != 1 {
			t.Errorf("won %d, lost %d; want 1 and 1", won, lost)
		}
		if !sawMid || midHolder.String != "same" {
			t.Errorf("mid-run the lease holder = %q (seen %v), want same (the loser left it alone)", midHolder.String, sawMid)
		}
	})
}

// TestApplier_ReleaseAfterCancel: the caller's context is canceled and the
// pinned session's release fails (test seam); the fresh-session release
// still runs on a context of its own, and a later plain run proceeds.
func TestApplier_ReleaseAfterCancel(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("five")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		o := applier.WithPinnedReleaseFailure(applier.WithHook(f.opts("canceled", files),
			func(_ context.Context, p applier.HookPoint, _ dialect.Execer, _ string, i int) error {
				if p == applier.HookBefore && i == 2 {
					cancel()
					return errBoom
				}
				return nil
			}))
		if _, err := applier.Apply(ctx, f.x.Owner, f.d, f.c, o); !errors.Is(err, errBoom) {
			t.Errorf("Apply = %s, want the hook's error", f.safe(err))
		}
		if l := f.lease(); l.Holder.Valid {
			t.Errorf("lease holder = %q, want NULL (released on a fresh session)", l.Holder.String)
		}
		if res := f.mustApply(f.opts("later", files)); res.ToVersion != 1 {
			t.Errorf("the later run = %+v, want version 1", res)
		}
	})
}

// TestApplier_ReleaseWaitCapped: the release waits for the lease row at most
// min(LockWait, 4 s), so with LockWait 30 s a row held through the release
// answers LockTimeout within the release's 5 s, and no fresh session waits
// again.
func TestApplier_ReleaseWaitCapped(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("five")
		var start time.Time
		var blocker *sql.Tx
		t.Cleanup(func() {
			if blocker != nil {
				_ = blocker.Rollback()
			}
		})
		o := applier.WithHook(f.opts("capped", files), func(ctx context.Context, p applier.HookPoint, _ dialect.Execer, _ string, i int) error {
			if p != applier.HookBefore || i != 2 {
				return nil
			}
			tx, err := f.x.Owner.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			blocker = tx
			var id int
			if err := tx.QueryRowContext(ctx, "SELECT id FROM schema_lease WHERE id = 1 FOR UPDATE").Scan(&id); err != nil {
				return err
			}
			start = time.Now()
			return errBoom
		})
		if applier.DefaultReleaseLockWait >= applier.DefaultReleaseTimeout {
			t.Fatalf("shipped releaseLockWait (%v) >= releaseTimeout (%v)", applier.DefaultReleaseLockWait, applier.DefaultReleaseTimeout)
		}
		relTimeout, relLock := 2*time.Second, 500*time.Millisecond
		if env.Engine == dialect.Oracle {
			relTimeout, relLock = 3*time.Second, time.Second
		}
		o = applier.WithReleaseTimeouts(o, relTimeout, relLock)
		o.LockWait, o.Lease = 30*time.Second, time.Minute
		_, err := f.apply(o)
		elapsed := time.Since(start)
		if !errors.Is(err, errBoom) || f.env.DB.Class(err) != dialect.LockTimeout {
			t.Errorf("Apply = %s (class %s), want the hook's error joined with LockTimeout", f.safe(err), f.env.DB.Class(err))
		}
		if limit := relLock + 800*time.Millisecond; start.IsZero() || elapsed > limit {
			t.Errorf("the release took %v after the row was locked, want under %v", elapsed, limit)
		}
	})
}

// TestApplier_TakeCommitUnknown: a take whose commit is in doubt (it did
// commit; the seam reports it unknown) runs no statement and releases the
// lease by holder name.
func TestApplier_TakeCommitUnknown(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		var rec recorder
		o := applier.WithTakeCommitUnknown(applier.WithHook(f.opts("doubt", f.load("five")), rec.hook(nil)))
		if _, err := f.apply(o); !errors.Is(err, store.ErrCommitUnknown) {
			t.Fatalf("Apply = %s, want ErrCommitUnknown", f.safe(err))
		}
		if s := rec.at(applier.HookBefore); len(s) != 0 {
			t.Errorf("statements ran: %v", s)
		}
		if l := f.lease(); l.Holder.Valid {
			t.Errorf("lease holder = %q, want NULL (released after the take in doubt)", l.Holder.String)
		}
	})
}

// TestApplier_SilentPeer: the owner's sockets freeze during an index
// statement; the run ends within its context plus AbortGrace (and then the
// release's own bounds, which a silent peer also fails), and the lease it
// held is left to expire. After the thaw and the lease's expiry the apply
// runs again and ends with the catalog of a fresh apply. On Oracle the
// orphaned statement may still hold its lock (ORA-00054, the applier's own
// lock-wait error, which a further run gets past) or may have created its
// object (ORA-00955, counted as done at the resume point once the catalog
// confirms it).
//
// Not covered, as part 1's refusals stay as they are: an orphaned
// check-constraint statement that completed is left to the operator
// (UnverifiedCheckError), as is an object that differs from its statement
// (CatalogMismatchError).
func TestApplier_SilentPeer(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("")
		target := 0
		for _, s := range files[0].Statements {
			if s.Kind == dialect.KindIndex {
				target = s.Index
				break
			}
		}
		if target == 0 {
			t.Fatalf("%s has no index statement to freeze during", files[0].Name)
		}
		var fz storetest.Freezer
		cfg := f.x.Login
		cfg.MaxOpenConns, cfg.MaxIdleConns = 2, 2
		db, err := store.OpenForTest(t.Context(), cfg, fz.Wrap)
		if err != nil {
			t.Fatal(f.safe(err))
		}
		defer func() { _ = db.Close() }()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		const runBound = 200 * time.Millisecond
		const grace = 200 * time.Millisecond
		defer store.SetGuardGraceForTest(grace)()
		releaseBound := 500 * time.Millisecond
		if env.Engine == dialect.Oracle {
			releaseBound = 1500 * time.Millisecond
		}
		var once sync.Once
		var frozenAt time.Time
		o := applier.WithHook(f.opts("silent-run", files),
			func(_ context.Context, p applier.HookPoint, _ dialect.Execer, file string, i int) error {
				if p == applier.HookBefore && file == files[0].Name && i == target {
					once.Do(func() {
						frozenAt = time.Now()
						fz.Freeze()
						time.AfterFunc(runBound, cancel)
					})
				}
				return nil
			})
		o = applier.WithReleaseTimeouts(o, releaseBound, releaseBound-100*time.Millisecond)
		o.LockWait, o.Lease = time.Second, 20*time.Second
		applied := make(chan struct{})
		go func() {
			defer close(applied)
			_, err = applier.Apply(ctx, db.SQL(), f.d, f.c, o)
		}()
		select {
		case <-applied:
		case <-time.After(2 * time.Minute):
			storetest.DumpGoroutines(t)
			t.Fatal("Apply over a frozen session did not return within 2 minutes")
		}
		if frozenAt.IsZero() {
			t.Fatalf("Apply returned before freezing the target statement: %s", f.safe(err))
		}
		elapsed := time.Since(frozenAt)
		if err == nil {
			t.Fatal("Apply succeeded over a frozen session")
		}
		// The statement ends within runBound plus AbortGrace. The release
		// then runs on a bound of its own (releaseBound) on the pinned
		// session and again on a fresh one, and a silent peer fails both.
		limit := runBound + grace + (releaseBound + grace) + releaseBound + 2*time.Second
		if elapsed > limit {
			t.Errorf("Apply returned after %v, want within %v", elapsed, limit)
		}
		t.Logf("Apply over a frozen session returned after %v: %s", elapsed, f.safe(err))
		fz.Thaw()
		if l := f.lease(); l.Holder.String != "silent-run" {
			t.Fatalf("lease holder = %q after the silent run, want silent-run (left to expire)", l.Holder.String)
		}
		f.exec("UPDATE schema_lease SET expires_at = "+f.d.NowPlusMillis(f.d.Placeholder(1))+" WHERE id = 1", -1000)

		o2 := f.opts("rescue-run", files)
		o2.TakeOver = "silent-run"
		var res applier.Result
		for attempt := 1; ; attempt++ {
			res, err = f.apply(o2)
			if err == nil {
				break
			}
			// The orphaned statement may still hold its lock: that ends as
			// the applier's own lock-wait error, and a further run (the
			// failed one released its lease, so no take-over) gets past it.
			if env.Engine != dialect.Oracle || f.d.Classify(err) != dialect.LockTimeout || attempt >= 6 {
				t.Fatalf("the apply after the thaw (attempt %d): %s", attempt, f.safe(err))
			}
			t.Logf("attempt %d ended as a lock-wait error: %s", attempt, f.safe(err))
			time.Sleep(5 * time.Second)
			o2 = f.opts("rescue-run", files)
		}
		if res.ToVersion != schema.Version() {
			t.Errorf("Result = %+v, want version %d", res, schema.Version())
		}
		if l := f.lease(); l.Holder.Valid {
			t.Errorf("lease holder = %q after the rerun, want NULL", l.Holder.String)
		}
		got := f.snapshot()
		f.wipe()
		f.mustApply(f.opts("fresh", files))
		if want := f.snapshot(); !reflect.DeepEqual(got, want) {
			t.Error("the catalog after the resumed apply differs from a fresh apply's")
		}
	})
}
