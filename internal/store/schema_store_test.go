//go:build store

package store_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/schema"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// productOwner is the run's owner, which holds the product schema the
// harness applied with the applier (its own three tables included) and the
// probe fixture.
func productOwner(t *testing.T, env *storetest.Env) storetest.ExtraOwner {
	t.Helper()
	return storetest.ExtraOwner{Name: env.OwnerName, Owner: env.Owner, Config: env.Config}
}

// applied drops the probe fixture's tables from s, leaving the schema the
// applier installed.
func applied(s dialect.Snapshot) dialect.Snapshot {
	s.Tables = slices.DeleteFunc(slices.Clone(s.Tables), func(tb dialect.TableInfo) bool {
		return strings.HasPrefix(tb.Name, "probe")
	})
	return s
}

func catalogOf(env *storetest.Env, x storetest.ExtraOwner) dialect.Catalog {
	return env.DB.Dialect().Catalog(x.Name)
}

func TestCatalog_Descriptors(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := productOwner(t, env)
		c := catalogOf(env, x)
		has := func(k dialect.Kind, o dialect.Object) bool {
			t.Helper()
			ok, err := c.Has(t.Context(), x.Owner, k, o)
			if err != nil {
				t.Fatalf("Has(%s, %+v): %s", k, o, safe(env.DB, err))
			}
			return ok
		}
		files, err := schema.Load(env.Engine)
		if err != nil {
			t.Fatal(err)
		}
		named := 0
		for _, s := range files[0].Statements {
			if s.Kind == dialect.KindSeed || s.Kind == dialect.KindGrant {
				if _, err := c.Has(t.Context(), x.Owner, s.Kind, s.Object); !errors.Is(err, dialect.ErrNoObject) {
					t.Errorf("Has(%s) error %v, want ErrNoObject", s.Kind, safe(env.DB, err))
				}
				continue
			}
			named++
			if s.Kind == dialect.KindTable && s.Object.Table == "counters" {
				continue // 0002 appends last_created_at: the 0001 header no longer lists every column
			}
			if !has(s.Kind, s.Object) {
				t.Errorf("statement %d (%s %+v): Has is false", s.Index, s.Kind, s.Object)
			}
		}
		if named != 6 {
			t.Fatalf("%d statements name an object, want 6", named)
		}
		obj := func(o dialect.Object) dialect.Object { return o }
		yes := []struct {
			k dialect.Kind
			o dialect.Object
		}{
			{dialect.KindColumn, obj(dialect.Object{Table: "identities", Column: "id", Type: "id"})},
			{dialect.KindColumn, obj(dialect.Object{Table: "identities", Column: "name", Type: "string(63)"})},
			{dialect.KindColumn, obj(dialect.Object{Table: "identities", Column: "admin", Type: "boolean"})},
			{dialect.KindColumn, obj(dialect.Object{Table: "identities", Column: "scope_id", Type: "integer"})},
			{dialect.KindColumn, obj(dialect.Object{Table: "identities", Column: "created_at", Type: "time"})},
			{dialect.KindColumn, obj(dialect.Object{Table: "server_tokens", Column: "token_hash", Type: "string(64)"})},
			{dialect.KindNotNull, obj(dialect.Object{Table: "identities", Column: "name"})},
			{dialect.KindConstraint, obj(dialect.Object{Table: "lock_rows", Constraint: "lock_rows_pk", ConstraintKind: dialect.PrimaryKey, Columns: []string{"name"}})},
			{dialect.KindConstraint, obj(dialect.Object{Table: "counters", Constraint: "counters_pk", ConstraintKind: dialect.PrimaryKey, Columns: []string{"name"}})},
			{dialect.KindConstraint, obj(dialect.Object{Table: "server_tokens", Constraint: "server_tokens_pk", ConstraintKind: dialect.PrimaryKey, Columns: []string{"id"}})},
			{dialect.KindNull, obj(dialect.Object{Table: "identities", Column: "retired_at"})},
			{dialect.KindConstraint, obj(dialect.Object{Table: "identities", Constraint: "identities_pk", ConstraintKind: dialect.PrimaryKey, Columns: []string{"id"}})},
			{dialect.KindConstraint, obj(dialect.Object{Table: "identities", Constraint: "identities_name_uq", ConstraintKind: dialect.UniqueKey, Columns: []string{"name"}})},
			{dialect.KindConstraint, obj(dialect.Object{Table: "identities", Constraint: "identities_kind_ck", ConstraintKind: dialect.Check, Columns: []string{"kind"}})},
			{dialect.KindConstraint, obj(dialect.Object{Table: "server_tokens", Constraint: "server_tokens_identity_fk", ConstraintKind: dialect.ForeignKey,
				Columns: []string{"identity_id"}, RefTable: "identities", RefColumns: []string{"id"}})},
			{dialect.KindDropTable, obj(dialect.Object{Table: "no_such_table"})},
			{dialect.KindDropColumn, obj(dialect.Object{Table: "identities", Column: "no_such_column"})},
			{dialect.KindDropConstraint, obj(dialect.Object{Table: "identities", Constraint: "no_such_constraint"})},
			{dialect.KindDropIndex, obj(dialect.Object{Table: "server_tokens", Index: "no_such_ix"})},
		}
		for _, y := range yes {
			if !has(y.k, y.o) {
				t.Errorf("Has(%s, %+v) is false", y.k, y.o)
			}
		}
		fk := dialect.Object{Table: "server_tokens", Constraint: "server_tokens_identity_fk", ConstraintKind: dialect.ForeignKey,
			Columns: []string{"identity_id"}, RefTable: "counters", RefColumns: []string{"id"}}
		no := []struct {
			what string
			k    dialect.Kind
			o    dialect.Object
		}{
			{"a wrong column list", dialect.KindTable, obj(dialect.Object{Table: "lock_rows", Columns: []string{"name", "extra"}})},
			{"columns out of order", dialect.KindTable, obj(dialect.Object{Table: "counters", Columns: []string{"value", "name"}})},
			{"a missing table", dialect.KindTable, obj(dialect.Object{Table: "no_such_table", Columns: []string{"name"}})},
			{"string(63) for string(64)", dialect.KindColumn, obj(dialect.Object{Table: "server_tokens", Column: "token_hash", Type: "string(63)"})},
			{"integer for id", dialect.KindColumn, obj(dialect.Object{Table: "identities", Column: "id", Type: "integer"})},
			{"null for not null", dialect.KindNull, obj(dialect.Object{Table: "identities", Column: "name"})},
			{"a non-unique index declared unique", dialect.KindIndex, obj(dialect.Object{Index: "server_tokens_identity_ix", Table: "server_tokens", Columns: []string{"identity_id"}, Unique: true})},
			{"a unique index declared non-unique", dialect.KindIndex, obj(dialect.Object{Index: "server_tokens_hash_uq", Table: "server_tokens", Columns: []string{"token_hash"}})},
			{"a missing constraint", dialect.KindConstraint, obj(dialect.Object{Table: "identities", Constraint: "identities_x_uq", ConstraintKind: dialect.UniqueKey, Columns: []string{"name"}})},
			{"a constraint of another kind", dialect.KindConstraint, obj(dialect.Object{Table: "identities", Constraint: "identities_name_uq", ConstraintKind: dialect.PrimaryKey, Columns: []string{"name"}})},
			{"a constraint with other columns", dialect.KindConstraint, obj(dialect.Object{Table: "identities", Constraint: "identities_name_uq", ConstraintKind: dialect.UniqueKey, Columns: []string{"kind"}})},
			{"a foreign key to another table", dialect.KindConstraint, fk},
			{"a table that exists, as dropped", dialect.KindDropTable, obj(dialect.Object{Table: "identities"})},
			{"a column that exists, as dropped", dialect.KindDropColumn, obj(dialect.Object{Table: "identities", Column: "name"})},
			{"an index that exists, as dropped", dialect.KindDropIndex, obj(dialect.Object{Table: "server_tokens", Index: "server_tokens_identity_ix"})},
			{"a constraint that exists, as dropped", dialect.KindDropConstraint, obj(dialect.Object{Table: "identities", Constraint: "identities_pk"})},
		}
		for _, n := range no {
			if has(n.k, n.o) {
				t.Errorf("%s: Has(%s, %+v) is true", n.what, n.k, n.o)
			}
		}
		if _, err := c.Has(t.Context(), x.Owner, "frobnicate", dialect.Object{Table: "identities"}); err == nil {
			t.Error("an unknown kind was answered")
		}
	})
}

