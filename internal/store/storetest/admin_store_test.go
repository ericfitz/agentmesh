//go:build store

package storetest

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

func TestMain(m *testing.M) { Main(m, Options{ExtraOwners: 2}) }

// endPinnedSession ends victim's pinned session, and no other, through
// killer's checked session. It lives in a test file: storetest exports
// nothing that kills a session by its id.
func endPinnedSession(t *testing.T, e dialect.Engine, victim, killer Admin) {
	t.Helper()
	ctx := t.Context()
	vp, kp := pinnedOf(t, victim), pinnedOf(t, killer)
	vp.mu.Lock()
	defer vp.mu.Unlock()
	kp.mu.Lock()
	defer kp.mu.Unlock()
	switch e {
	case dialect.Postgres:
		var pid int64
		if err := vp.conn.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
			t.Fatal(err)
		}
		var ok bool
		if err := kp.conn.QueryRowContext(ctx, "SELECT pg_terminate_backend($1, 5000)", pid).Scan(&ok); err != nil || !ok {
			t.Fatalf("terminate %d: %v %v", pid, ok, DescribeError("error", err))
		}
	case dialect.Oracle:
		var sid, serial, inst int64
		q := "SELECT sid, serial#, inst_id FROM gv$session WHERE sid = SYS_CONTEXT('USERENV','SID') AND inst_id = SYS_CONTEXT('USERENV','INSTANCE')"
		if err := vp.conn.QueryRowContext(ctx, q).Scan(&sid, &serial, &inst); err != nil {
			t.Fatal(err)
		}
		id := strconv.FormatInt(sid, 10) + "," + strconv.FormatInt(serial, 10) + ",@" + strconv.FormatInt(inst, 10)
		if _, err := kp.conn.ExecContext(ctx, "ALTER SYSTEM KILL SESSION '"+id+"' IMMEDIATE"); err != nil {
			t.Fatal(err)
		}
	}
}

func pinnedOf(t *testing.T, a Admin) *pinned {
	t.Helper()
	switch x := a.(type) {
	case *pgAdmin:
		return x.p
	case *oraAdmin:
		return x.p
	}
	t.Fatalf("unknown admin %T", a)
	return nil
}

// exists reports whether a run login exists, read by admin.
func exists(t *testing.T, e dialect.Engine, admin Admin, name string) bool {
	t.Helper()
	p := pinnedOf(t, admin)
	p.mu.Lock()
	defer p.mu.Unlock()
	q := "SELECT count(*) FROM pg_roles WHERE rolname = $1"
	if e == dialect.Oracle {
		// Users are in ALL_USERS; a role is not, but the admin is granted
		// every role it creates, so its USER_ROLE_PRIVS lists it.
		q = "SELECT count(*) FROM all_users WHERE username = :1"
		if _, suffix, _, _ := ParseRunName(name); suffix == "g" {
			q = "SELECT count(*) FROM user_role_privs WHERE granted_role = :1"
		}
		name = upper(name)
	}
	var n int
	if err := p.conn.QueryRowContext(t.Context(), q, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

func upper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 32
		}
	}
	return string(b)
}

func TestAdmin_LostSessionFailsClosed(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		ctx := t.Context()
		first := env.NewAdmin(t)
		second := env.NewAdmin(t)
		if err := first.CheckIdentity(ctx); err != nil {
			t.Fatal(err)
		}
		if err := second.CheckIdentity(ctx); err != nil {
			t.Fatal(err)
		}
		names, err := NewRunNames(NewRunID(time.Now()), 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if err := second.CheckIdentity(c); err != nil {
				t.Error(err)
				return
			}
			if err := second.DropRun(c, names); err != nil {
				t.Error(err)
			}
		})

		endPinnedSession(t, env.Engine, first, second)
		if err := first.CreateRun(ctx, names); err == nil {
			t.Fatal("CreateRun on a killed session succeeded")
		}
		for _, n := range []string{names.Owner.Name, names.Runtime.Name, names.Role} {
			if exists(t, env.Engine, second, n) {
				t.Errorf("%s exists after the failed CreateRun", n)
			}
		}
		if err := first.CreateRun(ctx, names); !errors.Is(err, ErrNotChecked) {
			t.Errorf("CreateRun after the loss: %v, want ErrNotChecked", DescribeError("error", err))
		}
		if err := first.CheckIdentity(ctx); err != nil {
			t.Fatal(err)
		}
		if err := first.CreateRun(ctx, names); err != nil {
			t.Fatalf("CreateRun after a new check: %v", DescribeError("error", err))
		}
		if !exists(t, env.Engine, second, names.Owner.Name) {
			t.Error("the owner does not exist after CreateRun")
		}
	})
}

