package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/jmoiron/sqlx"

	"github.com/ericfitz/agentmesh/internal/dbtest"
	ab2store "github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/sqlstore"
)

// openStep is a migration step running sqlText, optionally failing after it.
func openStep(version int, sqlText string, fail bool) sqlstore.Migration {
	return sqlstore.Migration{Version: version, Up: func(ctx context.Context, tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, sqlText); err != nil {
			return err
		}
		if fail {
			return errors.New("step failed on purpose")
		}
		return nil
	}}
}

const probeDDL = "CREATE TABLE probe (x INTEGER)"

func otherEngine(e dbtest.Engine) string {
	if e.Name == "sqlite" {
		return "postgres"
	}
	return "sqlite"
}

func TestOpenEmptyCreatesSchema(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		latest := len(migrationsFor(e))
		s, reopen, rawDSN := openStore(t, e, sqlstore.Options{})
		if got := schemaVersion(t, s); got != latest {
			t.Fatalf("SchemaVersion = %d, want %d", got, latest)
		}
		if string(s.Engine()) != e.Name {
			t.Fatalf("Engine = %q, want %q", s.Engine(), e.Name)
		}
		db := rawDB(t, e, rawDSN)
		var app, engine string
		var created int64
		if err := db.QueryRow("SELECT app, engine, created_at FROM schema_meta").Scan(&app, &engine, &created); err != nil {
			t.Fatal(err)
		}
		if app != "agentmesh" || engine != e.Name || created != fixedNow {
			t.Fatalf("schema_meta = %q %q %d", app, engine, created)
		}
		if got := scalar[int](t, db, "SELECT count(*) FROM schema_meta"); got != 1 {
			t.Fatalf("schema_meta rows = %d", got)
		}
		if got := scalar[int](t, db, "SELECT v FROM seq_counter"); got != 0 {
			t.Fatalf("seq_counter.v = %d", got)
		}
		if got := scalar[int](t, db, "SELECT count(*) FROM leases WHERE name = 'maintenance'"); got != 1 {
			t.Fatalf("maintenance lease rows = %d", got)
		}
		if e.Name == "sqlite" {
			if got := scalar[int32](t, db, "PRAGMA application_id"); got != 0x61623200 {
				t.Fatalf("application_id = %#x", got)
			}
			if got := scalar[int](t, db, "PRAGMA user_version"); got != 0 {
				t.Fatalf("user_version = %d, want 0", got)
			}
		}

		// Second run: nothing changes, created_at stays.
		_ = s.Close()
		s2, err := reopen(sqlstore.Options{Now: func() int64 { return 9999 }})
		if err != nil {
			t.Fatalf("second Open: %v", err)
		}
		if got := schemaVersion(t, s2); got != latest {
			t.Fatalf("second SchemaVersion = %d, want %d", got, latest)
		}
		if got := scalar[int64](t, db, "SELECT created_at FROM schema_meta"); got != fixedNow {
			t.Fatalf("created_at after reopen = %d, want %d", got, fixedNow)
		}
	})
}

func TestOpenRefusesNonEmptyWithoutSchemaMeta(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		reopen, rawDSN := isolate(t, e)
		db := rawDB(t, e, rawDSN)
		count := func() int {
			if e.Name == "sqlite" {
				return scalar[int](t, db, "SELECT count(*) FROM sqlite_master")
			}
			return scalar[int](t, db, "SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema()")
		}
		if e.Name == "sqlite" {
			execAll(t, db, "CREATE TABLE channels (name TEXT PRIMARY KEY, kind TEXT)", "PRAGMA user_version = 12")
		} else {
			execAll(t, db, "CREATE TABLE stray (x INTEGER)")
		}
		before := count()

		if _, err := reopen(sqlstore.Options{}); !errors.Is(err, ab2store.ErrNotAgentmesh) {
			t.Fatalf("err = %v, want ErrNotAgentmesh", err)
		}
		if got := count(); got != before {
			t.Fatalf("table count %d -> %d (the refused open changed the database)", before, got)
		}
		if got := tableCount(t, e, db, "schema_meta"); got != 0 {
			t.Fatalf("schema_meta tables = %d, want 0", got)
		}
		if e.Name == "sqlite" {
			if got := scalar[int](t, db, "PRAGMA user_version"); got != 12 {
				t.Fatalf("user_version = %d, want 12", got)
			}
			if got := scalar[int32](t, db, "PRAGMA application_id"); got != 0 {
				t.Fatalf("application_id = %#x, want 0 (file untouched)", got)
			}
		}
	})
}

