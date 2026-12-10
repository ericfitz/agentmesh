package storetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/pg"
)

// pgTarget is the Postgres test database, from the postgres key of
// .local/test-db.json and AGENTMESH_TEST_PG_PW.
type pgTarget struct {
	Host     string
	Port     int
	Database string
	User     string
	Password secret.String
}

// connect is the connection string without credentials. The host is checked
// to be a loopback IP literal before any dial, by CheckIdentity.
func (t pgTarget) connect() string {
	return "host='" + t.Host + "' port=" + strconv.Itoa(t.Port) + " dbname='" + t.Database + "' sslmode=disable"
}

// pgAdmin is the Postgres test admin (am_test_admin).
type pgAdmin struct {
	target pgTarget
	p      *pinned
}

func newPgAdmin(t pgTarget, c driver.Connector) *pgAdmin {
	return &pgAdmin{target: t, p: newPinned(c)}
}

func newPgAdminFor(t pgTarget) (*pgAdmin, error) {
	c, err := pg.NewConnector(t.connect(), t.User, t.Password.Reveal(), 10*time.Second, store.Dial)
	if err != nil {
		return nil, err
	}
	bc, err := store.NewBoundedConnector(c, dialect.Postgres)
	if err != nil {
		return nil, err
	}
	return newPgAdmin(t, bc), nil
}

func (a *pgAdmin) close() error { return a.p.close() }

// CheckIdentity proves the session is the test database's: the configured
// host parses as a loopback IP literal (checked before dialing; the server's
// own address proves nothing in a container), and on a new session the first
// statements read current_database(), which must be the configured database,
// and the precondition createrole_self_grant = 'set, inherit'.
func (a *pgAdmin) CheckIdentity(ctx context.Context) error {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	a.p.drop()
	if !isLoopbackIP(a.target.Host) {
		return fmt.Errorf("storetest: postgres host %q in .local/test-db.json is not a loopback IP literal", a.target.Host)
	}
	if err := a.p.fresh(ctx); err != nil {
		return DescribeError("storetest: postgres admin session", err)
	}
	var db, grant string
	const qdb, qgrant = "SELECT current_database()", "SELECT current_setting('createrole_self_grant')"
	if err := a.p.conn.QueryRowContext(ctx, qdb).Scan(&db); err != nil {
		a.p.drop()
		return DescribeError("storetest: postgres identity check", err)
	}
	if db != a.target.Database {
		a.p.drop()
		return fmt.Errorf("storetest: postgres identity check: connected to database %q, want %q", db, a.target.Database)
	}
	if err := a.p.conn.QueryRowContext(ctx, qgrant).Scan(&grant); err != nil {
		a.p.drop()
		return DescribeError("storetest: postgres precondition check", err)
	}
	if grant != "set, inherit" {
		a.p.drop()
		return fmt.Errorf("storetest: createrole_self_grant of %s is %q, want 'set, inherit'; run scripts/dev-db.sh up", a.target.User, grant)
	}
	if err := ctx.Err(); err != nil {
		// The check's session may owe a cancel's answer: never marked checked.
		a.p.drop()
		return fmt.Errorf("storetest: postgres identity check: %w", err)
	}
	a.p.checked = true
	return nil
}

