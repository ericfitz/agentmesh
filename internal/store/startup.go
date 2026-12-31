package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/schema"
)

// ErrLoginOwnsSchema is a server login that owns the schema it serves (on
// Postgres, also a member of the owner's role, with or without INHERIT: it
// can SET ROLE to the owner). The server runs only as the runtime user.
var ErrLoginOwnsSchema = errors.New("store: the login owns the schema (or is a member of its owner role); " +
	"the server must log in as the runtime user")

// VersionMismatchError is a stored schema version other than the one this
// server needs. Have is 0 when the schema was never applied.
type VersionMismatchError struct {
	Have, Want int
}

func (e *VersionMismatchError) Error() string {
	step := "run agentmesh-server admin schema apply"
	if e.Have > e.Want {
		// apply cannot downgrade. shortcut: the second half is for databases
		// of the old, numbered schema files; drop it at the first release.
		step = "upgrade the server, or, if the database was created before the first release, drop and recreate it"
	}
	return fmt.Sprintf("schema version %d, this server needs %d: %s", e.Have, e.Want, step)
}

// CheckStartup runs the server's start checks on db, in order: the login
// does not own the schema (ErrLoginOwnsSchema), then the stored schema
// version is the one this server needs (*VersionMismatchError), then, on
// Oracle, the text index has its settings (checkTextIndex). A schema that
// was never applied (no schema_version table the login can see, or no row in
// it) has version 0. Any other error is described.
func CheckStartup(ctx context.Context, db *DB) error {
	owns, err := db.ownsSchema(ctx)
	if err != nil {
		return err
	}
	if owns {
		return ErrLoginOwnsSchema
	}
	have, err := db.schemaVersion(ctx)
	if err != nil {
		return err
	}
	if want := schema.Version(); have != want {
		return &VersionMismatchError{Have: have, Want: want}
	}
	if db.d.Engine() == dialect.Oracle {
		return db.checkTextIndex(ctx)
	}
	return nil
}

// checkTextIndex refuses an Oracle text index that is missing, unusable or
// without the lexer, wordlist and TRANSACTIONAL of the schema file: the
// applier does not look at a built index again, so one rebuilt by hand is
// caught only here. parameters is matched by whole words (NONTRANSACTIONAL
// is not TRANSACTIONAL).
func (d *DB) checkTextIndex(ctx context.Context) error {
	var status, opStatus, params sql.NullString
	err := d.db.QueryRowContext(ctx, "SELECT status, domidx_opstatus, parameters FROM all_indexes"+
		" WHERE owner = :1 AND index_name = 'SITEM_WORDS_IX'", strings.ToUpper(d.owner)).Scan(&status, &opStatus, &params)
	var wrong []string
	switch {
	case errors.Is(err, sql.ErrNoRows):
		wrong = []string{"is missing"}
	case err != nil:
		return d.Describe("store: start check: the text index", err)
	case status.String != "VALID" || opStatus.String != "VALID":
		wrong = []string{"is not VALID"}
	default:
		words := " " + strings.ToUpper(strings.Join(strings.Fields(params.String), " ")) + " "
		for _, s := range []string{"LEXER agentmesh_lexer", "WORDLIST agentmesh_words", "TRANSACTIONAL"} {
			if !strings.Contains(words, " "+strings.ToUpper(s)+" ") {
				wrong = append(wrong, "lacks "+s)
			}
		}
	}
	if wrong == nil {
		return nil
	}
	return fmt.Errorf("store: start check: the text index sitem_words_ix %s: stop the servers, run "+
		"agentmesh-server admin schema apply (it resets the index's preferences), then, as the schema owner, "+
		"DROP INDEX sitem_words_ix and create it with the full CREATE INDEX statement of "+
		"internal/store/schema/oracle/0001_foundation.sql", strings.Join(wrong, ", "))
}

// ownsSchema reports whether the session's login owns db's schema. Postgres:
// pg_has_role(..., 'MEMBER'), since 'USAGE' answers false for a NOINHERIT
// member that can still SET ROLE to the owner, asked of both session_user
// and current_user, so that a login-time SET ROLE cannot hide a login that
// is a member of the owner role. A superuser is a member of every role, so
// it is refused too. Oracle: the session user against the owner in upper
// case.
func (d *DB) ownsSchema(ctx context.Context) (bool, error) {
	switch d.d.Engine() {
	case dialect.Postgres:
		var owns bool
		err := d.db.QueryRowContext(ctx,
			"SELECT pg_has_role(session_user, n.nspowner, 'MEMBER') OR pg_has_role(current_user, n.nspowner, 'MEMBER')"+
				" FROM pg_namespace n WHERE n.nspname = $1", d.owner).Scan(&owns)
		if errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("store: start check: the schema %q does not exist", d.owner)
		}
		if err != nil {
			return false, d.Describe("store: start check: schema ownership", err)
		}
		return owns, nil
	case dialect.Oracle:
		var user string
		if err := d.db.QueryRowContext(ctx, "SELECT SYS_CONTEXT('USERENV', 'SESSION_USER') FROM dual").Scan(&user); err != nil {
			return false, d.Describe("store: start check: schema ownership", err)
		}
		return user == strings.ToUpper(d.owner), nil
	}
	return false, fmt.Errorf("store: start check: unknown engine %q", d.d.Engine())
}

// schemaVersion reads the stored schema version: 0 when the table is not
// there for the login (dialect.Dialect.NoTable) or holds no row. The engines diverge
// when the login lacks SELECT on schema_version: Oracle reads version 0
// (ORA-00942 hides a missing grant as absence) and Postgres returns 42501
// described; both fail closed.
func (d *DB) schemaVersion(ctx context.Context) (int, error) {
	var v int
	err := d.db.QueryRowContext(ctx, "SELECT version FROM schema_version WHERE id = 1").Scan(&v)
	switch {
	case err == nil:
		return v, nil
	case errors.Is(err, sql.ErrNoRows), d.d.NoTable(err):
		return 0, nil
	}
	return 0, d.Describe("store: start check: read the schema version", err)
}