func TestOpenRefusesWrongApp(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, reopen, rawDSN := openStore(t, e, sqlstore.Options{})
		_ = s.Close()
		db := rawDB(t, e, rawDSN)

		execAll(t, db, "UPDATE schema_meta SET app = 'other'")
		if _, err := reopen(sqlstore.Options{}); !errors.Is(err, ab2store.ErrNotAgentmesh) {
			t.Fatalf("wrong app: err = %v, want ErrNotAgentmesh", err)
		}
		if e.Name == "sqlite" { // Stamp and CheckStamp are no-ops on postgres
			execAll(t, db, "UPDATE schema_meta SET app = 'agentmesh'", "PRAGMA application_id = 0")
			if _, err := reopen(sqlstore.Options{}); !errors.Is(err, ab2store.ErrNotAgentmesh) {
				t.Fatalf("application_id 0: err = %v, want ErrNotAgentmesh", err)
			}
		}
	})
}

func TestOpenRefusesNewerVersion(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, reopen, rawDSN := openStore(t, e, sqlstore.Options{})
		_ = s.Close()
		latest := len(migrationsFor(e))
		execAll(t, rawDB(t, e, rawDSN), fmt.Sprintf("UPDATE schema_meta SET schema_version = %d", latest+1))
		_, err := reopen(sqlstore.Options{})
		if !errors.Is(err, ab2store.ErrUpgradeNeeded) {
			t.Fatalf("err = %v, want ErrUpgradeNeeded", err)
		}
		if !strings.Contains(err.Error(), "upgrade agentmesh") || !strings.Contains(err.Error(), "recreate") {
			t.Fatalf("err %q lacks 'upgrade agentmesh' or 'recreate'", err)
		}
	})
}

// TestOpenRefusesPreReleaseVersion6 opens a database stamped version 6, as the
// pre-release builds left them before the migrations were flattened to
// version 1 (ADR 0004 addendum): refused, naming the version and telling the
// operator to recreate it, and left untouched.
func TestOpenRefusesPreReleaseVersion6(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, reopen, rawDSN := openStore(t, e, sqlstore.Options{})
		_ = s.Close()
		execAll(t, rawDB(t, e, rawDSN), "UPDATE schema_meta SET schema_version = 6")
		_, err := reopen(sqlstore.Options{})
		if !errors.Is(err, ab2store.ErrUpgradeNeeded) {
			t.Fatalf("err = %v, want ErrUpgradeNeeded", err)
		}
		for _, want := range []string{"recreate", "database has version 6", "this binary 1"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("err %q lacks %q", err, want)
			}
		}
		if got := scalar[int](t, rawDB(t, e, rawDSN), "SELECT schema_version FROM schema_meta"); got != 6 {
			t.Fatalf("schema_version = %d after the refusal, want 6 (untouched)", got)
		}
	})
}

func TestOpenMigratesOlderVersion(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, reopen, rawDSN := openStore(t, e, sqlstore.Options{})
		_ = s.Close()
		db := rawDB(t, e, rawDSN)

		latest := len(migrationsFor(e))
		opts := sqlstore.Options{Migrations: append(migrationsFor(e), openStep(latest+1, probeDDL, false))}
		s2, err := reopen(opts)
		if err != nil {
			t.Fatalf("Open with step %d: %v", latest+1, err)
		}
		if got := schemaVersion(t, s2); got != latest+1 {
			t.Fatalf("SchemaVersion = %d, want %d", got, latest+1)
		}
		if got := tableCount(t, e, db, "probe"); got != 1 {
			t.Fatalf("probe tables = %d", got)
		}
		_ = s2.Close()

		// Second run with the same set changes nothing (a re-run of the probe step would fail: probe exists).
		opts.Migrations = append(migrationsFor(e), openStep(latest+1, probeDDL, false))
		s3, err := reopen(opts)
		if err != nil {
			t.Fatalf("third Open: %v", err)
		}
		if got := schemaVersion(t, s3); got != latest+1 {
			t.Fatalf("third open SchemaVersion = %d, want %d", got, latest+1)
		}
	})
}

