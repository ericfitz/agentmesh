package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/ericfitz/agentmesh/internal/store"
)

const appName = "agentmesh"

// validateMigrations requires versions exactly 1..n in order (Decision 53).
func validateMigrations(ms []Migration) error {
	if len(ms) == 0 {
		return fmt.Errorf("%w: no migrations", store.ErrSchemaInvalid)
	}
	for i, m := range ms {
		if m.Version != i+1 {
			return fmt.Errorf("%w: migration %d has version %d, want %d", store.ErrSchemaInvalid, i, m.Version, i+1)
		}
		if m.Up == nil {
			return fmt.Errorf("%w: migration version %d has no Up", store.ErrSchemaInvalid, m.Version)
		}
	}
	return nil
}

// Open applies the Decision 34 rules to db, migrates it under the Decision 68
// lock and returns the Store. It closes db on error.
func Open(ctx context.Context, db *sqlx.DB, d Dialect, opts Options) (*Store, error) {
	s, err := open(ctx, db, d, opts)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func open(ctx context.Context, db *sqlx.DB, d Dialect, opts Options) (*Store, error) {
	if err := validateMigrations(opts.Migrations); err != nil {
		return nil, err
	}
	latest := len(opts.Migrations)
	now := opts.Now
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	attempts := opts.TxAttempts
	if attempts <= 0 {
		attempts = 1
	}

	empty, err := d.IsEmpty(ctx, db)
	if err != nil {
		return nil, err
	}
	if empty {
		if err := d.Stamp(ctx, db); err != nil {
			return nil, err
		}
		if err := bootstrap(ctx, db, d, now()); err != nil {
			return nil, err
		}
	} else {
		if err := d.CheckStamp(ctx, db); err != nil {
			return nil, err
		}
		ok, err := d.TableExists(ctx, db, "schema_meta")
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("%w: no schema_meta table", store.ErrNotAgentmesh)
		}
	}

	cur, err := readMeta(ctx, db, d, latest)
	if err != nil {
		return nil, err
	}
	if err := checkTables(ctx, db, d, opts.Migrations[:cur]); err != nil {
		return nil, err
	}
	for v := cur; v < latest; v++ {
		if err := runStep(ctx, db, d, v, opts.Migrations[v]); err != nil {
			return nil, fmt.Errorf("migrate schema version %d to %d: %w", v, v+1, err)
		}
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Store{db: db, d: d, attempts: attempts, log: logger, held: map[string]string{}, conns: map[string]*sql.Conn{}}, nil
}

// bootstrap creates schema_meta at version 0 under the migration lock. It
// begins with the engine's default isolation, never Store.Tx (Review Focus 4).
func bootstrap(ctx context.Context, db *sqlx.DB, d Dialect, now int64) error {
	t, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = t.Rollback() }()
	if err := d.LockMigrations(ctx, t); err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_meta (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  app TEXT NOT NULL,
  schema_version BIGINT NOT NULL,
  engine TEXT NOT NULL,
  created_at BIGINT NOT NULL)`); err != nil {
		return err
	}
	q := sqlx.Rebind(d.BindType(), "INSERT INTO schema_meta (id, app, schema_version, engine, created_at) VALUES (1, ?, 0, ?, ?) ON CONFLICT (id) DO NOTHING")
	if _, err := t.ExecContext(ctx, q, appName, string(d.Name()), now); err != nil {
		return err
	}
	return t.Commit()
}

// readMeta applies the row checks of Decision 34 and returns schema_version.
func readMeta(ctx context.Context, db *sqlx.DB, d Dialect, latest int) (int, error) {
	var app, engine string
	var version int64
	err := db.QueryRowxContext(ctx, "SELECT app, schema_version, engine FROM schema_meta WHERE id = 1").Scan(&app, &version, &engine)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: schema_meta has no row", store.ErrNotAgentmesh)
	}
	if err != nil {
		return 0, err
	}
	switch {
	case app != appName:
		return 0, fmt.Errorf("%w: app %q", store.ErrNotAgentmesh, app)
	case engine != string(d.Name()):
		return 0, fmt.Errorf("%w: engine %q, want %q", store.ErrSchemaInvalid, engine, d.Name())
	case version < 0:
		return 0, fmt.Errorf("%w: schema_version %d", store.ErrSchemaInvalid, version)
	case version > int64(latest):
		return 0, fmt.Errorf("%w (database has version %d, this binary %d)", store.ErrUpgradeNeeded, version, latest)
	}
	return int(version), nil
}

// createTableRE finds a table-creating statement at the start of a line and
// captures the table name, which may be quoted ("name", `name`, [name]) and
// schema-qualified (main.name; the qualifier is dropped). The schema files
// use neither form today; the pattern still accepts both so a later file
// cannot make a table vanish from the list silently (the count in
// TestMigrationTablesCoverSchemaFile would also catch that). Not matched: a
// statement that does not begin its line, and a CREATE TEMP TABLE.
var createTableRE = regexp.MustCompile(`(?im)^\s*CREATE\s+(VIRTUAL\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?(?:[\w"` + "`" + `\[\]]+\s*\.\s*)?["` + "`" + `\[]?([A-Za-z_][A-Za-z0-9_]*)["` + "`" + `\]]?`)

// CreatedTables lists the tables a schema file creates, in order, so an
// engine derives Migration.Tables from the embedded file itself.
func CreatedTables(schemaSQL string) []string {
	var names []string
	for _, m := range createTableRE.FindAllStringSubmatch(schemaSQL, -1) {
		names = append(names, m[2])
	}
	return names
}

// CreatedColumns maps each table a schema file creates with CREATE TABLE to
// the names of its columns, so an engine derives Migration.Columns from the
// embedded file (issue #53). A virtual table (SQLite's fts5) has no entry:
// its columns are not the file's column definitions. Table constraints
// (PRIMARY KEY, UNIQUE, FOREIGN KEY, CHECK, CONSTRAINT) are not columns.
func CreatedColumns(schemaSQL string) map[string][]string {
	out := map[string][]string{}
	for _, loc := range createTableRE.FindAllStringSubmatchIndex(schemaSQL, -1) {
		if loc[2] >= 0 { // VIRTUAL
			continue
		}
		name := schemaSQL[loc[4]:loc[5]]
		rest := schemaSQL[loc[1]:]
		open := strings.IndexByte(rest, '(')
		if open < 0 {
			continue
		}
		var cols []string
		for _, item := range splitTopLevel(rest[open+1:]) {
			if c := columnName(item); c != "" {
				cols = append(cols, c)
			}
		}
		out[name] = cols
	}
	return out
}

// splitTopLevel returns the comma-separated items of a table body that
// starts just after its opening parenthesis and ends at the matching one,
// skipping -- comments and single-quoted strings.
func splitTopLevel(body string) []string {
	var items []string
	depth, start := 0, 0
	for i := 0; i < len(body); i++ {
		switch c := body[i]; {
		case c == '-' && i+1 < len(body) && body[i+1] == '-':
			for i < len(body) && body[i] != '\n' {
				i++
			}
		case c == '\'':
			for i++; i < len(body); i++ {
				if body[i] == '\'' {
					if i+1 < len(body) && body[i+1] == '\'' {
						i++
						continue
					}
					break
				}
			}
		case c == '(':
			depth++
		case c == ')':
			if depth == 0 {
				return append(items, body[start:i])
			}
			depth--
		case c == ',' && depth == 0:
			items = append(items, body[start:i])
			start = i + 1
		}
	}
	return append(items, body[start:])
}

var constraintStartRE = regexp.MustCompile(`(?i)^(PRIMARY|UNIQUE|FOREIGN|CHECK|CONSTRAINT)\b`)

// columnName returns the column a definition item declares ("" for a table
// constraint or an empty item), after dropping leading -- comments.
func columnName(item string) string {
	var lines []string
	for _, l := range strings.Split(item, "\n") {
		if i := strings.Index(l, "--"); i >= 0 {
			l = l[:i]
		}
		lines = append(lines, l)
	}
	t := strings.TrimSpace(strings.Join(lines, " "))
	if t == "" || constraintStartRE.MatchString(t) {
		return ""
	}
	end := strings.IndexAny(t, " \t\r\n")
	if end < 0 {
		end = len(t)
	}
	return strings.Trim(t[:end], "\"`[]")
}

// checkTables refuses a database whose recorded version includes steps whose
// tables or columns are not all present: an earlier pre-release build created
// it, and before the first release such a database is recreated, never
// converted (issues #42 and #53; ADR 0004 addendum). One catalog query.
func checkTables(ctx context.Context, db *sqlx.DB, d Dialect, applied []Migration) error {
	var want []string
	cols := map[string][]string{}
	for _, m := range applied {
		want = append(want, m.Tables...)
		for t, c := range m.Columns {
			cols[t] = append(cols[t], c...)
		}
	}
	if len(want) == 0 {
		return nil
	}
	have, err := d.Columns(ctx, db)
	if err != nil {
		return err
	}
	var missing []string
	for _, n := range want {
		got, ok := have[n]
		if !ok {
			missing = append(missing, n)
			continue
		}
		present := make(map[string]bool, len(got))
		for _, c := range got {
			present[c] = true
		}
		var lacks []string
		for _, c := range cols[n] {
			if !present[c] {
				lacks = append(lacks, c)
			}
		}
		if len(lacks) > 0 {
			missing = append(missing, n+" (columns "+strings.Join(lacks, ", ")+")")
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w (database is at version %d but lacks tables or columns of the current schema: %s)", store.ErrUpgradeNeeded, len(applied), strings.Join(missing, ", "))
	}
	return nil
}

// runStep moves schema_version from v to v+1 in one transaction: lock,
// re-read the version, skip if another process got there first, run, stamp,
// commit (v1 internal/bus/migrate.go runMigration, re-keyed to schema_meta).
func runStep(ctx context.Context, db *sqlx.DB, d Dialect, v int, m Migration) error {
	t, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = t.Rollback() }()
	if err := d.LockMigrations(ctx, t); err != nil {
		return err
	}
	var cur int
	if err := t.GetContext(ctx, &cur, "SELECT schema_version FROM schema_meta WHERE id = 1"); err != nil {
		return err
	}
	if cur != v {
		return nil // another process got here first
	}
	if m.Version != v+1 {
		return fmt.Errorf("%w: no migration to version %d", store.ErrSchemaInvalid, v+1)
	}
	if err := m.Up(ctx, t); err != nil {
		return err
	}
	if _, err := t.ExecContext(ctx, sqlx.Rebind(d.BindType(), "UPDATE schema_meta SET schema_version = ? WHERE id = 1"), v+1); err != nil {
		return err
	}
	return t.Commit()
}

// SchemaVersion reads schema_meta.schema_version.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	if err := s.db.GetContext(ctx, &v, "SELECT schema_version FROM schema_meta WHERE id = 1"); err != nil {
		return 0, err
	}
	return v, nil
}