// pinned returns a connection of db that is discarded, not returned to the
// pool, at the end of the test: the test changes its session.
func pinned(t *testing.T, env *storetest.Env, db *sql.DB) *sql.Conn {
	t.Helper()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(safe(env.DB, err))
	}
	t.Cleanup(func() {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
	})
	return conn
}

func TestCatalog_OwnerSession(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := productOwner(t, env)
		c := catalogOf(env, x)
		switch env.Engine {
		case dialect.Oracle:
			// The runtime user's connection: its USER_* views are its own.
			if _, err := c.Snapshot(t.Context(), env.DB.SQL()); !errors.Is(err, dialect.ErrNotOwnerSession) {
				t.Fatalf("Snapshot: %v, want ErrNotOwnerSession", safe(env.DB, err))
			}
			_, err := c.Has(t.Context(), env.DB.SQL(), dialect.KindDropTable, dialect.Object{Table: "identities"})
			if !errors.Is(err, dialect.ErrNotOwnerSession) {
				t.Fatalf("Has: %v, want ErrNotOwnerSession", safe(env.DB, err))
			}
			// The runtime user with the owner as its CURRENT_SCHEMA: the
			// USER_* views still follow the session user (it owns no table).
			rt := pinned(t, env, env.DB.SQL())
			if _, err := rt.ExecContext(t.Context(), env.DB.Dialect().SessionSetup(x.Name)); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			var n int
			if err := rt.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM user_tables").Scan(&n); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			if n != 0 {
				t.Fatalf("USER_TABLES in the runtime session lists %d tables, want 0 (the session user's)", n)
			}
			if _, err := c.Snapshot(t.Context(), rt); !errors.Is(err, dialect.ErrNotOwnerSession) {
				t.Fatalf("Snapshot with CURRENT_SCHEMA the owner: %v, want ErrNotOwnerSession", safe(env.DB, err))
			}
			// The owner with another CURRENT_SCHEMA: refused too.
			ow := pinned(t, env, x.Owner)
			if _, err := ow.ExecContext(t.Context(), env.DB.Dialect().SessionSetup(env.ExtraOwner(t, 1).Name)); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			if _, err := c.Snapshot(t.Context(), ow); !errors.Is(err, dialect.ErrNotOwnerSession) {
				t.Fatalf("Snapshot as the owner with another CURRENT_SCHEMA: %v, want ErrNotOwnerSession", safe(env.DB, err))
			}
		case dialect.Postgres:
			want, err := c.Snapshot(t.Context(), x.Owner)
			if err != nil {
				t.Fatal(safe(env.DB, err))
			}
			conn := pinned(t, env, x.Owner)
			if _, err := conn.ExecContext(t.Context(), "SET search_path TO public"); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			got, err := c.Snapshot(t.Context(), conn)
			if err != nil {
				t.Fatal(safe(env.DB, err))
			}
			if len(applied(got).Tables) != 28 || !reflect.DeepEqual(got, want) {
				t.Fatalf("snapshot with search_path public:\n got %+v\nwant %+v", got, want)
			}
		}
	})
}

