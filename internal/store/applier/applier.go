// Package applier applies the schema files (package schema) as the schema
// owner: on one pinned session, under a committed and fenced lease, with
// progress recorded per statement and a catalog-checked resume (design, "The
// applier"; ADR 0003).
package applier

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sijms/go-ora/v3/network"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/schema"
)

// The defaults of a zero Lease and a zero LockWait.
const (
	DefaultLease    = 10 * time.Minute
	DefaultLockWait = 30 * time.Second
)

// MinLease is the shortest lease; LeaseMargin is how much longer than the
// lock wait a lease must be: a statement may wait LockWait and then some
// (Oracle's ORA-00054 came about 10 s after a 2 s DDL_LOCK_TIMEOUT on the
// test ADB; ADR 0003), and the lease must outlast it.
const (
	MinLease    = time.Second
	LeaseMargin = 15 * time.Second
)

// Options configure one Apply.
type Options struct {
	// Owner is the schema owner, whose pool Apply is given.
	Owner string
	// RuntimeRole is the role the grants name (${RUNTIME_ROLE}).
	RuntimeRole string
	// Holder is this run's lease holder name (NewHolder), required.
	Holder string
	// TakeOver, when set, takes over the expired lease of this holder
	// instead of taking a free lease.
	TakeOver string
	// Lease is the lease's length (zero: DefaultLease); LockWait bounds
	// every lock wait (zero: DefaultLockWait). A negative one is refused.
	Lease, LockWait time.Duration
	// Files are the schema files, in version order from 1.
	Files []schema.File
	// Log receives one line per statement (file, index, kind); nil discards.
	Log *slog.Logger

	hook      hookFunc // tests only (export_test.go)
	rolesView string   // tests only: read in place of DBA_ROLES

	failPinnedRelease bool          // tests only: the release on the pinned session fails
	failTakeCommit    bool          // tests only: the take commits and reports its commit unknown
	releaseTimeout    time.Duration // tests only: overrides releaseTimeout when > 0
	releaseLockWait   time.Duration // tests only: overrides releaseLockWait when > 0
}

// Result is what one Apply did: the schema version before and after, and the
// number of file statements it counted as done. Started says that it came to
// a file statement, so a failure may have left the schema partly applied.
type Result struct {
	FromVersion, ToVersion, Statements int
	Started                            bool
}

// CatalogMismatchError is a resumed statement that answered "already
// exists" (or, for a drop, "not found") while the catalog does not hold its
// object as its header describes. Progress is unchanged.
type CatalogMismatchError struct {
	File      string
	Statement int
}

func (e *CatalogMismatchError) Error() string {
	return fmt.Sprintf("applier: %s statement %d: the object is in the catalog but differs from the statement's header; "+
		"compare it with the file and fix it by hand, then run again", e.File, e.Statement)
}

// ChangedFileError is a file whose checksum differs from the one recorded
// when it was applied. No statement ran. Until the first release the one
// initial file is edited in place (ADR 0003), so this is also what a database
// made from an earlier form of it answers.
type ChangedFileError struct {
	File string
}

func (e *ChangedFileError) Error() string {
	return fmt.Sprintf("applier: %s changed after it was applied (its checksum differs from the recorded one); "+
		"until the first release, drop the database's schema and apply again (ADR 0003)", e.File)
}

// UnverifiedCheckError is a resumed check constraint that answered "already
// exists": its predicate cannot be compared, so it is never counted as done.
// Progress is unchanged.
type UnverifiedCheckError struct {
	File       string
	Statement  int
	Constraint string
}

func (e *UnverifiedCheckError) Error() string {
	return fmt.Sprintf("applier: %s statement %d: the check constraint %s already exists and its predicate cannot be verified; "+
		"compare it with the file, drop it, and run again (with --take-over when the lease is held)",
		e.File, e.Statement, e.Constraint)
}

// hookPoint is where a test hook runs.
type hookPoint int

