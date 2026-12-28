package storetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sijms/go-ora/v3/network"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
)

// oraAdmin is the Oracle test admin (am_test_admin). Its only connection is
// the pinned session of its latest CheckTarget; it dials nowhere else. Every
// check is kept, with its wallet snapshot, until the admin's close: the run's
// store.Config names the first check's snapshot (oraRun), and the teardown
// closes every pool of the run before it closes the admin.
type oraAdmin struct {
	p                 *pinned
	keysDir, localDir string
	dial              Dialer
	checks            []TargetCheck
	run               oraRun
	// pin holds the bound database and wallet of the run's first passing
	// check, shared by every admin of one Env; every later check must name the
	// same, or it is refused before it dials.
	pin *targetPin
	// fixed, when set, is the target every check uses, loaded once by the
	// caller (dbreset --acceptance), never reloaded from the files.
	fixed *OracleTarget
	// adopted admins work over a check their caller made (AdoptOracleCheck)
	// and cannot check again.
	adopted bool
	// dbaRoles lists roles from DBA_ROLES (ADMIN) instead of USER_ROLE_PRIVS.
	dbaRoles bool
	// onCreated, when set, is told each name whose CREATE returned nil, before
	// the next CREATE (adbsetup's acceptance record).
	onCreated func(name string) error
}

// oraRun is what the run's Oracle store.Config dials: the first passing
// check's descriptor and wallet snapshot.
type oraRun struct{ Connect, WalletDir string }

// newOraAdminFor is the harness's Oracle admin: it logs in as the account
// through dial, after LoadOracleTarget(keysDir, localDir) and CheckTarget.
func newOraAdminFor(keysDir, localDir string, dial Dialer, pin *targetPin) *oraAdmin {
	if pin == nil {
		pin = &targetPin{}
	}
	return &oraAdmin{p: &pinned{}, keysDir: keysDir, localDir: localDir, dial: dial, pin: pin}
}

// targetPin is one Env's pinned target: the binding's id, the wallet's id and
// its digest from the run's first passing check, by any of its admins.
type targetPin struct {
	mu sync.Mutex
	t  *OracleTarget
}

// check refuses a target other than the pinned one; set pins t when none is.
func (p *targetPin) check(t OracleTarget) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.t != nil && (t.AdbOCID != p.t.AdbOCID || t.WalletSHA256 != p.t.WalletSHA256 || t.WalletAdbOCID != p.t.WalletAdbOCID) {
		return &TargetRefusedError{Err: errors.New("storetest: the binding or the wallet changed since this run's first check (another database or wallet); refused before any statement")}
	}
	return nil
}

// errPinRefused is the pin's refusal of a second, different target.
var errPinRefused = errors.New("storetest: another admin of this run pinned a different binding or wallet; refused")

// set pins t when no target is pinned; a pin set to another target (one
// raced past check by a concurrent admin of the same Env) is a refusal.
func (p *targetPin) set(t OracleTarget) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.t == nil {
		p.t = &t
		return nil
	}
	if t.AdbOCID != p.t.AdbOCID || t.WalletSHA256 != p.t.WalletSHA256 || t.WalletAdbOCID != p.t.WalletAdbOCID {
		return &TargetRefusedError{Err: errPinRefused}
	}
	return nil
}

// AdoptOracleCheck returns the Oracle admin over a check the caller made and
// owns (adbsetup, dbreset): its statements go over tc.Conn and nowhere else,
// and its CheckIdentity refuses, because a lost session is replaced only by a
// whole new CheckTarget. Closing the check stays the caller's.
//
// onCreated, when given, is called with each name whose CREATE returned nil,
// before the next statement; its error stops CreateRun, which then reports
// that name among CreateRunError.Created.
func AdoptOracleCheck(tc TargetCheck, onCreated ...func(name string) error) Admin {
	a := &oraAdmin{p: &pinned{conn: tc.Conn, checked: tc.Conn != nil}, adopted: true}
	if len(onCreated) > 0 {
		a.onCreated = onCreated[0]
	}
	return a
}

// NewOracleAdminFor is the test account's Oracle admin that checks the
// given target, loaded once by its caller, on every CheckIdentity and never
// reloads it; dial logs in as the account. close releases it.
func NewOracleAdminFor(t OracleTarget, dial Dialer) (a Admin, closeFn func() error) {
	oa := newOraAdminFor("", "", dial, nil)
	oa.fixed = &t
	return oa, oa.close
}

// AdoptOracleAdminCheck is AdoptOracleCheck for a check made as ADMIN
// (dbreset --as-admin): its ListRunNames reads the roles from DBA_ROLES.
func AdoptOracleAdminCheck(tc TargetCheck) Admin {
	a := AdoptOracleCheck(tc).(*oraAdmin)
	a.dbaRoles = true
	return a
}