// TestCatalog_CheckWithoutColumns: a check that names no column (empty
// conkey on Postgres) is still found, so a drop of it is never reported
// done while it exists.
func TestCatalog_CheckWithoutColumns(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Postgres {
			t.Skip("Postgres only: Oracle keeps no check without a column")
		}
		x := productOwner(t, env)
		c := catalogOf(env, x)
		if _, err := x.Owner.ExecContext(t.Context(), "ALTER TABLE lock_rows ADD CONSTRAINT lock_rows_true_ck CHECK (true)"); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		t.Cleanup(func() {
			_, _ = x.Owner.ExecContext(context.Background(), "ALTER TABLE lock_rows DROP CONSTRAINT lock_rows_true_ck")
		})
		gone, err := c.Has(t.Context(), x.Owner, dialect.KindDropConstraint, dialect.Object{Table: "lock_rows", Constraint: "lock_rows_true_ck"})
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if gone {
			t.Fatal("Has(drop-constraint) reports an existing column-less check gone")
		}
		ok, err := c.Has(t.Context(), x.Owner, dialect.KindConstraint, dialect.Object{Table: "lock_rows", Constraint: "lock_rows_true_ck", ConstraintKind: dialect.Check})
		if err != nil || !ok {
			t.Fatalf("Has(constraint check()) = %v, %v; want true", ok, safe(env.DB, err))
		}
	})
}