const (
	hookBefore    hookPoint = iota // before a file statement runs, after the renewal
	hookAfterExec                  // after it ran, before its progress is recorded (in its transaction, if any)
	hookTolerated                  // when a resumed statement's tolerated answer is counted as done
)

// hookFunc is a test hook: q is the session or transaction the statement
// runs in. errDie ends the run as a killed process would (no release).
type hookFunc func(ctx context.Context, p hookPoint, q dialect.Execer, file string, index int) error

// errDie, returned by a test hook, ends the run without its release.
var errDie = errors.New("applier: the run died (test hook)")

// run is one Apply's state.
type run struct {
	o    Options
	d    dialect.Dialect
	c    dialect.Catalog
	conn *sql.Conn
	log  *slog.Logger

	releasing  bool          // the release is running (lockLeaseIn's wait)
	relTimeout time.Duration // release context bound (default releaseTimeout)
	lk, relLk  lockSQL       // the lease row's lock: LockWait; min(LockWait, releaseLockWait) for the release
}

// Apply applies o.Files to the owner's schema through db, the owner's pool,
// on one session pinned for the whole run. It creates its own tables, takes
// the lease (or takes over o.TakeOver's expired lease), grants the runtime
// role SELECT on schema_version, runs each statement not yet recorded as
// done, and releases the lease (conditionally: only while it names this
// run). The release runs after a take that succeeded, on every return but a
// run that died, and after a take whose commit is in doubt; never after a
// definitive refusal of the take (*LeaseHeldError, ErrTakeOverRefused) or an
// error before it (ADR 0003, "Release paths").
func Apply(ctx context.Context, db *sql.DB, d dialect.Dialect, c dialect.Catalog, o Options) (Result, error) {
	r := &run{d: d, c: c}
	if err := r.configure(o); err != nil {
		return Result{}, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return Result{}, r.describe("pin a session", err)
	}
	r.conn = conn
	// The session keeps the run's lock timeout: it never goes back to the pool.
	defer func() { discard(r.conn) }()
	if err := r.prepare(ctx); err != nil {
		return Result{}, err
	}
	var res Result
	err = r.take(ctx)
	// Release only what this run took, or a take whose commit outcome is
	// unknown: after a definitive refusal the holder name may be another
	// run's with the same options (ADR 0003, release paths).
	if err != nil && !errors.Is(err, store.ErrCommitUnknown) {
		return res, err
	}
	if err == nil {
		res, err = r.apply(ctx)
	}
	if errors.Is(err, errDie) {
		return res, err
	}
	// The release is conditional on holder = this run, so it is safe after
	// ErrLeaseLost: it frees only this run's own lease, also one that expired
	// during a long statement.
	if !errors.Is(err, errDeadline) {
		// After errDeadline the pinned session was interrupted and may still
		// hold an open transaction (a seed's): its release's commit must never
		// commit it, so the release goes to a fresh session.
		var rerr error
		if r.o.failPinnedRelease {
			rerr = errors.New("applier: the pinned release failed (test seam)")
		} else {
			// A context of its own: the caller's cancellation and deadline
			// never cut the release short.
			pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.relTimeout)
			rerr = r.release(pctx)
			cancel()
		}
		if rerr == nil {
			return res, err
		}
		if r.d.Classify(rerr) == dialect.LockTimeout {
			// The row is held by another session; a fresh session would wait as long.
			return res, errors.Join(err, rerr)
		}
	}
	// Release on a fresh session, closing the pinned one first to free its
	// pool slot. Acquiring it, checking it and releasing share one bounded
	// context, independent of the caller's cancellation.
	discard(r.conn)
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.relTimeout)
	defer cancel()
	fresh, cerr := db.Conn(rctx)
	if cerr != nil {
		return res, errors.Join(err, r.describe("release the schema lease", cerr))
	}
	r.conn = fresh
	if terr := r.checkTarget(rctx); terr != nil {
		return res, errors.Join(err, terr)
	}
	if rerr := r.release(rctx); rerr != nil {
		return res, errors.Join(err, rerr)
	}
	return res, err
}

