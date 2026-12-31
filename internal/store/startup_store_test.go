//go:build store

package store_test

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/applier"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/schema"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestStartup_Passes(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if err := store.CheckStartup(t.Context(), env.DB); err != nil {
			t.Fatalf("CheckStartup = %s, want nil", safe(env.DB, err))
		}
	})
}

func TestStartup_VersionMismatch(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		want := schema.Version()
		p := env.DB.Dialect().Placeholder
		set := func(ctx context.Context, v int) error {
			_, err := env.Owner.ExecContext(ctx, "UPDATE schema_version SET version = "+p(1)+" WHERE id = 1", v) //nolint:gosec // a dialect placeholder only
			return err
		}
		if err := set(t.Context(), want-1); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := set(ctx, want); err != nil {
				t.Errorf("restore schema_version: %s", safe(env.DB, err))
			}
		})
		err := store.CheckStartup(t.Context(), env.DB)
		var vm *store.VersionMismatchError
		if !errors.As(err, &vm) || vm.Have != want-1 || vm.Want != want {
			t.Fatalf("CheckStartup = %v, want *VersionMismatchError{Have: %d, Want: %d}", err, want-1, want)
		}
	})
}

func TestStartup_SchemaNotApplied(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := env.ExtraOwner(t, 1)
		c := x.Config
		c.MaxOpenConns, c.MaxIdleConns = 1, 1
		db, err := store.Open(t.Context(), c)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		defer func() { _ = db.Close() }()
		err = store.CheckStartup(t.Context(), db)
		var vm *store.VersionMismatchError
		if !errors.As(err, &vm) || vm.Have != 0 || vm.Want != schema.Version() {
			t.Fatalf("CheckStartup = %v, want *VersionMismatchError{Have: 0, Want: %d}", err, schema.Version())
		}
		wantText := "schema version 0, this server needs " + strconv.Itoa(schema.Version()) + ": run agentmesh-server admin schema apply"
		if got := err.Error(); got != wantText {
			t.Errorf("text %q, want %q", got, wantText)
		}
	})
}

func TestStartup_RefusesOwnerLogin(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if err := store.CheckStartup(t.Context(), env.OwnerStore()); !errors.Is(err, store.ErrLoginOwnsSchema) {
			t.Errorf("the owner's login: CheckStartup = %v, want ErrLoginOwnsSchema", safe(env.DB, err))
		}
		if env.Engine != dialect.Postgres {
			return
		}
		x := env.ExtraOwner(t, 1)
		// The session's effective role is restricted, its login is not: the
		// login can RESET ROLE back to one that is a member of the owner role.
		t.Run("restricted current_user", func(t *testing.T) {
			env.GrantOwnerRole(t, x.Name, false)
			env.GrantRuntimeRole(t, x.Name)
			c := x.Login
			c.Owner = env.OwnerName
			c.MaxOpenConns, c.MaxIdleConns = 1, 1
			db, err := store.Open(t.Context(), c)
			if err != nil {
				t.Fatal(safe(env.DB, err))
			}
			defer func() { _ = db.Close() }()
			if _, err := db.SQL().ExecContext(t.Context(), `SET ROLE "`+env.RuntimeRole+`"`); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			var current, session string
			if err := db.SQL().QueryRowContext(t.Context(), "SELECT current_user, session_user").Scan(&current, &session); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			if current != env.RuntimeRole || session != x.Name {
				t.Fatalf("current_user %s, session_user %s: want the runtime role over the extra owner", current, session)
			}
			if err := store.CheckStartup(t.Context(), db); !errors.Is(err, store.ErrLoginOwnsSchema) {
				t.Errorf("CheckStartup = %v, want ErrLoginOwnsSchema", safe(env.DB, err))
			}
		})
		for _, inherit := range []bool{true, false} {
			t.Run(map[bool]string{true: "inherit", false: "noinherit"}[inherit], func(t *testing.T) {
				env.GrantOwnerRole(t, x.Name, inherit)
				c := x.Login
				c.Owner = env.OwnerName
				c.MaxOpenConns, c.MaxIdleConns = 1, 1
				db, err := store.Open(t.Context(), c)
				if err != nil {
					t.Fatal(safe(env.DB, err))
				}
				defer func() { _ = db.Close() }()
				if err := store.CheckStartup(t.Context(), db); !errors.Is(err, store.ErrLoginOwnsSchema) {
					t.Errorf("a member of the owner role: CheckStartup = %v, want ErrLoginOwnsSchema", safe(env.DB, err))
				}
			})
		}
	})
}

// TestStartup_TextIndex: on Oracle a text index rebuilt by hand without its
// settings is refused.
func TestStartup_TextIndex(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("Oracle only")
		}
		// Extra owner 2: the schema applied here stays, and extra owner 1's
		// stays empty.
		x := env.ExtraOwner(t, 2)
		files, err := schema.Load(env.Engine)
		if err != nil {
			t.Fatal(err)
		}
		d := env.DB.Dialect()
		if _, err := applier.Apply(t.Context(), x.Owner, d, d.Catalog(x.Name), applier.Options{
			Owner: x.Name, RuntimeRole: env.RuntimeRole, Holder: applier.NewHolder(), Files: files,
		}); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		c := x.Config
		c.MaxOpenConns, c.MaxIdleConns = 1, 1
		db, err := store.Open(t.Context(), c)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		defer func() { _ = db.Close() }()
		exec := func(q string) {
			t.Helper()
			if _, err := x.Owner.ExecContext(t.Context(), q); err != nil {
				t.Fatal(safe(env.DB, err))
			}
		}
		// check logs what the runtime user sees, then runs the start checks.
		check := func() error {
			t.Helper()
			var status, op, params sql.NullString
			if err := db.SQL().QueryRowContext(t.Context(), "SELECT status, domidx_opstatus, parameters FROM all_indexes"+
				" WHERE owner = :1 AND index_name = 'SITEM_WORDS_IX'", strings.ToUpper(x.Name)).Scan(&status, &op, &params); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			err := store.CheckStartup(t.Context(), db)
			t.Logf("status %s, opstatus %s, parameters %q: %v", status.String, op.String, params.String, err)
			return err
		}
		if err := check(); err != nil {
			t.Fatalf("the schema file's index: CheckStartup = %v, want nil", err)
		}
		exec("ALTER INDEX sitem_words_ix REBUILD PARAMETERS ('REPLACE METADATA NONTRANSACTIONAL')")
		if err := check(); err == nil {
			t.Error("a nontransactional index: CheckStartup = nil, want a refusal")
		}
		exec("DROP INDEX sitem_words_ix")
		exec("CREATE INDEX sitem_words_ix ON search_items (words) INDEXTYPE IS CTXSYS.CONTEXT")
		if err := check(); err == nil {
			t.Error("an index without PARAMETERS: CheckStartup = nil, want a refusal")
		}
	})
}
