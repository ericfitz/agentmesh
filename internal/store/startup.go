package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sijms/go-ora/v2/network"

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
	return fmt.Sprintf("schema version %d, this server needs %d: run agentmesh-server admin schema apply", e.Have, e.Want)
}

// CheckStartup runs the server's start checks on db, in order: the login
// does not own the schema (ErrLoginOwnsSchema), then the stored schema
// version is the one this server needs (*VersionMismatchError). A schema
// that was never applied (no schema_version table the login can see, or no
// row in it) has version 0. Any other error is described.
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
	return nil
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
// there for the login (Postgres 42P01; Oracle ORA-00942, which also answers
// a table the login holds no grant on) or holds no row. The engines diverge
// when the login lacks SELECT on schema_version: Oracle reads version 0
// (ORA-00942 hides a missing grant as absence) and Postgres returns 42501
// described; both fail closed.
func (d *DB) schemaVersion(ctx context.Context) (int, error) {
	var v int
	err := d.db.QueryRowContext(ctx, "SELECT version FROM schema_version WHERE id = 1").Scan(&v)
	switch {
	case err == nil:
		return v, nil
	case errors.Is(err, sql.ErrNoRows), noTable(err):
		return 0, nil
	}
	return 0, d.Describe("store: start check: read the schema version", err)
}

// noTable reports an undefined-table answer: SQLSTATE 42P01 or ORA-00942.
func noTable(err error) bool {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code == "42P01"
	}
	var oe *network.OracleError
	return errors.As(err, &oe) && oe.ErrCode == 942
}