// configure validates o, with no SQL, and fills in its defaults.
func (r *run) configure(o Options) error {
	switch {
	case !store.ValidOwner(o.Owner):
		return errors.New("applier: the owner must match ^[a-z][a-z0-9_]{0,29}$")
	case !holderPattern.MatchString(o.Holder):
		return fmt.Errorf("applier: the lease holder must match %s", holderPattern)
	case o.TakeOver != "" && !holderPattern.MatchString(o.TakeOver):
		return fmt.Errorf("applier: the take-over holder must match %s", holderPattern)
	case o.Lease < 0:
		return errors.New("applier: the lease must not be negative")
	case o.LockWait < 0:
		return errors.New("applier: the lock wait must not be negative")
	case len(o.Files) == 0:
		return errors.New("applier: no schema files")
	}
	if _, err := schema.Substitute(schema.RoleToken, o.RuntimeRole); err != nil {
		return fmt.Errorf("applier: the runtime role: %w", err)
	}
	if builtinRole(r.d.Engine(), o.RuntimeRole) {
		return fmt.Errorf("applier: the runtime role %q is a built-in role of the engine", o.RuntimeRole)
	}
	for i, f := range o.Files {
		if f.Version != i+1 {
			return fmt.Errorf("applier: %s has version %d, want %d (files in order from 1)", f.Name, f.Version, i+1)
		}
	}
	if o.Lease == 0 {
		o.Lease = DefaultLease
	}
	if o.LockWait == 0 {
		o.LockWait = DefaultLockWait
	}
	switch {
	case o.TakeOver == o.Holder:
		return errors.New("applier: the take-over holder is this run's own holder")
	case o.Lease < MinLease:
		return fmt.Errorf("applier: the lease must be at least %s", MinLease)
	case o.LockWait+LeaseMargin >= o.Lease:
		return fmt.Errorf("applier: the lease (%s) must be longer than the lock wait plus %s (%s)",
			o.Lease, LeaseMargin, o.LockWait+LeaseMargin)
	}
	var err error
	if r.lk, err = forUpdate(r.d, o.LockWait); err != nil {
		return fmt.Errorf("applier: the lock wait: %w", err)
	}
	relTimeout := releaseTimeout
	if o.releaseTimeout > 0 {
		relTimeout = o.releaseTimeout
	}
	relLockWait := releaseLockWait
	if o.releaseLockWait > 0 {
		relLockWait = o.releaseLockWait
	}
	r.relTimeout = relTimeout
	if r.relLk, err = forUpdate(r.d, min(o.LockWait, relLockWait)); err != nil {
		return fmt.Errorf("applier: the lock wait: %w", err)
	}
	r.log = o.Log
	if r.log == nil {
		r.log = slog.New(slog.DiscardHandler)
	}
	r.o = o
	return nil
}

// prepare sets the session's lock timeout, checks the runtime role in the
// catalog and, on Oracle, the owner's CTXAPP, and creates the applier's own
// tables.
func (r *run) prepare(ctx context.Context) error {
	var set string
	switch r.d.Engine() {
	case dialect.Postgres:
		ms := (r.o.LockWait + time.Millisecond - 1) / time.Millisecond
		set = "SET lock_timeout = '" + strconv.FormatInt(int64(ms), 10) + "ms'"
	case dialect.Oracle:
		s := (r.o.LockWait + time.Second - 1) / time.Second
		set = "ALTER SESSION SET DDL_LOCK_TIMEOUT = " + strconv.FormatInt(int64(s), 10)
	default:
		return fmt.Errorf("applier: unknown engine %q", r.d.Engine())
	}
	if err := r.checkTarget(ctx); err != nil {
		return err
	}
	if _, err := r.conn.ExecContext(ctx, set); err != nil {
		return r.describe("set the session lock timeout", err)
	}
	if err := r.checkRole(ctx); err != nil {
		return err
	}
	if r.d.Engine() == dialect.Oracle {
		if err := r.checkTextRole(ctx); err != nil {
			return err
		}
	}
	return r.createOwn(ctx)
}