func TestOpenFailedStepLeavesPreviousVersion(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		t.Run("step_past_latest", func(t *testing.T) {
			latest := len(migrationsFor(e))
			s, reopen, rawDSN := openStore(t, e, sqlstore.Options{})
			_ = s.Close()
			db := rawDB(t, e, rawDSN)

			failing := sqlstore.Options{Migrations: append(migrationsFor(e), openStep(latest+1, probeDDL, true))}
			if _, err := reopen(failing); err == nil {
				t.Fatal("Open with a failing step succeeded")
			}
			if got := scalar[int](t, db, "SELECT schema_version FROM schema_meta"); got != latest {
				t.Fatalf("schema_version = %d, want %d", got, latest)
			}
			if got := tableCount(t, e, db, "probe"); got != 0 {
				t.Fatal("probe survived a rolled back step")
			}
			working := sqlstore.Options{Migrations: append(migrationsFor(e), openStep(latest+1, probeDDL, false))}
			s2, err := reopen(working)
			if err != nil {
				t.Fatalf("retry Open: %v", err)
			}
			if got := schemaVersion(t, s2); got != latest+1 {
				t.Fatalf("after retry SchemaVersion = %d, want %d", got, latest+1)
			}
		})
		t.Run("step1_on_fresh_database", func(t *testing.T) {
			reopen, rawDSN := isolate(t, e)
			db := rawDB(t, e, rawDSN)

			failing := sqlstore.Options{Migrations: []sqlstore.Migration{openStep(1, probeDDL, true)}}
			if _, err := reopen(failing); err == nil {
				t.Fatal("Open with a failing step 1 succeeded")
			}
			if got := scalar[int](t, db, "SELECT schema_version FROM schema_meta"); got != 0 {
				t.Fatalf("schema_version = %d, want 0 (bootstrap committed, step rolled back)", got)
			}
			if e.Name == "sqlite" {
				if got := scalar[int32](t, db, "PRAGMA application_id"); got != 0x61623200 {
					t.Fatalf("application_id = %#x", got)
				}
			}
			if got := tableCount(t, e, db, "probe"); got != 0 {
				t.Fatal("probe survived a rolled back step")
			}
			s, err := reopen(sqlstore.Options{})
			if err != nil {
				t.Fatalf("recovery Open: %v", err)
			}
			if got := schemaVersion(t, s); got != len(migrationsFor(e)) {
				t.Fatalf("SchemaVersion = %d, want %d", got, len(migrationsFor(e)))
			}
			if got := tableCount(t, e, db, "seq_counter"); got != 1 {
				t.Fatal("version 1 tables missing after recovery")
			}
		})
	})
}

func TestOpenRejectsInvalidMeta(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, reopen, rawDSN := openStore(t, e, sqlstore.Options{})
		_ = s.Close()
		db := rawDB(t, e, rawDSN)

		for _, bad := range []string{otherEngine(e), "mysql", ""} {
			execAll(t, db, "UPDATE schema_meta SET engine = '"+bad+"'")
			if _, err := reopen(sqlstore.Options{}); !errors.Is(err, ab2store.ErrSchemaInvalid) {
				t.Fatalf("engine %q: err = %v, want ErrSchemaInvalid", bad, err)
			}
		}
		latest := len(migrationsFor(e))
		execAll(t, db, "UPDATE schema_meta SET engine = '"+e.Name+"', schema_version = -1")
		if _, err := reopen(sqlstore.Options{}); !errors.Is(err, ab2store.ErrSchemaInvalid) {
			t.Fatalf("version -1: err = %v, want ErrSchemaInvalid", err)
		}
		execAll(t, db, fmt.Sprintf("UPDATE schema_meta SET schema_version = %d", latest))
		gap := sqlstore.Options{Migrations: append(migrationsFor(e), openStep(latest+2, "SELECT 1", false))}
		if _, err := reopen(gap); !errors.Is(err, ab2store.ErrSchemaInvalid) {
			t.Fatalf("gap in set: err = %v, want ErrSchemaInvalid", err)
		}
		// The rejected opens changed nothing: the plain set still opens it.
		if _, err := reopen(sqlstore.Options{}); err != nil {
			t.Fatalf("restored meta did not open: %v", err)
		}
	})
}