// CreateRun creates the owner (a login role and its schema), each extra owner
// the same way, the runtime role, and the runtime user holding the role, in
// that order. Passwords are checked against NewPassword's form and sent as
// SCRAM verifiers; no error carries one or a statement. On failure the error
// is a *CreateRunError naming only what this call created.
func (a *pgAdmin) CreateRun(ctx context.Context, names RunNames) error {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	if !a.p.checked {
		return ErrNotChecked
	}
	if err := names.validate(true); err != nil {
		return err
	}
	for _, u := range append(names.owners(), names.Runtime) {
		if err := checkPassword(u); err != nil {
			return err
		}
	}
	created := RunNames{RunID: names.RunID, noSchema: map[string]bool{}}
	fail := func(err error) error { return &CreateRunError{Created: created, Err: err} }
	for i, o := range names.owners() {
		if err := a.createLogin(ctx, o); err != nil {
			return fail(err)
		}
		if i == 0 {
			created.Owner.Name = o.Name
		} else {
			created.ExtraOwners = append(created.ExtraOwners, RunUser{Name: o.Name})
		}
		// The schema is recorded only once it exists: one that was there
		// before (a collision) is never this attempt's to drop.
		created.noSchema[o.Name] = true
		if err := a.p.do(ctx, "create schema "+o.Name, `CREATE SCHEMA "`+o.Name+`" AUTHORIZATION "`+o.Name+`"`); err != nil {
			return fail(err)
		}
		delete(created.noSchema, o.Name)
	}
	if err := a.p.do(ctx, "create role "+names.Role, `CREATE ROLE "`+names.Role+`" NOLOGIN`); err != nil {
		return fail(err)
	}
	created.Role = names.Role
	if err := a.createLogin(ctx, names.Runtime); err != nil {
		return fail(err)
	}
	created.Runtime.Name = names.Runtime.Name
	if err := a.p.do(ctx, "grant "+names.Role+" to "+names.Runtime.Name, `GRANT "`+names.Role+`" TO "`+names.Runtime.Name+`"`); err != nil {
		return fail(err)
	}
	return nil
}

func (a *pgAdmin) createLogin(ctx context.Context, u RunUser) error {
	v, err := pg.ScramVerifier(u.Password.Reveal())
	if err != nil {
		return fmt.Errorf("storetest: create role %s: %w", u.Name, err)
	}
	//nolint:gosec // the name matched the run-name pattern; the verifier is base64 and '$', ':' only.
	stmt := `CREATE ROLE "` + u.Name + `" LOGIN PASSWORD '` + v + `'`
	return a.p.do(ctx, "create role "+u.Name, stmt)
}

// membership checks the admin's identity again (its session may have idled
// out) and runs stmt, a role grant or revoke between the run's names.
func (a *pgAdmin) membership(ctx context.Context, op, stmt string) error {
	if err := a.CheckIdentity(ctx); err != nil {
		return err
	}
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	return a.p.do(ctx, op, stmt)
}

// KillSessions terminates every session of user, a run login.
func (a *pgAdmin) KillSessions(ctx context.Context, user string) error {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	return a.kill(ctx, user)
}

func (a *pgAdmin) kill(ctx context.Context, user string) error {
	if !a.p.checked {
		return ErrNotChecked
	}
	if _, _, _, ok := ParseRunName(user); !ok {
		return fmt.Errorf("storetest: kill sessions: %q is not a run name", user)
	}
	// Wait up to 5 s for each backend to exit, so the drops that follow do not
	// race a session that is still going.
	err := a.p.query(ctx, "SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE usename = $1 AND pid <> pg_backend_pid()",
		func(*sql.Rows) error { return nil }, user)
	if err != nil && !errors.Is(err, ErrNotChecked) {
		return DescribeError("storetest: kill sessions of "+user, err)
	}
	return err
}