// checkTarget refuses a session that is not the owner's: on Oracle its
// SESSION_USER and CURRENT_SCHEMA must be the owner; on Postgres its
// current_schema() must be the owner and both session_user and current_user
// must own that schema.
func (r *run) checkTarget(ctx context.Context) error {
	want := r.o.Owner
	var user, curUser, sch string
	var ownerOK bool
	var err error
	switch r.d.Engine() {
	case dialect.Oracle:
		want = strings.ToUpper(want)
		err = r.conn.QueryRowContext(ctx,
			"SELECT SYS_CONTEXT('USERENV', 'SESSION_USER'), SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') FROM dual").Scan(&user, &sch)
		curUser = user
		ownerOK = user == want
	case dialect.Postgres:
		var cs, schemaOwner sql.NullString
		err = r.conn.QueryRowContext(ctx,
			"SELECT session_user, current_user, current_schema(), (SELECT pg_catalog.pg_get_userbyid(n.nspowner) FROM pg_catalog.pg_namespace n WHERE n.nspname = $1)",
			want).Scan(&user, &curUser, &cs, &schemaOwner)
		sch = cs.String
		ownerOK = schemaOwner.Valid && user == schemaOwner.String && curUser == schemaOwner.String
	default:
		return fmt.Errorf("applier: unknown engine %q", r.d.Engine())
	}
	if err != nil {
		return r.describe("check the session's owner", err)
	}
	if !ownerOK || sch != want {
		if curUser != "" && curUser != user {
			return fmt.Errorf("applier: the session is not the owner %s's (user %q, current_user %q, schema %q)", r.o.Owner, user, curUser, sch)
		}
		return fmt.Errorf("applier: the session is not the owner %s's (user %q, schema %q)", r.o.Owner, user, sch)
	}
	return nil
}

// checkRole refuses a runtime role that can log in, that the catalog says
// does not exist, or that is built in. A role that can log in is a user:
// direct grants would reach a login. Oracle's DBA_ROLES may be unreadable to
// the owner: then the fixed list (configure) is the built-in check, ALL_USERS
// (readable by every user) still refuses a login, and the first grant names
// a role that does not exist.
func (r *run) checkRole(ctx context.Context) error {
	role := r.o.RuntimeRole
	login := fmt.Errorf("applier: the runtime role %q can log in (a user, not a role)", role)
	switch r.d.Engine() {
	case dialect.Postgres:
		var canLogin bool
		err := r.conn.QueryRowContext(ctx, "SELECT rolcanlogin FROM pg_roles WHERE rolname = $1", role).Scan(&canLogin)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("applier: the runtime role %q does not exist", role)
		case err != nil:
			return r.describe("look up the runtime role", err)
		case canLogin:
			return login
		}
	case dialect.Oracle:
		var users int
		if err := r.conn.QueryRowContext(ctx, "SELECT count(*) FROM all_users WHERE username = :1", strings.ToUpper(role)).Scan(&users); err != nil {
			return r.describe("look up the runtime role", err)
		}
		if users > 0 {
			return login
		}
		var maintained string
		view := "dba_roles"
		if r.o.rolesView != "" {
			view = r.o.rolesView
		}
		err := r.conn.QueryRowContext(ctx, "SELECT oracle_maintained FROM "+view+" WHERE role = :1", strings.ToUpper(role)).Scan(&maintained)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("applier: the runtime role %q does not exist", role)
		case err != nil && r.d.Classify(err) == dialect.Privilege:
			r.log.Warn("applier: DBA_ROLES is not readable; the runtime role is checked against the fixed list only")
		case err != nil:
			return r.describe("look up the runtime role", err)
		case maintained == "Y":
			return fmt.Errorf("applier: the runtime role %q is a built-in role of the engine", role)
		}
	}
	return nil
}

