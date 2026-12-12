//go:build store

package storetest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/pg"
)

// checkedAdmin is a new admin of the Env with a passed identity check.
func checkedAdmin(t *testing.T, env *Env) Admin {
	t.Helper()
	a := env.NewAdmin(t)
	if err := a.CheckIdentity(t.Context()); err != nil {
		t.Fatal(err)
	}
	return a
}

// newRun creates a run whose id encodes created, and resets it at cleanup.
func newRun(t *testing.T, env *Env, a Admin, created time.Time, extraOwners int) RunNames {
	t.Helper()
	names, err := NewRunNames(NewRunID(created), extraOwners)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.CreateRun(t.Context(), names); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupReset(t, env, names.RunID) })
	return names
}

func cleanupReset(t *testing.T, env *Env, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	a, err := env.newAdm()
	if err != nil {
		t.Error(err)
		return
	}
	defer func() { _ = a.close() }()
	if _, err := Reset(ctx, a, ResetOptions{RunID: id}); err != nil {
		t.Errorf("cleanup reset of %s: %v", id, DescribeError("error", err))
	}
}

// gone fails the test for each name of names that still exists, read by a.
func gone(t *testing.T, env *Env, a Admin, names ...string) {
	t.Helper()
	for _, n := range names {
		if n != "" && exists(t, env.Engine, a, n) {
			t.Errorf("%s still exists", n)
		}
	}
}

func schemaExists(t *testing.T, a Admin, name string) bool {
	t.Helper()
	p := pinnedOf(t, a)
	p.mu.Lock()
	defer p.mu.Unlock()
	var n int
	if err := p.conn.QueryRowContext(t.Context(), "SELECT count(*) FROM pg_namespace WHERE nspname = $1", name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

// userConfig is the run's store configuration for login u with owner.
func userConfig(env *Env, u RunUser, owner string) store.Config {
	c := env.Config
	c.User, c.Password, c.Owner = u.Name, u.Password, owner
	c.MaxOpenConns, c.MaxIdleConns = 1, 1
	return c
}

func TestReset_DropsRun(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		ctx := t.Context()
		a := checkedAdmin(t, env)
		names := newRun(t, env, a, time.Now(), 0)
		other := newRun(t, env, a, time.Now(), 0)

		owner, err := store.Open(ctx, userConfig(env, names.Owner, names.Owner.Name))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = owner.Close() }()
		stmts := []string{`CREATE TABLE t (x int)`, `INSERT INTO t VALUES (1)`,
			`GRANT USAGE ON SCHEMA "` + names.Owner.Name + `" TO "` + names.Role + `"`,
			`GRANT SELECT, UPDATE ON t TO "` + names.Role + `"`}
		if env.Engine == dialect.Oracle {
			stmts = []string{`CREATE TABLE t (x NUMBER)`, `INSERT INTO t VALUES (1)`,
				`GRANT SELECT, UPDATE ON t TO "` + upper(names.Role) + `"`}
		}
		for _, s := range stmts {
			if _, err := owner.SQL().ExecContext(ctx, s); err != nil {
				t.Fatalf("%s: %v", s, DescribeError("error", err))
			}
		}
		rt, err := store.Open(ctx, userConfig(env, names.Runtime, names.Owner.Name))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rt.Close() }()
		tx, err := rt.SQL().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `UPDATE t SET x = 2`); err != nil {
			t.Fatal(err)
		}

		res, err := Reset(ctx, env.NewAdmin(t), ResetOptions{RunID: names.RunID})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(res.Roles, []string{names.Role}) || len(res.Users) != 2 {
			t.Errorf("result %+v", res)
		}
		gone(t, env, a, names.Owner.Name, names.Runtime.Name, names.Role)
		if env.Engine == dialect.Postgres && schemaExists(t, a, names.Owner.Name) {
			t.Error("the owner's schema is left")
		}
		for _, n := range []string{other.Owner.Name, other.Runtime.Name, other.Role} {
			if !exists(t, env.Engine, a, n) {
				t.Errorf("another run's %s was dropped", n)
			}
		}
	})
}