// TestSession_NLSBinary: the session setup pins NLS_SORT and NLS_COMP to
// BINARY, whatever the session had before.
func TestSession_NLSBinary(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("Oracle only: Postgres orders text by the column's collation (\"C\")")
		}
		conn := pinned(t, env, env.DB.SQL())
		if _, err := conn.ExecContext(t.Context(), "ALTER SESSION SET NLS_SORT = GERMAN NLS_COMP = LINGUISTIC"); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if _, err := conn.ExecContext(t.Context(), env.DB.Dialect().SessionSetup(env.OwnerName)); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		rows, err := conn.QueryContext(t.Context(), "SELECT parameter, value FROM nls_session_parameters WHERE parameter IN ('NLS_SORT', 'NLS_COMP') ORDER BY parameter")
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		defer func() { _ = rows.Close() }()
		var got []string
		for rows.Next() {
			var p, v string
			if err := rows.Scan(&p, &v); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			got = append(got, p+"="+v)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if want := []string{"NLS_COMP=BINARY", "NLS_SORT=BINARY"}; !slices.Equal(got, want) {
			t.Fatalf("session NLS %q, want %q", got, want)
		}
	})
}

// TestCatalogParity compares the two engines' applied schemas. A run with both
// engines selected compares them here; a split run (make check-postgres and
// make check-oracle) writes each engine's snapshot, with the run's facts, under
// the run's output directory, and make check-parity compares the files.
func TestCatalogParity(t *testing.T) {
	snaps := map[dialect.Engine]dialect.Snapshot{}
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := productOwner(t, env)
		s, err := catalogOf(env, x).Snapshot(t.Context(), x.Owner)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		snaps[env.Engine] = applied(s)
	})
	pg, okPg := snaps[dialect.Postgres]
	ora, okOra := snaps[dialect.Oracle]
	if okPg && okOra {
		if err := storetest.CompareCatalogs(pg, ora); err != nil {
			t.Fatal(err)
		}
		return
	}
	// One engine: a split run. It writes its snapshot for make check-parity
	// when make named an output directory; run alone, it has nothing to write.
	dir, err := storetest.OutDir()
	if err != nil {
		t.Fatal(err)
	}
	if dir == "" {
		t.Skip("one engine selected and AGENTMESH_TEST_OUT unset: make check-parity compares the halves' snapshots")
	}
	facts := storetest.FactsFromEnv(os.Getenv)
	if err := facts.Valid(); err != nil {
		// Not run through make check-postgres or check-oracle. No snapshot is
		// written, so make check-parity fails on the missing file.
		t.Skipf("no snapshot written: %v", err)
	}
	for e, snap := range snaps {
		if err := storetest.WriteCatalog(dir, e, facts, snap); err != nil {
			t.Fatalf("write the %s snapshot: %v", e, err)
		}
	}
}

func insertIdentity(t *testing.T, env *storetest.Env, x storetest.ExtraOwner, name string) error {
	t.Helper()
	d := env.DB.Dialect()
	ins := "INSERT INTO identities (name, kind, admin, created_at) VALUES (" + //nolint:gosec // fixed text and dialect expressions; values are bound
		d.Placeholder(1) + ", 'agent', " + d.Placeholder(2) + ", " + d.Now() + ")"
	_, err := x.Owner.ExecContext(t.Context(), ins, name, d.Bool(false))
	if err == nil {
		t.Cleanup(func() {
			del := "DELETE FROM identities WHERE name = " + d.Placeholder(1) //nolint:gosec // fixed text and a dialect placeholder; values are bound
			_, _ = x.Owner.ExecContext(context.Background(), del, name)
		})
	}
	return err
}

func TestSchema_ByteOrder(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := productOwner(t, env)
		d := env.DB.Dialect()
		for _, n := range []string{"a", "B0", "b"} {
			if err := insertIdentity(t, env, x, n); err != nil {
				t.Fatal(safe(env.DB, err))
			}
		}
		sel := "SELECT name FROM identities WHERE name IN (" + //nolint:gosec // fixed text and dialect placeholders; values are bound
			d.Placeholder(1) + ", " + d.Placeholder(2) + ", " + d.Placeholder(3) + ") ORDER BY name"
		rows, err := x.Owner.QueryContext(t.Context(), sel, "a", "B0", "b")
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		defer func() { _ = rows.Close() }()
		var got []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			got = append(got, n)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if want := []string{"B0", "a", "b"}; !slices.Equal(got, want) {
			t.Fatalf("ORDER BY name gave %q, want %q", got, want)
		}
	})
}

func TestSchema_ByteBound(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := productOwner(t, env)
		n63 := strings.Repeat("€", 21) // 3 bytes each
		if len(n63) != 63 {
			t.Fatalf("%d bytes", len(n63))
		}
		if err := insertIdentity(t, env, x, n63); err != nil {
			t.Fatalf("63 bytes: %s", safe(env.DB, err))
		}
		err := insertIdentity(t, env, x, n63+"a")
		if err == nil {
			t.Fatal("64 bytes were stored")
		}
		if c := env.DB.Class(err); c != dialect.Constraint {
			t.Fatalf("64 bytes: class %v, want Constraint (%s)", c, safe(env.DB, err))
		}
	})
}