// checkTextRole refuses an Oracle owner whose session holds no CTXAPP,
// without which the text index's preferences cannot be made.
func (r *run) checkTextRole(ctx context.Context) error {
	var n int
	if err := r.conn.QueryRowContext(ctx, "SELECT count(*) FROM session_roles WHERE role = 'CTXAPP'").Scan(&n); err != nil {
		return r.describe("look up the owner's roles", err)
	}
	if n == 0 {
		return fmt.Errorf("applier: the schema owner %s does not hold the role CTXAPP, or holds it without it being enabled; "+
			"as a database administrator run: GRANT CTXAPP TO %s; if it is granted already, make it a default role of the owner",
			r.o.Owner, r.o.Owner)
	}
	return nil
}

// textPreferences makes the text index's wordlist and lexer preferences, if
// the owner lacks them, and sets their attributes. The wordlist's limit on the
// words a prefix may expand to is lifted, so a prefix is never refused for what
// other rows hold. The lexer keeps tokenizing independent of the database's
// language: the prepared words (package words) are lower-case ASCII letters and
// digits between spaces, which BASIC_LEXER splits at the spaces, and folds case
// the same way in the index and in a query. An Oracle text index takes the
// preferences when it is built, so this comes before the first file.
func (r *run) textPreferences(ctx context.Context) error {
	const op = "make the text index's preferences"
	if err := r.renew(ctx); err != nil {
		return err
	}
	for _, p := range []struct{ name, object, attribute, value string }{
		{"agentmesh_words", "BASIC_WORDLIST", "WILDCARD_MAXTERMS", "0"},
		{"agentmesh_lexer", "BASIC_LEXER", "MIXED_CASE", "NO"},
	} {
		var n int
		if err := r.conn.QueryRowContext(ctx, "SELECT count(*) FROM ctx_user_preferences WHERE pre_name = '"+strings.ToUpper(p.name)+"'").Scan(&n); err != nil {
			return r.describe(op, err)
		}
		stmts := []string{"BEGIN CTX_DDL.SET_ATTRIBUTE('" + p.name + "', '" + p.attribute + "', '" + p.value + "'); END;"}
		if n == 0 {
			stmts = append([]string{"BEGIN CTX_DDL.CREATE_PREFERENCE('" + p.name + "', '" + p.object + "'); END;"}, stmts...)
		}
		for _, s := range stmts {
			if _, err := r.conn.ExecContext(ctx, s); err != nil {
				return r.describe(op, err)
			}
		}
	}
	return nil
}

// apply reads the state under the lease, runs the grant phase and then
// every statement not yet done.
func (r *run) apply(ctx context.Context) (Result, error) {
	from, recs, err := r.readState(ctx)
	if err != nil {
		return Result{}, err
	}
	res := Result{FromVersion: from, ToVersion: from}
	if err := checkState(r.o.Files, from, recs); err != nil {
		return res, err
	}
	if err := r.grants(ctx); err != nil {
		return res, err
	}
	if r.d.Engine() == dialect.Oracle {
		if err := r.textPreferences(ctx); err != nil {
			return res, err
		}
	}
	first := true // the next statement is the first this run executes
	for i := range r.o.Files {
		f := &r.o.Files[i]
		p, ok := recs[f.Version]
		if ok && p.completed {
			continue
		}
		// Only the first statement this run executes may have been applied
		// by a run that died, and only if that run had begun its file.
		resumeAt := 0
		if first && ok {
			resumeAt = p.done + 1
		}
		if !ok {
			if err := r.recordAlone(ctx, f, 0); err != nil {
				return res, err
			}
		}
		for j := p.done; j < len(f.Statements); j++ {
			s := &f.Statements[j]
			res.Started = true
			if err := r.statement(ctx, f, s, s.Index == resumeAt); err != nil {
				return res, err
			}
			first = false
			res.Statements++
			if s.Index == len(f.Statements) {
				res.ToVersion = f.Version
			}
		}
	}
	return res, nil
}