func (a *oraAdmin) close() error {
	a.p.mu.Lock()
	a.p.drop()
	a.p.mu.Unlock()
	var errs []error
	for _, c := range a.checks {
		errs = append(errs, c.Close())
	}
	a.checks = nil
	return errors.Join(append(errs, a.p.close())...)
}

// runConfig is the run's Oracle descriptor and wallet snapshot, from the
// first passing check; it fails before any check has passed.
func (a *oraAdmin) runConfig() (oraRun, error) {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	if a.run.Connect == "" {
		return oraRun{}, ErrNotChecked
	}
	return a.run, nil
}

// CheckIdentity loads the target (the machine-wide binding, then the copy)
// and checks it with CheckTarget as the account; the session it returns
// becomes the admin's only connection. When the account's login answers
// ORA-28001 or ORA-28002, the error names the code and points at the
// provisioning script, run while no suite is running.
func (a *oraAdmin) CheckIdentity(ctx context.Context) error {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	a.p.drop()
	if a.adopted {
		return errors.New("storetest: this Oracle admin works over its caller's check; check again through a new CheckTarget")
	}
	var t OracleTarget
	if a.fixed != nil {
		t = *a.fixed
	} else {
		var err error
		if t, err = LoadOracleTarget(a.keysDir, a.localDir); err != nil {
			return err
		}
	}
	if a.pin == nil {
		a.pin = &targetPin{}
	}
	if err := a.pin.check(t); err != nil {
		return err
	}
	tc, err := CheckTarget(ctx, t, t.Connect, a.dial)
	if err != nil {
		var oe *network.OracleError
		if IsDialError(err) && errors.As(err, &oe) && (oe.ErrCode == 28001 || oe.ErrCode == 28002) {
			return fmt.Errorf("storetest: the test account's login answered ORA-%05d (its password has expired or expires soon): run the provisioning script while no suite is running", oe.ErrCode)
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		// The check's session may owe a break's answer: never marked checked.
		_ = tc.Close()
		return fmt.Errorf("storetest: oracle identity check: %w", err)
	}
	if err := a.pin.set(t); err != nil {
		_ = tc.Close()
		return err
	}
	a.checks = append(a.checks, tc)
	if a.run.Connect == "" {
		a.run = oraRun{Connect: tc.Descriptor, WalletDir: tc.WalletDir}
	}
	a.p.conn = tc.Conn
	a.p.checked = true
	return nil
}

func oq(name string) string { return `"` + strings.ToUpper(name) + `"` }

// CreateRun creates each owner with its default tablespace and quota in the
// CREATE USER statement (no ALTER USER is needed or held), the runtime role,
// then the runtime user, which owns nothing and holds the role. Passwords are
// checked against NewPassword's form and always quoted (one may begin with a
// digit); no error carries a statement. On failure the error is a
// *CreateRunError naming only what this call created.
func (a *oraAdmin) CreateRun(ctx context.Context, names RunNames) error {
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
	created := RunNames{RunID: names.RunID}
	fail := func(err error) error { return &CreateRunError{Created: created, Err: err} }
	for i, o := range names.owners() {
		if err := a.createUser(ctx, o, " DEFAULT TABLESPACE DATA QUOTA UNLIMITED ON DATA"); err != nil {
			return fail(err)
		}
		if i == 0 {
			created.Owner.Name = o.Name
		} else {
			created.ExtraOwners = append(created.ExtraOwners, RunUser{Name: o.Name})
		}
		if err := a.noteCreated(o.Name); err != nil {
			return fail(err)
		}
		if err := a.p.do(ctx, "grant to "+o.Name, "GRANT CREATE SESSION, CREATE TABLE, CREATE SEQUENCE, CREATE PROCEDURE, CTXAPP TO "+oq(o.Name)); err != nil {
			return fail(err)
		}
	}
	if err := a.p.do(ctx, "create role "+names.Role, "CREATE ROLE "+oq(names.Role)); err != nil {
		return fail(err)
	}
	created.Role = names.Role
	if err := a.noteCreated(names.Role); err != nil {
		return fail(err)
	}
	if err := a.createUser(ctx, names.Runtime, ""); err != nil {
		return fail(err)
	}
	created.Runtime.Name = names.Runtime.Name
	if err := a.noteCreated(names.Runtime.Name); err != nil {
		return fail(err)
	}
	if err := a.p.do(ctx, "grant to "+names.Runtime.Name, "GRANT CREATE SESSION, "+oq(names.Role)+" TO "+oq(names.Runtime.Name)); err != nil {
		return fail(err)
	}
	return nil
}

// noteCreated hands a name whose CREATE returned nil to the caller's record
// (AdoptOracleCheck's onCreated); an error stops CreateRun there.
func (a *oraAdmin) noteCreated(name string) error {
	if a.onCreated == nil {
		return nil
	}
	return a.onCreated(name)
}

func (a *oraAdmin) createUser(ctx context.Context, u RunUser, tail string) error {
	pw := u.Password.Reveal()
	//nolint:gosec // the name matched the run-name pattern; the password matched [A-Za-z0-9]{24}.
	stmt := "CREATE USER " + oq(u.Name) + ` IDENTIFIED BY "` + pw + `"` + tail
	return a.p.do(ctx, "create user "+u.Name, stmt)
}

// KillSessions kills every live session of user, on every instance (the ADB
// is RAC), as 'sid,serial#,@inst_id'. Sessions already marked KILLED are not
// killed again; ORA-00030 (already ended) counts as done.
func (a *oraAdmin) KillSessions(ctx context.Context, user string) error {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	return a.kill(ctx, user)
}

func (a *oraAdmin) kill(ctx context.Context, user string) error {
	if !a.p.checked {
		return ErrNotChecked
	}
	if _, _, _, ok := ParseRunName(user); !ok {
		return fmt.Errorf("storetest: kill sessions: %q is not a run name", user)
	}
	type sess struct{ sid, serial, inst int64 }
	var found []sess
	err := a.p.query(ctx, "SELECT sid, serial#, inst_id FROM gv$session WHERE username = :1 AND status <> 'KILLED'",
		func(r *sql.Rows) error {
			var s sess
			if err := r.Scan(&s.sid, &s.serial, &s.inst); err != nil {
				return err
			}
			found = append(found, s)
			return nil
		}, strings.ToUpper(user))
	if err != nil {
		if errors.Is(err, ErrNotChecked) {
			return err
		}
		return DescribeError("storetest: read sessions of "+user, err)
	}
	for _, s := range found {
		id := strconv.FormatInt(s.sid, 10) + "," + strconv.FormatInt(s.serial, 10) + ",@" + strconv.FormatInt(s.inst, 10)
		if err := a.p.dropStep(ctx, "kill session of "+user, "ALTER SYSTEM KILL SESSION '"+id+"' IMMEDIATE"); err != nil {
			return err
		}
	}
	return nil
}

// dropUserAttempts bounds the attempts of DROP USER (dropUserRetryable).
const dropUserAttempts = 10

// dropUserPause is the pause between those attempts; tests shorten it.
var dropUserPause = time.Second

// DropRun kills the sessions of every run login (the owner, each extra owner,
// the runtime user) first, then drops those users (CASCADE), then the role.
// Empty names are skipped; ORA-01918, ORA-01919 and ORA-00030 count as done.
//
// DROP USER is retried, up to 10 attempts one second apart, on ORA-01940
// (the user is still connected) and on ORA-00604 over ORA-00054 (a killed
// session's transaction still holds a table lock while the server rolls it
// back); each retry writes one line to stderr.
//
// DROP ROLE answered ORA-01924 ("not granted or does not exist", what this
// account gets for a role that is already gone) counts as done only when the
// account's USER_ROLE_PRIVS, re-read on the same session, no longer lists the
// role. That absence is inferred, not seen: a role that exists but is not
// granted to the account reads the same. DropRun returns nil then; callers
// that must know use DropRunInferred and confirm the absence (adbsetup reads
// DBA_ROLES as ADMIN).
func (a *oraAdmin) DropRun(ctx context.Context, names RunNames) error {
	_, err := a.dropRun(ctx, names)
	return err
}

// DropRunInferred is a.DropRun, and also returns the roles whose absence was
// inferred from ORA-01924 rather than seen (Oracle only; none on Postgres).
func DropRunInferred(ctx context.Context, a Admin, names RunNames) (inferred []string, err error) {
	if oa, ok := a.(*oraAdmin); ok {
		return oa.dropRun(ctx, names)
	}
	return nil, a.DropRun(ctx, names)
}

func (a *oraAdmin) dropRun(ctx context.Context, names RunNames) ([]string, error) {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	if !a.p.checked {
		return nil, ErrNotChecked
	}
	if err := names.validate(false); err != nil {
		return nil, err
	}
	var users []string
	for _, u := range append(names.owners(), names.Runtime) {
		if u.Name != "" {
			users = append(users, u.Name)
		}
	}
	for _, u := range users {
		if err := a.kill(ctx, u); err != nil {
			return nil, err
		}
	}
	for _, u := range users {
		if err := a.dropUser(ctx, u); err != nil {
			return nil, err
		}
	}
	if names.Role == "" {
		return nil, nil
	}
	inferred, err := a.dropRole(ctx, names.Role)
	if err != nil {
		return nil, err
	}
	if inferred {
		return []string{names.Role}, nil
	}
	return nil, nil
}

// dropRole drops role; inferred reports a role whose absence was inferred
// from ORA-01924 (DropRun's rule), on the same pinned session.
func (a *oraAdmin) dropRole(ctx context.Context, role string) (inferred bool, err error) {
	op := "drop role " + role
	err = a.p.dropStep(ctx, op, "DROP ROLE "+oq(role))
	var oe *network.OracleError
	if err == nil || !errors.As(err, &oe) || oe.ErrCode != 1924 {
		return false, err
	}
	listed := false
	rerr := a.p.query(ctx, "SELECT 1 FROM user_role_privs WHERE granted_role = :1", func(*sql.Rows) error {
		listed = true // called once per row
		return nil
	}, strings.ToUpper(role))
	switch {
	case rerr != nil:
		return false, errors.Join(err, DescribeError("storetest: "+op+": re-read user_role_privs", rerr))
	case listed:
		return false, err
	}
	return true, nil
}

// dropUserRetryable reports whether DROP USER may succeed once the server
// has finished with the user's sessions: ORA-01940 (still connected), and
// ORA-00604 over ORA-00054 (a killed session's transaction still holds a
// table lock while it is rolled back; seen on the ADB). go-ora keeps only
// the top code, so the inner one is read from the message's code list.
func dropUserRetryable(err error) bool {
	var oe *network.OracleError
	if !errors.As(err, &oe) {
		return false
	}
	return oe.ErrCode == 1940 || (oe.ErrCode == 604 && strings.Contains(oe.ErrMsg, "\nORA-00054:"))
}

// oraCodeOf is err's top ORA- code.
func oraCodeOf(err error) string {
	var oe *network.OracleError
	if errors.As(err, &oe) {
		return fmt.Sprintf("ORA-%05d", oe.ErrCode)
	}
	return "an error"
}

func (a *oraAdmin) dropUser(ctx context.Context, name string) error {
	for attempt := 1; ; attempt++ {
		err := a.p.dropStep(ctx, "drop user "+name, "DROP USER "+oq(name)+" CASCADE")
		if err == nil {
			return nil
		}
		if !dropUserRetryable(err) || attempt >= dropUserAttempts {
			return err
		}
		fmt.Fprintf(os.Stderr, "storetest: drop user %s: attempt %d answered %s; retrying\n", name, attempt, oraCodeOf(err))
		select {
		case <-ctx.Done():
			return fmt.Errorf("storetest: drop user %s: %w", name, ctx.Err())
		case <-time.After(dropUserPause):
		}
	}
}

// ConnectorFactory makes the driver.Connector of one login for a wallet
// snapshot and a descriptor that CheckTarget hands over.
type ConnectorFactory func(walletDir, descriptor string) (driver.Connector, error)

// OraConnectorFactory is go-ora's connector for user and pw, with the
// session connector's bounded handshake and every socket through store.Dial.
// The server-name match stays on (internal/store/ora). Connect errors are
// redacted of the password and the DSN.
func OraConnectorFactory(user string, pw secret.String) ConnectorFactory {
	return func(walletDir, descriptor string) (driver.Connector, error) {
		dsn := ora.DSN(descriptor, user, pw.Reveal(), walletDir, 10)
		c, err := ora.NewConnector(dsn, store.Dial)
		if err != nil {
			return nil, secret.Redact(err, pw.Reveal(), dsn, descriptor)
		}
		bc, err := store.NewBoundedConnector(c, dialect.Oracle)
		if err != nil {
			return nil, err
		}
		return &redactingConnector{inner: bc, redact: []string{pw.Reveal(), dsn, descriptor}}, nil
	}
}

// ConnectorDialer is a Dialer over f, with no limit on logins (the account's).
func ConnectorDialer(f ConnectorFactory) Dialer {
	return func(_ context.Context, walletDir, descriptor string) (*sql.DB, error) {
		c, err := f(walletDir, descriptor)
		if err != nil {
			return nil, err
		}
		return sql.OpenDB(c), nil
	}
}

type redactingConnector struct {
	inner  driver.Connector
	redact []string
}

func (c *redactingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, secret.Redact(err, c.redact...)
	}
	return conn, nil
}

func (c *redactingConnector) Driver() driver.Driver { return c.inner.Driver() }

// Close closes the inner connector when it is an io.Closer.
func (c *redactingConnector) Close() error {
	if cl, ok := c.inner.(io.Closer); ok {
		return cl.Close()
	}
	return nil
}