func TestReset_SecondRunFindsNothing(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		a := checkedAdmin(t, env)
		names := newRun(t, env, a, time.Now(), 1)
		if _, err := Reset(t.Context(), a, ResetOptions{RunID: names.RunID}); err != nil {
			t.Fatal(err)
		}
		res, err := Reset(t.Context(), a, ResetOptions{RunID: names.RunID})
		if err != nil || len(res.Users)+len(res.Roles)+len(res.Schemas) != 0 {
			t.Errorf("second reset: %+v, %v", res, DescribeError("error", err))
		}
	})
}

func TestReset_FinishesPartialRun(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		ctx := t.Context()
		a := checkedAdmin(t, env)
		// Leftovers of failed resets: a role with no users; a runtime user
		// with no owner; an extra owner alone (on Postgres with its schema).
		roleOnly := newRun(t, env, a, time.Now(), 0)
		userOnly := newRun(t, env, a, time.Now(), 0)
		extraOnly := newRun(t, env, a, time.Now(), 1)
		partial := []RunNames{
			{RunID: roleOnly.RunID, Owner: roleOnly.Owner, Runtime: roleOnly.Runtime},
			{RunID: userOnly.RunID, Owner: userOnly.Owner, Role: userOnly.Role},
			{RunID: extraOnly.RunID, Owner: extraOnly.Owner, Runtime: extraOnly.Runtime, Role: extraOnly.Role},
		}
		for _, p := range partial {
			if err := a.DropRun(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
		x := extraOnly.ExtraOwners[0].Name
		if !exists(t, env.Engine, a, roleOnly.Role) || !exists(t, env.Engine, a, userOnly.Runtime.Name) || !exists(t, env.Engine, a, x) {
			t.Fatal("the partial runs were not made")
		}
		if env.Engine == dialect.Postgres && !schemaExists(t, a, x) {
			t.Fatal("the extra owner's schema was not made")
		}
		for _, n := range []RunNames{roleOnly, userOnly, extraOnly} {
			if _, err := Reset(ctx, a, ResetOptions{RunID: n.RunID}); err != nil {
				t.Fatal(err)
			}
		}
		gone(t, env, a, roleOnly.Role, userOnly.Runtime.Name, x)
		if env.Engine == dialect.Postgres && schemaExists(t, a, x) {
			t.Error("the extra owner's schema is left")
		}
	})
}

func TestReset_Overlapping(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		a := checkedAdmin(t, env)
		names := newRun(t, env, a, time.Now(), 1)
		admins := []Admin{env.NewAdmin(t), env.NewAdmin(t)}
		errs := make([]error, len(admins))
		var wg sync.WaitGroup
		for i, adm := range admins {
			wg.Go(func() { _, errs[i] = Reset(t.Context(), adm, ResetOptions{RunID: names.RunID}) })
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Errorf("reset %d: %v", i, DescribeError("error", err))
			}
		}
		gone(t, env, a, names.Owner.Name, names.Runtime.Name, names.Role, names.ExtraOwners[0].Name)
	})
}

func TestReset_StaleByAge(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		now := time.Now()
		a := checkedAdmin(t, env)
		old := newRun(t, env, a, now.Add(-5*time.Hour), 0)
		young := newRun(t, env, a, now.Add(-time.Hour), 0)
		// Only this test's runs: a concurrent suite's stale runs are its own.
		res, err := Reset(t.Context(), env.NewAdmin(t), ResetOptions{Stale: true, Now: now,
			only: map[string]bool{old.RunID: true, young.RunID: true, env.RunID: true}})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(res.Roles, old.Role) || slices.Contains(res.Roles, young.Role) || slices.Contains(res.Roles, env.RuntimeRole) {
			t.Errorf("result %+v", res)
		}
		gone(t, env, a, old.Owner.Name, old.Runtime.Name, old.Role)
		for _, n := range []string{young.Owner.Name, young.Runtime.Name, young.Role, env.OwnerName, env.RuntimeRole} {
			if !exists(t, env.Engine, a, n) {
				t.Errorf("%s was dropped", n)
			}
		}
	})
}