// grants is the grant phase, run on every apply: SELECT on schema_version
// and, on Postgres, USAGE on the owner's schema, to the runtime role.
func (r *run) grants(ctx context.Context) error {
	stmts := []string{"GRANT SELECT ON schema_version TO " + schema.RoleToken}
	if r.d.Engine() == dialect.Postgres {
		stmts = append(stmts, `GRANT USAGE ON SCHEMA "`+r.o.Owner+`" TO `+schema.RoleToken)
	}
	for _, s := range stmts {
		q, err := schema.Substitute(s, r.o.RuntimeRole)
		if err != nil {
			return fmt.Errorf("applier: %w", err)
		}
		if err := r.renew(ctx); err != nil {
			return err
		}
		if _, err := r.conn.ExecContext(ctx, q); err != nil {
			return r.describe(fmt.Sprintf("grant to the runtime role %q", r.o.RuntimeRole), err)
		}
	}
	return nil
}

// statement renews the lease and runs s, recording its progress. On
// Postgres, and for a seed on both engines, s and its progress record share
// a transaction; Oracle DDL commits by itself, so its record follows.
func (r *run) statement(ctx context.Context, f *schema.File, s *schema.Statement, resume bool) error {
	if err := r.renew(ctx); err != nil {
		return err
	}
	text := s.SQL
	if s.Kind == dialect.KindGrant {
		var err error
		if text, err = schema.Substitute(s.SQL, r.o.RuntimeRole); err != nil {
			return fmt.Errorf("applier: %s statement %d: %w", f.Name, s.Index, err)
		}
	}
	r.log.Info("applier: statement", "file", f.Name, "statement", s.Index, "kind", string(s.Kind))
	label := fmt.Sprintf("%s statement %d (%s)", f.Name, s.Index, s.Kind)
	if r.d.Engine() == dialect.Oracle && s.Kind != dialect.KindSeed {
		if err := r.callHook(ctx, hookBefore, r.conn, f, s); err != nil {
			return err
		}
		if err := r.execDDL(ctx, s.Kind, text); err != nil {
			if errors.Is(err, errDeadline) {
				return r.describe(label, err)
			}
			return r.failed(ctx, f, s, resume, label, err)
		}
		if err := r.callHook(ctx, hookAfterExec, r.conn, f, s); err != nil {
			return err
		}
		return r.recordAlone(ctx, f, s.Index)
	}
	tx, err := r.conn.BeginTx(ctx, nil)
	if err != nil {
		return r.describe(label, err)
	}
	if err := r.inTx(ctx, tx, f, s, text); err != nil {
		_ = tx.Rollback()
		if errors.Is(err, errStatement) {
			return r.failed(ctx, f, s, resume, label, err)
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return r.describe(label+": commit", err)
	}
	return nil
}

// errDeadline marks an Oracle statement stopped by the applier's own
// deadline (deadlineKinds) while the caller's context was alive.
var errDeadline = errors.New("applier: the statement waited past the lock wait and was canceled")

// deadlineKinds are the kinds whose Oracle DDL waits for in-flight
// transactions without honoring DDL_LOCK_TIMEOUT and does metadata work only
// (ADR 0003, probe of 2026-12-10): adding a nullable column. Statements that
// do row work never get the deadline.
var deadlineKinds = []dialect.Kind{dialect.KindColumn}

// execDDL runs Oracle DDL on the pinned session. A deadlineKinds statement
// runs under a child context of LockWait plus one second; when that deadline
// ends the statement while ctx is alive, the error is of class LockTimeout
// (an ORA-00054, "resource busy, timeout expired", made by the applier).
func (r *run) execDDL(ctx context.Context, k dialect.Kind, text string) error {
	if !slices.Contains(deadlineKinds, k) {
		_, err := r.conn.ExecContext(ctx, text)
		return err
	}
	return r.bounded(ctx, func(ctx context.Context) error {
		_, err := r.conn.ExecContext(ctx, text)
		return err
	})
}

// bounded runs fn, on Oracle under a child context of LockWait plus one
// second: for work whose waits no session setting bounds there (a `column`
// ADD; DML waiting on another transaction's row, as the bootstrap rows and
// seeds do, which DDL_LOCK_TIMEOUT does not cover). When that deadline ends
// fn while ctx is alive, the error is errDeadline with an ORA-00054 made by
// the applier (class LockTimeout); the session must then be discarded. On
// Postgres lock_timeout bounds the same waits, and fn runs under ctx.
func (r *run) bounded(ctx context.Context, fn func(context.Context) error) error {
	if r.d.Engine() != dialect.Oracle {
		return fn(ctx)
	}
	cctx, cancel := context.WithTimeout(ctx, r.o.LockWait+time.Second)
	defer cancel()
	err := fn(cctx)
	if err != nil && ctx.Err() == nil && errors.Is(cctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", errDeadline, &network.OracleError{ErrCode: 54})
	}
	return err
}

// errStatement marks the statement's own failure in inTx.
var errStatement = errors.New("applier: the statement failed")

// inTx runs s and records its progress in tx.
func (r *run) inTx(ctx context.Context, tx *sql.Tx, f *schema.File, s *schema.Statement, text string) error {
	if err := r.callHook(ctx, hookBefore, tx, f, s); err != nil {
		return err
	}
	exec := func(ctx context.Context) error {
		_, err := tx.ExecContext(ctx, text)
		return err
	}
	var err error
	if s.Kind == dialect.KindSeed {
		err = r.bounded(ctx, exec) // a seed's row may wait on another transaction's
	} else {
		err = exec(ctx)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errStatement, err)
	}
	if err := r.callHook(ctx, hookAfterExec, tx, f, s); err != nil {
		return err
	}
	return r.record(ctx, tx, f, s.Index)
}