// TestOpenConcurrentEmpty is the overlap proof: two opens of a never-opened
// database released by one barrier must both succeed and migrate once. It
// must not use openStore (the proof is vacuous on an opened database).
func TestOpenConcurrentEmpty(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		reopen, rawDSN := isolate(t, e)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		start := make(chan struct{})
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[i] = reopen(sqlstore.Options{})
			}()
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("Open %d: %v", i, err)
			}
		}
		db := rawDB(t, e, rawDSN)
		if got := scalar[int](t, db, "SELECT count(*) FROM schema_meta"); got != 1 {
			t.Fatalf("schema_meta rows = %d, want 1", got)
		}
		if got := scalar[int](t, db, "SELECT schema_version FROM schema_meta"); got != len(migrationsFor(e)) {
			t.Fatalf("schema_version = %d, want %d", got, len(migrationsFor(e)))
		}
	})
}

// TestRealStepFailureRollsBack runs the real version 1 step to its end, fails
// before the commit and checks that no table is left and the version is 0,
// then reopens with the real set: the schema exists and each seed row once.
func TestRealStepFailureRollsBack(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		reopen, rawDSN := isolate(t, e)
		db := rawDB(t, e, rawDSN)
		real := migrationsFor(e)[0]
		failing := sqlstore.Migration{Version: 1, Up: func(ctx context.Context, tx *sqlx.Tx) error {
			if err := real.Up(ctx, tx); err != nil {
				return err
			}
			return errors.New("fail after the real step")
		}}
		if _, err := reopen(sqlstore.Options{Migrations: []sqlstore.Migration{failing}}); err == nil {
			t.Fatal("Open with a failing real step succeeded")
		}
		if got := scalar[int](t, db, "SELECT schema_version FROM schema_meta"); got != 0 {
			t.Fatalf("schema_version = %d, want 0", got)
		}
		for _, tbl := range []string{"identities", "channels", "messages", "scopes", "bridges", "seq_counter", "leases", "trust_material"} {
			if got := tableCount(t, e, db, tbl); got != 0 {
				t.Fatalf("table %s left behind after the rolled back step", tbl)
			}
		}
		for i := range 2 {
			s, err := reopen(sqlstore.Options{})
			if err != nil {
				t.Fatalf("reopen %d: %v", i, err)
			}
			_ = s.Close()
			for q, want := range map[string]int{
				"SELECT count(*) FROM seq_counter":                            1,
				"SELECT count(*) FROM leases WHERE name = 'maintenance'":      1,
				"SELECT count(*) FROM identities WHERE name = 'slack-bridge'": 1,
			} {
				if got := scalar[int](t, db, q); got != want {
					t.Fatalf("reopen %d: %s = %d, want %d", i, q, got, want)
				}
			}
		}
	})
}

// TestOpenRefusesVersionOneMissingTables is issue #42: a database an earlier
// pre-release build created reports version 1 but lacks tables of the current
// schema. Open refuses it with ErrUpgradeNeeded naming every missing table,
// changes nothing, and a database with the full schema still opens.
func TestOpenRefusesVersionOneMissingTables(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, reopen, rawDSN := openStore(t, e, sqlstore.Options{})
		_ = s.Close()
		db := rawDB(t, e, rawDSN)

		execAll(t, db, "DROP TABLE trust_material", "DROP TABLE agent_statuses")
		for run := 1; run <= 2; run++ { // a refused open leaves the database as it was
			_, err := reopen(sqlstore.Options{})
			if !errors.Is(err, ab2store.ErrUpgradeNeeded) {
				t.Fatalf("run %d: err = %v, want ErrUpgradeNeeded", run, err)
			}
			for _, want := range []string{"trust_material", "agent_statuses", "recreate"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("run %d: err %q lacks %q", run, err, want)
				}
			}
			if strings.Contains(err.Error(), "channels") {
				t.Fatalf("run %d: err %q names a table that exists", run, err)
			}
		}
		if got := scalar[int](t, db, "SELECT schema_version FROM schema_meta"); got != len(migrationsFor(e)) {
			t.Fatalf("schema_version = %d after refusals", got)
		}
	})
}