// wrongIdentityAdmin is an admin whose expected identity is not the
// database's: on Postgres another database name, on Oracle another
// identity_value in a copy of .local/test-db.json.
func wrongIdentityAdmin(t *testing.T, env *Env) (Admin, string) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	const wrong = "AMTEST_WRONG_DB"
	switch env.Engine {
	case dialect.Postgres:
		tg, err := loadTargets(func(k string) string {
			if k == EnvEngines {
				return "postgres"
			}
			return os.Getenv(k)
		}, wd)
		if err != nil {
			t.Fatal(err)
		}
		good := *tg.pg
		c, err := pg.NewConnector(good.connect(), good.User, good.Password.Reveal(), 10*time.Second, store.Dial)
		if err != nil {
			t.Fatal(err)
		}
		bc, err := store.NewBoundedConnector(c, dialect.Postgres)
		if err != nil {
			t.Fatal(err)
		}
		w := good
		w.Database = strings.ToLower(wrong)
		a := newPgAdmin(w, bc)
		t.Cleanup(func() { _ = a.close() })
		return a, good.Database
	case dialect.Oracle:
		local, err := FindLocalDir(wd)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(local, "test-db.json")) //nolint:gosec // the checkout's copy
		if err != nil {
			t.Fatal(err)
		}
		var top map[string]map[string]any
		if err := json.Unmarshal(raw, &top); err != nil {
			t.Fatal(err)
		}
		good, _ := top["oracle"]["identity_value"].(string)
		top["oracle"]["identity_value"] = wrong
		dir := filepath.Join(t.TempDir(), "local")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		out, _ := json.Marshal(top)
		if err := os.WriteFile(filepath.Join(dir, "test-db.json"), out, 0o600); err != nil {
			t.Fatal(err)
		}
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		dial := ConnectorDialer(OraConnectorFactory(OracleAccount, secret.New(os.Getenv(EnvAdbPW))))
		a := newOraAdminFor(filepath.Join(home, ".keys"), dir, dial, nil)
		t.Cleanup(func() { _ = a.close() })
		return a, good
	}
	t.Fatal("unknown engine")
	return nil, ""
}

func TestReset_RefusesWrongDatabase(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		a := checkedAdmin(t, env)
		names := newRun(t, env, a, time.Now(), 0)
		w, found := wrongIdentityAdmin(t, env)
		_, err := Reset(t.Context(), w, ResetOptions{RunID: names.RunID})
		if err == nil {
			t.Fatal("a reset of the wrong database passed")
		}
		if msg := err.Error(); !strings.Contains(strings.ToUpper(msg), "AMTEST_WRONG_DB") || found == "" || !strings.Contains(msg, found) {
			t.Errorf("the error does not name the expected and the found value: %v", DescribeError("error", err))
		}
		for _, n := range []string{names.Owner.Name, names.Runtime.Name, names.Role} {
			if !exists(t, env.Engine, a, n) {
				t.Errorf("%s was dropped", n)
			}
		}
	})
}