func TestEnv_ExtraOwners(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		for i := 1; i <= 2; i++ {
			x := env.ExtraOwner(t, i)
			if x.Name != RunName(env.RunID, "a"+strconv.Itoa(i)+"o") || x.Config.Owner != x.Name || x.Config.User != env.RuntimeUser {
				t.Errorf("extra owner %d: %q, config owner %q user %q", i, x.Name, x.Config.Owner, x.Config.User)
			}
			var one int
			if err := x.Owner.QueryRowContext(t.Context(), oneQuery(env.Engine)).Scan(&one); err != nil {
				t.Errorf("extra owner %d cannot log in: %v", i, DescribeError("error", err))
			}
		}
	})
}

func oneQuery(e dialect.Engine) string {
	if e == dialect.Oracle {
		return "SELECT 1 FROM dual"
	}
	return "SELECT 1"
}

// A setup whose names collide with a live run rolls back nothing of that run:
// its session, role and schema survive.
func TestSetup_CollisionKeepsExistingRun(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		ctx := t.Context()
		adm := env.NewAdmin(t)
		names := env.names
		for _, u := range []*RunUser{&names.Owner, &names.Runtime} {
			pw, err := NewPassword()
			if err != nil {
				t.Fatal(err)
			}
			u.Password = pw
		}
		names.ExtraOwners = nil
		checked, err := setupRun(ctx, adm, names)
		var partial *CreateRunError
		if !checked || !errors.As(err, &partial) {
			t.Fatalf("setup of colliding names: checked %v, err %v", checked, DescribeError("error", err))
		}
		if err := dropOnly(adm, partial.Created); err != nil {
			t.Fatal(err)
		}
		if err := env.DB.SQL().PingContext(ctx); err != nil {
			t.Errorf("the existing run's pool no longer works: %v", DescribeError("error", err))
		}
		var n int64
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM probe").Scan(&n); err != nil {
			t.Errorf("the existing run's schema is gone: %v", DescribeError("error", err))
		}
		checker := env.NewAdmin(t)
		if err := checker.CheckIdentity(ctx); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{env.OwnerName, env.RuntimeUser, env.RuntimeRole} {
			if !exists(t, env.Engine, checker, name) {
				t.Errorf("%s was dropped", name)
			}
		}
	})
}

// On Postgres, a schema that exists before a run, with no login of its name,
// keeps its contents after a setup that collided with it.
func TestSetup_PreexistingSchemaKeptLive(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		if env.Engine != dialect.Postgres {
			t.Skip("a schema without a login of its name exists only on Postgres (an Oracle schema is a user)")
		}
		ctx := t.Context()
		adm := env.NewAdmin(t)
		if err := adm.CheckIdentity(ctx); err != nil {
			t.Fatal(err)
		}
		names, err := NewRunNames(NewRunID(time.Now()), 0)
		if err != nil {
			t.Fatal(err)
		}
		p := pinnedOf(t, adm)
		p.mu.Lock()
		for _, stmt := range []string{
			`CREATE SCHEMA "` + names.Owner.Name + `"`,
			`CREATE TABLE "` + names.Owner.Name + `".keep (c int)`,
			`INSERT INTO "` + names.Owner.Name + `".keep VALUES (7)`,
		} {
			if _, err := p.conn.ExecContext(ctx, stmt); err != nil {
				p.mu.Unlock()
				t.Fatal(err)
			}
		}
		p.mu.Unlock()
		t.Cleanup(func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			_, _ = p.conn.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS "`+names.Owner.Name+`" CASCADE`)
		})
		checked, err := setupRun(ctx, adm, names)
		var partial *CreateRunError
		if !checked || !errors.As(err, &partial) {
			t.Fatalf("setup over an existing schema: checked %v, err %v", checked, DescribeError("error", err))
		}
		if err := dropOnly(adm, partial.Created); err != nil {
			t.Fatal(err)
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		var c int
		if err := p.conn.QueryRowContext(ctx, `SELECT c FROM "`+names.Owner.Name+`".keep`).Scan(&c); err != nil || c != 7 {
			t.Errorf("the existing schema's table: %d, %v", c, DescribeError("error", err))
		}
		var roles int
		if err := p.conn.QueryRowContext(ctx, "SELECT count(*) FROM pg_roles WHERE rolname = $1", names.Owner.Name).Scan(&roles); err != nil || roles != 0 {
			t.Errorf("the role this attempt created was not dropped: %d, %v", roles, DescribeError("error", err))
		}
	})
}

// TestDropRun_Twice: a run dropped a second time (its users and role already
// gone) drops cleanly; on Oracle the role's second DROP answers ORA-01924.
func TestDropRun_Twice(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		ctx := t.Context()
		a := env.NewAdmin(t)
		if err := a.CheckIdentity(ctx); err != nil {
			t.Fatal(err)
		}
		names, err := NewRunNames(NewRunID(time.Now()), 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.CreateRun(ctx, names); err != nil {
			t.Fatal(err)
		}
		if err := a.DropRun(ctx, names); err != nil {
			t.Fatalf("first drop: %v", DescribeError("error", err))
		}
		if err := a.DropRun(ctx, names); err != nil {
			t.Fatalf("second drop: %v", DescribeError("error", err))
		}
	})
}