// TestOpenRefusesVersionOneMissingColumns is issue #53: a table that exists
// at version 1 but lacks a column of the current schema is refused with
// ErrUpgradeNeeded naming the table and the column, and nothing changes.
func TestOpenRefusesVersionOneMissingColumns(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, reopen, rawDSN := openStore(t, e, sqlstore.Options{})
		_ = s.Close()
		db := rawDB(t, e, rawDSN)

		execAll(t, db, "ALTER TABLE notices DROP COLUMN message", "ALTER TABLE scopes DROP COLUMN last_activity")
		for run := 1; run <= 2; run++ {
			_, err := reopen(sqlstore.Options{})
			if !errors.Is(err, ab2store.ErrUpgradeNeeded) {
				t.Fatalf("run %d: err = %v, want ErrUpgradeNeeded", run, err)
			}
			for _, want := range []string{"notices (columns message)", "scopes (columns last_activity)", "recreate"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("run %d: err %q lacks %q", run, err, want)
				}
			}
			if strings.Contains(err.Error(), "channels") {
				t.Fatalf("run %d: err %q names a table that is intact", run, err)
			}
		}
	})
}

// TestMigrationColumnsMatchCatalog: for every table Migration.Columns lists,
// the column set equals the live catalog's after a fresh open (generated
// columns included), so a parser gap or an extra column in the file fails here.
func TestMigrationColumnsMatchCatalog(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, _, rawDSN := openStore(t, e, sqlstore.Options{})
		_ = s.Close()
		db := rawDB(t, e, rawDSN)
		q := "SELECT name FROM pragma_table_xinfo('%s')"
		if e.Name == "postgres" {
			q = "SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = '%s'"
		}
		tables := 0
		for _, m := range migrationsFor(e) {
			for tbl, cols := range m.Columns {
				tables++
				rows, err := db.Query(fmt.Sprintf(q, tbl))
				if err != nil {
					t.Fatal(err)
				}
				var live []string
				for rows.Next() {
					var c string
					if err := rows.Scan(&c); err != nil {
						t.Fatal(err)
					}
					live = append(live, c)
				}
				_ = rows.Close()
				want := append([]string(nil), cols...)
				sort.Strings(want)
				sort.Strings(live)
				if !reflect.DeepEqual(want, live) {
					t.Errorf("table %s: Columns %v, catalog %v", tbl, want, live)
				}
			}
		}
		if tables != 30 {
			t.Errorf("Columns covers %d tables, want 30", tables)
		}
	})
}

// TestOpenAcceptsExtraColumn: a column the current schema does not define is
// not a refusal (the check is for missing columns only).
func TestOpenAcceptsExtraColumn(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, reopen, rawDSN := openStore(t, e, sqlstore.Options{})
		_ = s.Close()
		execAll(t, rawDB(t, e, rawDSN), "ALTER TABLE notices ADD COLUMN extra TEXT")
		s2, err := reopen(sqlstore.Options{})
		if err != nil {
			t.Fatalf("reopen with an extra column: %v", err)
		}
		_ = s2.Close()
	})
}

// TestMigrationTablesCoverSchemaFile: Migration.Tables, derived from the
// embedded file, lists every CREATE TABLE of it and each exists after a fresh
// open (so the table check in Open cannot refuse a database Open just made).
func TestMigrationTablesCoverSchemaFile(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s, _, rawDSN := openStore(t, e, sqlstore.Options{})
		_ = s.Close()
		db := rawDB(t, e, rawDSN)
		ms := migrationsFor(e)
		total := 0
		for _, m := range ms {
			total += len(m.Tables)
			for _, name := range m.Tables {
				if got := tableCount(t, e, db, name); got != 1 {
					t.Errorf("table %s: count %d, want 1", name, got)
				}
			}
		}
		// 30 CREATE TABLE statements in each engine's 0001_initial.sql, plus
		// SQLite's CREATE VIRTUAL TABLE messages_fts.
		want := 30
		if e.Name == "sqlite" {
			want = 31
		}
		if total != want {
			t.Errorf("Tables lists %d tables, want %d", total, want)
		}
	})
}