// nameExists reads, as a, whether a user or role of exactly name exists.
func nameExists(t *testing.T, e dialect.Engine, a Admin, name string) bool {
	t.Helper()
	p := pinnedOf(t, a)
	p.mu.Lock()
	defer p.mu.Unlock()
	q := "SELECT count(*) FROM pg_roles WHERE rolname = $1"
	if e == dialect.Oracle {
		q = "SELECT (SELECT count(*) FROM all_users WHERE username = :1) + (SELECT count(*) FROM user_role_privs WHERE granted_role = :2) FROM dual"
		var n int
		if err := p.conn.QueryRowContext(context.Background(), q, upper(name), upper(name)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n > 0
	}
	var n int
	if err := p.conn.QueryRowContext(context.Background(), q, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

func adminExec(t *testing.T, a Admin, stmt string) error {
	t.Helper()
	p := pinnedOf(t, a)
	p.mu.Lock()
	defer p.mu.Unlock()
	_, err := p.conn.ExecContext(context.Background(), stmt)
	return err
}

func TestReset_IgnoresOtherNames(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		a := checkedAdmin(t, env)
		user, role := env.Unique("amtest_zz"), env.Unique("amtest_zz")
		create := []string{`CREATE ROLE "` + user + `" LOGIN`, `CREATE ROLE "` + role + `" NOLOGIN`}
		drop := []string{`DROP ROLE IF EXISTS "` + user + `"`, `DROP ROLE IF EXISTS "` + role + `"`}
		if env.Engine == dialect.Oracle {
			pw, err := NewPassword()
			if err != nil {
				t.Fatal(err)
			}
			create = []string{`CREATE USER "` + upper(user) + `" IDENTIFIED BY "` + pw.Reveal() + `"`, `CREATE ROLE "` + upper(role) + `"`}
			drop = []string{`DROP USER "` + upper(user) + `" CASCADE`, `DROP ROLE "` + upper(role) + `"`}
		}
		t.Cleanup(func() {
			for _, s := range drop {
				_ = adminExec(t, a, s)
			}
			if nameExists(t, env.Engine, a, user) || nameExists(t, env.Engine, a, role) {
				t.Errorf("cleanup left %s or %s", user, role)
			}
		})
		for _, s := range create {
			if err := adminExec(t, a, s); err != nil {
				t.Fatal(DescribeError("create", err))
			}
		}
		users, roles, err := a.ListRunNames(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range append(users, roles...) {
			if strings.HasPrefix(n, "amtest_zz") {
				t.Errorf("listed %s", n)
			}
		}
		if !slices.Contains(users, env.RuntimeUser) || !slices.Contains(roles, env.RuntimeRole) {
			t.Errorf("the run's own names are not listed: %v %v", users, roles)
		}
		// A sweep that takes every run it is allowed (Now far ahead), limited
		// to a throwaway run of this test: the two names that are not run
		// names survive it.
		mine := newRun(t, env, a, time.Now(), 0)
		res, err := Reset(t.Context(), env.NewAdmin(t), ResetOptions{Stale: true, Now: time.Now().Add(100 * time.Hour),
			only: map[string]bool{mine.RunID: true}})
		if err != nil || !slices.Contains(res.Roles, mine.Role) {
			t.Fatalf("%+v %v", res, DescribeError("error", err))
		}
		if !nameExists(t, env.Engine, a, user) || !nameExists(t, env.Engine, a, role) {
			t.Error("a name that is not a run name was dropped")
		}
	})
}

func TestReset_KillsOnlyRunSessions(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		a := checkedAdmin(t, env)
		bystander := checkedAdmin(t, env)
		names := newRun(t, env, a, time.Now(), 0)
		if _, err := Reset(t.Context(), a, ResetOptions{RunID: names.RunID}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := bystander.ListRunNames(t.Context()); err != nil {
			t.Errorf("the second admin session did not survive the reset: %v", DescribeError("error", err))
		}
	})
}

// TestReset_KeepsForeignSchema: a schema named like a run owner but owned by
// another role (here the admin) is never dropped; the reset fails naming it.
func TestReset_KeepsForeignSchema(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		if env.Engine != dialect.Postgres {
			t.Skip("Postgres only: Oracle schemas are users")
		}
		a := checkedAdmin(t, env)
		id := NewRunID(time.Now())
		owner := RunName(id, "o")
		if err := stageForeignSchema(t, a, owner); err != nil {
			t.Fatal(err)
		}
		_, err := Reset(t.Context(), env.NewAdmin(t), ResetOptions{RunID: id})
		if err == nil || !strings.Contains(err.Error(), "schema "+owner+" is owned by am_test_admin") {
			t.Errorf("err %v", DescribeError("error", err))
		}
		if !schemaExists(t, a, owner) || !nameExists(t, env.Engine, a, owner) {
			t.Error("the foreign schema or the login was dropped")
		}
		p := pinnedOf(t, a)
		p.mu.Lock()
		defer p.mu.Unlock()
		var n int
		if err := p.conn.QueryRowContext(context.Background(), `SELECT count(*) FROM pg_tables WHERE schemaname = $1 AND tablename = 'marker'`, owner).Scan(&n); err != nil || n != 1 {
			t.Errorf("the marker table is gone: %d %v", n, DescribeError("error", err))
		}
	})
}

