//go:build store

package store_test

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sijms/go-ora/v3/network"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

const sentinel = "SENTINEL-pw-7f3a"

// formSentinel has NewPassword's form, so CreateRun sends it on to the
// server instead of refusing it; make store-test looks for it in artifacts.
const formSentinel = "SENTINELpw7f3aSENTINELpw"

// Two extra owners (startup_store_test.go): the first stays empty, a schema
// that was never applied; the second is for TestStartup_TextIndex.
func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{ExtraOwners: 2}) }

func TestConnector_ResolvesOwnerTables(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		cfg := env.Config
		cfg.MaxOpenConns = 4
		cfg.MaxIdleConns = 4
		cfg.ConnMaxLifetime = time.Millisecond
		db, err := store.Open(t.Context(), cfg)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		defer func() { _ = db.Close() }()
		for i := range 12 {
			var n int64
			if err := db.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM probe").Scan(&n); err != nil {
				t.Fatalf("query %d: %s", i+1, safe(db, err))
			}
			time.Sleep(2 * time.Millisecond)
		}
		if db.SQL().Stats().MaxLifetimeClosed == 0 {
			t.Error("no connection was replaced: the test did not exercise new connections")
		}
	})
}

func TestConnector_CurrentSchema(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		var got, want, q string
		switch env.Engine {
		case dialect.Postgres:
			// Postgres shows an identifier unquoted when it needs no quotes.
			q, want = "SHOW search_path", env.OwnerName
		case dialect.Oracle:
			q, want = "SELECT SYS_CONTEXT('USERENV','CURRENT_SCHEMA') FROM dual", strings.ToUpper(env.OwnerName)
		}
		if err := env.DB.SQL().QueryRowContext(t.Context(), q).Scan(&got); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if got != want {
			t.Errorf("current schema = %q, want %q", got, want)
		}
	})
}

func TestRuntimeUser_NoDDL(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		_, err := env.DB.SQL().ExecContext(t.Context(), "CREATE TABLE t (c int)")
		if err == nil {
			t.Fatal("the runtime user created a table")
		}
		var pe *pgconn.PgError
		var oe *network.OracleError
		privilege := (errors.As(err, &pe) && pe.Code == "42501") || (errors.As(err, &oe) && oe.ErrCode == 1031)
		if !privilege {
			t.Errorf("CREATE TABLE failed, but not for lack of privilege: %s", safe(env.DB, err))
		}
	})
}

func TestPool_Limits(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if got := env.DB.SQL().Stats().MaxOpenConnections; got != env.Config.MaxOpenConns {
			t.Errorf("MaxOpenConnections = %d, want %d", got, env.Config.MaxOpenConns)
		}
		cfg := env.Config
		cfg.MaxOpenConns = 0
		if _, err := store.Open(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "db_max_open_conns") {
			t.Errorf("a zero cap: err = %s, want one naming db_max_open_conns", safe(env.DB, err))
		}
	})
}

func TestTimeRoundTrip(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		name := env.Unique("time")
		ins := "INSERT INTO probe (name, at) VALUES (" + d.Placeholder(1) + ", " + d.Now() + ")"
		if _, err := env.DB.SQL().ExecContext(t.Context(), ins, name); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		var render string
		switch env.Engine {
		case dialect.Postgres:
			render = `to_char(at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS')`
		case dialect.Oracle:
			render = `TO_CHAR(at, 'YYYY-MM-DD"T"HH24:MI:SS.FF3')`
		}
		var at time.Time
		var text string
		q := "SELECT at, " + render + " FROM probe WHERE name = " + d.Placeholder(1)
		if err := env.DB.SQL().QueryRowContext(t.Context(), q, name).Scan(&at, &text); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if at.Location() != time.UTC {
			t.Errorf("at is in %v, want UTC", at.Location())
		}
		if got := at.Format("2006-01-02T15:04:05.000"); got != text {
			t.Errorf("at = %s, the database renders %s", got, text)
		}
		if at.Nanosecond()%int(time.Millisecond) != 0 {
			t.Errorf("at holds a fraction below the millisecond: %v", at)
		}
	})
}

// captureLog sends the default logger to a buffer for the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestNoSecretInOutput(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		log := captureLog(t)
		cfg := env.Config
		cfg.User = env.Unique("amtest_nosuchuser")
		cfg.Password = secret.New(sentinel)
		db, err := store.Open(t.Context(), cfg)
		if err == nil {
			_ = db.Close()
			t.Fatal("Open with a wrong user succeeded")
		}
		for what, text := range map[string]string{"error": err.Error(), "log": log.String()} {
			// Never print the text itself: it might hold the sentinel.
			if strings.Contains(text, sentinel) {
				t.Errorf("the %s holds the password", what)
			}
			if strings.Contains(text, cfg.Connect) {
				t.Errorf("the %s holds the connect string", what)
			}
		}
		if !strings.Contains(err.Error(), "store") {
			t.Error("the error does not name the store")
		}
	})
}

func TestCreateRun_NoSecretOnFailure(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		log := captureLog(t)
		names := storetest.RunNames{
			RunID:   env.RunID,
			Owner:   storetest.RunUser{Name: env.OwnerName, Password: secret.New(formSentinel)},
			Runtime: storetest.RunUser{Name: env.RuntimeUser, Password: secret.New(formSentinel)},
			Role:    env.RuntimeRole,
		}
		err := env.Admin().CreateRun(t.Context(), names)
		if err == nil {
			t.Fatal("CreateRun of names that exist succeeded")
		}
		for what, text := range map[string]string{"error": err.Error(), "log": log.String()} {
			if strings.Contains(text, formSentinel) {
				t.Errorf("the %s holds the password", what)
			}
			// Fragments of the statements themselves, not of the harness's own
			// description of the step ("create role <name>").
			for _, stmt := range []string{`CREATE ROLE "`, `CREATE USER "`, "IDENTIFIED BY", "PASSWORD '", "SCRAM-SHA-256$"} {
				if strings.Contains(text, stmt) {
					t.Errorf("the %s holds the statement (%s)", what, stmt)
				}
			}
		}
	})
}