// failed handles a statement's error: at the resume point a tolerated code
// counts as done once the catalog confirms the object (never for a check
// constraint); any other error stops the run, naming the statement.
func (r *run) failed(ctx context.Context, f *schema.File, s *schema.Statement, resume bool, label string, err error) error {
	if !resume || !isTolerated(r.d.Engine(), s.Kind, err) {
		return r.describe(label, err)
	}
	if s.Kind == dialect.KindConstraint && s.Object.ConstraintKind == dialect.Check {
		return &UnverifiedCheckError{File: f.Name, Statement: s.Index, Constraint: s.Object.Constraint}
	}
	ok, herr := r.c.Has(ctx, r.conn, s.Kind, s.Object)
	if herr != nil {
		return r.describe(label+": catalog check", herr)
	}
	if !ok {
		return &CatalogMismatchError{File: f.Name, Statement: s.Index}
	}
	r.log.Info("applier: resumed statement found applied", "file", f.Name, "statement", s.Index, "code", codeOf(err))
	if err := r.callHook(ctx, hookTolerated, r.conn, f, s); err != nil {
		return err
	}
	return r.recordAlone(ctx, f, s.Index)
}

func (r *run) callHook(ctx context.Context, p hookPoint, q dialect.Execer, f *schema.File, s *schema.Statement) error {
	if r.o.hook == nil {
		return nil
	}
	return r.o.hook(ctx, p, q, f.Name, s.Index)
}

// describe labels err with "applier: " and op and its server code or class,
// never driver text; the cause stays reachable. A nil err is nil.
func (r *run) describe(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errDie) {
		return err
	}
	return store.Describe(r.d, "applier: "+op, err)
}

// discard closes the pinned session instead of returning it to the pool.
func discard(conn *sql.Conn) {
	store.Discard(conn)
	_ = conn.Close()
}