// stageForeignSchema creates the login owner, then a schema of that name
// owned by the admin with a marker table. Each cleanup is registered only
// after its own CREATE succeeded, so a collision never drops an object the
// test did not create; t.Cleanup's order drops the schema before the role.
func stageForeignSchema(t *testing.T, a Admin, owner string) error {
	t.Helper()
	if err := adminExec(t, a, `CREATE ROLE "`+owner+`" LOGIN`); err != nil {
		return DescribeError("create role", err)
	}
	t.Cleanup(func() { dropFixture(t, a, "role "+owner, `DROP ROLE IF EXISTS "`+owner+`"`) })
	if err := adminExec(t, a, `CREATE SCHEMA "`+owner+`"`); err != nil {
		return DescribeError("create schema", err)
	}
	t.Cleanup(func() { dropFixture(t, a, "schema "+owner, `DROP SCHEMA IF EXISTS "`+owner+`" CASCADE`) })
	if err := adminExec(t, a, `CREATE TABLE "`+owner+`".marker (x int)`); err != nil {
		return DescribeError("create marker", err)
	}
	return nil
}

// TestStageForeignSchema_Collisions: a collision at either CREATE fails with
// that CREATE's duplicate-object code and leaves the pre-existing object, and
// its marker, in place after the staging's cleanup. Each fixture's cleanup is
// registered right after its own CREATE succeeded, so a failure partway drops
// exactly what this test created and nothing else.
func TestStageForeignSchema_Collisions(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		if env.Engine != dialect.Postgres {
			t.Skip("Postgres only")
		}
		a := checkedAdmin(t, env)
		cases := []struct {
			at, want, marker string
			fixture          func(t *testing.T, owner string)
		}{
			{"role", "create role: SQLSTATE 42710",
				`SELECT count(*) FROM pg_shdescription d JOIN pg_roles r ON r.oid = d.objoid WHERE r.rolname = $1 AND d.description = 'marker'`,
				func(t *testing.T, owner string) {
					mustExec(t, a, `CREATE ROLE "`+owner+`" LOGIN`)
					t.Cleanup(func() { dropFixture(t, a, "role "+owner, `DROP ROLE IF EXISTS "`+owner+`"`) })
					mustExec(t, a, `COMMENT ON ROLE "`+owner+`" IS 'marker'`)
				}},
			{"schema", "create schema: SQLSTATE 42P06",
				`SELECT count(*) FROM pg_tables WHERE schemaname = $1 AND tablename = 'marker'`,
				func(t *testing.T, owner string) {
					mustExec(t, a, `CREATE SCHEMA "`+owner+`"`)
					t.Cleanup(func() { dropFixture(t, a, "schema "+owner, `DROP SCHEMA IF EXISTS "`+owner+`" CASCADE`) })
					mustExec(t, a, `CREATE TABLE "`+owner+`".marker (x int)`)
				}},
		}
		for _, c := range cases {
			t.Run("collision at "+c.at, func(t *testing.T) {
				owner := RunName(NewRunID(time.Now()), "o")
				c.fixture(t, owner)
				t.Run("stage", func(t *testing.T) {
					err := stageForeignSchema(t, a, owner)
					if err == nil || err.Error() != c.want {
						t.Errorf("staging error %v, want %q", err, c.want)
					}
				})
				// The staging's cleanups have run; this test's have not.
				p := pinnedOf(t, a)
				p.mu.Lock()
				var n int
				err := p.conn.QueryRowContext(context.Background(), c.marker, owner).Scan(&n)
				p.mu.Unlock()
				if err != nil || n != 1 {
					t.Errorf("the pre-existing %s and its marker did not survive: %d %v", c.at, n, DescribeError("error", err))
				}
			})
		}
	})
}

// dropFixture runs a fixture's DROP and reports a failure naming the object,
// with the error's class only.
func dropFixture(t *testing.T, a Admin, object, stmt string) {
	t.Helper()
	if err := adminExec(t, a, stmt); err != nil {
		t.Errorf("could not drop the fixture %s: %v", object, DescribeError("drop", err))
	}
}

// mustExec runs one admin statement and stops the test on an error.
func mustExec(t *testing.T, a Admin, stmt string) {
	t.Helper()
	if err := adminExec(t, a, stmt); err != nil {
		t.Fatal(DescribeError("fixture", err))
	}
}