// DropRun terminates the run's sessions, drops each owner's schema and what it
// owns, then the logins and the role. Empty names are skipped; "already gone"
// (3F000, 42704) counts as done.
func (a *pgAdmin) DropRun(ctx context.Context, names RunNames) (err error) {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	if !a.p.checked {
		return ErrNotChecked
	}
	if err := names.validate(false); err != nil {
		return err
	}
	// Overlapping drops of one run (two resets, each with its own admin)
	// are serialized: concurrent DROP ROLE of one role can fail with XX000
	// ("could not find tuple for role"). The lock is the session's (two-int
	// form: a fixed class and the hash of the run's key, bound, never
	// concatenated); a lost or closed session releases it. Its wait ends
	// when ctx does (pgx cancels the query and the pin is dropped), and the
	// callers bound ctx. A hashtext collision between two runs only
	// serializes their drops, which is harmless. When the release cannot be
	// confirmed the pin is dropped, so closing the session releases the lock;
	// the drops' own error is kept first.
	key := NamePrefix + names.RunID
	if err := a.p.exec(ctx, pgLockStmt, key); err != nil {
		if errors.Is(err, ErrNotChecked) {
			return err
		}
		return DescribeError("storetest: lock run "+names.RunID, err)
	}
	defer func() {
		if a.unlock(ctx, key) != nil {
			// Closing the session releases the lock; the drops' own result
			// (err) stands.
			a.p.drop()
		}
	}()
	// Every owner's schema must be its own login's (or absent) before
	// anything is killed or dropped: a same-named schema of anyone else is
	// never dropped.
	for _, o := range names.owners() {
		if o.Name == "" || names.noSchema[o.Name] {
			continue
		}
		if err := a.checkSchemaOwner(ctx, o.Name); err != nil {
			return err
		}
	}
	for _, u := range append(names.owners(), names.Runtime) {
		if u.Name == "" {
			continue
		}
		if err := a.kill(ctx, u.Name); err != nil {
			return err
		}
	}
	for _, o := range names.owners() {
		if o.Name == "" {
			continue
		}
		if !names.noSchema[o.Name] {
			if err := a.p.dropStep(ctx, "drop schema "+o.Name, `DROP SCHEMA "`+o.Name+`" CASCADE`); err != nil {
				return err
			}
		}
		if err := a.p.dropStep(ctx, "drop owned by "+o.Name, `DROP OWNED BY "`+o.Name+`"`); err != nil {
			return err
		}
	}
	drops := []string{names.Runtime.Name}
	for _, o := range names.owners() {
		drops = append(drops, o.Name)
	}
	drops = append(drops, names.Role)
	for _, r := range drops {
		if r == "" {
			continue
		}
		if err := a.p.dropStep(ctx, "drop role "+r, `DROP ROLE "`+r+`"`); err != nil {
			return err
		}
	}
	return nil
}

// pgLockClass is the advisory lock class of run drops: 0x616d7073, the
// ASCII bytes of "amps" (1634562163), used by both the lock and the unlock.
const pgLockClass = "1634562163"

const (
	pgLockStmt   = "SELECT pg_advisory_lock(" + pgLockClass + ", hashtext($1))"
	pgUnlockStmt = "SELECT pg_advisory_unlock(" + pgLockClass + ", hashtext($1))"
)

// unlock releases the run's lock; an error or a false answer means the
// release was not confirmed. Caller holds mu.
func (a *pgAdmin) unlock(ctx context.Context, key string) error {
	released := false
	err := a.p.query(ctx, pgUnlockStmt, func(r *sql.Rows) error { return r.Scan(&released) }, key)
	switch {
	case err != nil:
		return err
	case !released:
		return errors.New("storetest: the run's advisory lock was not held at release")
	}
	return nil
}

// checkSchemaOwner refuses a schema named name that its login does not own.
// Caller holds mu.
func (a *pgAdmin) checkSchemaOwner(ctx context.Context, name string) error {
	// LEFT JOIN: a schema whose owner row is missing is refused, not
	// treated as absent.
	var owner sql.NullString
	found := false
	err := a.p.query(ctx, "SELECT r.rolname FROM pg_namespace n LEFT JOIN pg_roles r ON r.oid = n.nspowner WHERE n.nspname = $1",
		func(r *sql.Rows) error { found = true; return r.Scan(&owner) }, name)
	switch {
	case errors.Is(err, ErrNotChecked):
		return err
	case err != nil:
		return DescribeError("storetest: read the owner of schema "+name, err)
	case found && !owner.Valid:
		return fmt.Errorf("storetest: schema %s has no owner row; nothing of it was dropped", name)
	case found && owner.String != name:
		return fmt.Errorf("storetest: schema %s is owned by %s, not by the run login %s; nothing of it was dropped", name, owner.String, name)
	}
	return nil
}
