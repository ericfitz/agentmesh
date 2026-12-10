//go:build store

package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store"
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
			if err := set(context.Background(), want); err != nil {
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
		if got, wantText := err.Error(), "schema version 0, this server needs 1: run agentmesh-server admin schema apply"; schema.Version() == 1 && got != wantText {
			t.Errorf("text %q, want %q", got, wantText)
		}
	})
}

func TestStartup_RefusesOwnerLogin(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if err := store.CheckStartup(t.Context(), env.OwnerStore()); !errors.Is(err, store.ErrLoginOwnsSchema) {
			t.Errorf("the owner's login: CheckStartup = %v, want ErrLoginOwnsSchema", err)
		}
		if env.Engine != dialect.Postgres {
			return
		}
		x := env.ExtraOwner(t, 1)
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
					t.Errorf("a member of the owner role: CheckStartup = %v, want ErrLoginOwnsSchema", err)
				}
			})
		}
	})
}