func TestSchema_EveryForeignKeyIndexed(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := productOwner(t, env)
		s, err := catalogOf(env, x).Snapshot(t.Context(), x.Owner)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		fks := 0
		for _, tb := range s.Tables {
			for _, c := range tb.Constraints {
				if c.Kind != dialect.ForeignKey {
					continue
				}
				fks++
				if !slices.ContainsFunc(tb.Indexes, func(ix dialect.IndexInfo) bool {
					return len(ix.Columns) >= len(c.Columns) && slices.Equal(ix.Columns[:len(c.Columns)], c.Columns)
				}) {
					t.Errorf("%s.%s%v: no index leads with its columns", tb.Name, c.Name, c.Columns)
				}
			}
		}
		if fks == 0 {
			t.Fatal("the snapshot has no foreign key")
		}
	})
}

func TestSchema_IDMax(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := productOwner(t, env)
		var q string
		switch env.Engine {
		case dialect.Postgres:
			q = `SELECT table_name, column_name, identity_maximum FROM information_schema.columns
				WHERE table_schema = $1 AND is_identity = 'YES' ORDER BY table_name`
		case dialect.Oracle:
			q = `SELECT LOWER(c.table_name), LOWER(c.column_name), TO_CHAR(s.max_value) FROM user_tab_identity_cols c
				JOIN user_sequences s ON s.sequence_name = c.sequence_name
				ORDER BY c.table_name`
		}
		var args []any
		if env.Engine == dialect.Postgres {
			args = append(args, x.Name)
		}
		rows, err := x.Owner.QueryContext(t.Context(), q, args...)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		defer func() { _ = rows.Close() }()
		var got []string
		for rows.Next() {
			var tb, col, maxv string
			if err := rows.Scan(&tb, &col, &maxv); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			got = append(got, tb+"."+col+"="+maxv)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		var want []string
		for _, tb := range []string{"admin_refs", "bootstrap_bindings", "channels", "credential_keys", "credentials", "enroll_tokens",
			"identities", "idem_receipts", "probe", "probe_parent", "reg_tokens", "scopes", "server_tokens", "sessions", "subscriptions"} {
			want = append(want, tb+".id=9007199254740991")
		}
		slices.Sort(want) // the query's ORDER BY follows each engine's collation
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("identity maxima %q, want %q", got, want)
		}
	})
}

func TestSchema_CountersFillfactor(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Postgres {
			t.Skip("Postgres only: Oracle has no fillfactor")
		}
		x := productOwner(t, env)
		var opts string
		err := x.Owner.QueryRowContext(t.Context(), `SELECT coalesce(array_to_string(c.reloptions, ','), '') FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = 'counters'`, x.Name).Scan(&opts)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if opts != "fillfactor=50" {
			t.Fatalf("counters reloptions %q, want fillfactor=50", opts)
		}
	})
}

func TestSchema_Seed(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := productOwner(t, env)
		rows, err := x.Owner.QueryContext(t.Context(), "SELECT name, value FROM counters ORDER BY name")
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		defer func() { _ = rows.Close() }()
		var got []string
		for rows.Next() {
			var n string
			var v int64
			if err := rows.Scan(&n, &v); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			got = append(got, n+"="+strconv.FormatInt(v, 10))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if want := []string{"commit_order=0", "watch=0"}; !slices.Equal(got, want) {
			t.Fatalf("counters %q, want %q", got, want)
		}
	})
}

// TestSchema_ReservedCoversPostgresKeywords fails loudly when a Postgres
// release adds a key word that is not unreserved and the loader's list lacks it.
func TestSchema_ReservedCoversPostgresKeywords(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Postgres {
			t.Skip("Postgres only: pg_get_keywords")
		}
		rows, err := env.Owner.QueryContext(t.Context(), `SELECT word FROM pg_get_keywords() WHERE catcode <> 'U' ORDER BY word`)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		defer func() { _ = rows.Close() }()
		var n int
		var missing []string
		for rows.Next() {
			var w string
			if err := rows.Scan(&w); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			n++
			if !schema.Reserved(w) {
				missing = append(missing, w)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if n == 0 {
			t.Fatal("pg_get_keywords returned no rows")
		}
		if len(missing) > 0 {
			t.Fatalf("key words missing from schema/reserved.go: %s", strings.Join(missing, " "))
		}
	})
}
