package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sijms/go-ora/v2/network"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Exit statuses; provision-test-adb.sh maps each to its stop or failure.
const (
	exitOK          = 0 // every item ok
	exitConn        = 3 // the connection failed before any login was answered
	exitFail        = 4 // any other failure, an acceptance item's included
	exitAccount     = 5 // am_test_admin exists and its login is refused; nothing changed in the database
	exitAdminPW     = 6 // ADMIN's login refused as a wrong password (ORA-01017); nothing changed at all
	exitAdminLocked = 7 // ADMIN locked, or its password expired or about to (ORA-28000/28001/28002); nothing changed at all
)

const (
	accountName = storetest.OracleAccount
	// connectorKind is the copy's connector value: the tools dial through
	// go-ora's connector (OracleConnector with the Dialer hook), never
	// through driver.Open.
	connectorKind = "connector"
)

// grantStatements are the account's grants, issued as ADMIN on the pinned
// session of its one login. Both SELECT grants name the fixed view under
// SYS, never its public synonym (a grant on the synonym is ORA-02030). The
// V_$PDBS grant is this plan's addition, so the account can read the cloud
// id; a refusal of it is reported and does not fail the phase. ALTER SYSTEM
// is the kill of sessions. No statement carries a password; there is no
// ALTER USER, no UNLIMITED TABLESPACE, no quota (a quota is given in each
// owner's CREATE USER) and no DROP ANY ROLE (the account drops the roles it
// created through the admin option it holds on each).
var grantStatements = []string{
	"GRANT CREATE USER TO am_test_admin",
	"GRANT DROP USER TO am_test_admin",
	"GRANT CREATE SESSION TO am_test_admin WITH ADMIN OPTION",
	"GRANT CREATE TABLE TO am_test_admin WITH ADMIN OPTION",
	"GRANT CREATE SEQUENCE TO am_test_admin WITH ADMIN OPTION",
	"GRANT CREATE PROCEDURE TO am_test_admin WITH ADMIN OPTION",
	"GRANT CTXAPP TO am_test_admin WITH ADMIN OPTION",
	"GRANT CREATE ROLE TO am_test_admin",
	"GRANT SELECT ON SYS.GV_$SESSION TO am_test_admin",
	"GRANT SELECT ON SYS.V_$PDBS TO am_test_admin",
	"GRANT ALTER SYSTEM TO am_test_admin",
}

const pdbsGrant = "GRANT SELECT ON SYS.V_$PDBS TO am_test_admin"

// accountUpper is the account's name as the catalog stores it.
var accountUpper = strings.ToUpper(storetest.OracleAccount)

// createAccountStatement is the only statement of adbsetup that carries the
// account's password, always quoted (it may begin with a digit). The account
// stays on the database's DEFAULT profile: no PROFILE clause.
func createAccountStatement(pw string) string {
	return `CREATE USER ` + accountName + ` IDENTIFIED BY "` + pw + `"`
}

// accountPasswordOK admits only the key file's form, exactly 24 letters and
// digits (the generator's output), checked before any statement: no quote,
// control character or other byte can reach the quoted literal.
func accountPasswordOK(pw string) bool {
	if len(pw) != 24 {
		return false
	}
	for i := 0; i < len(pw); i++ {
		switch c := pw[i]; {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9':
		default:
			return false
		}
	}
	return true
}

// Pool is an open pool of a throwaway login (store.Open in production).
type Pool interface {
	SQL() *sql.DB
	Close() error
}

// Config is one run's inputs. AdminConnector makes ADMIN's connector; Run
// builds ADMIN's Dialer over it and wraps it in storetest.OnceConnector, so
// one ADMIN login per run is enforced below database/sql. AccountDial holds
// the account's credentials. OpenPool opens the throwaway owner's and runtime
// user's pools from the account check's snapshot and descriptor.
type Config struct {
	KeysDir, LocalDir  string
	AdminPW, AccountPW secret.String
	AdminConnector     storetest.ConnectorFactory
	AccountDial        storetest.Dialer
	OpenPool           func(ctx context.Context, c store.Config) (Pool, error)
	Out, Err           io.Writer
}

// taskKeys are this task's keys in the copy's oracle object.
var taskKeys = []string{"admin_user", "session_limit", "identity_attr", "identity_value", "reset_as_admin",
	"cloud_identity_checked", "hnsw_needs_vector_memory", "connector", "acceptance_run", "acceptance_created", "account_adb_ocid"}

type runner struct {
	ctx      context.Context
	cfg      Config
	t        storetest.OracleTarget
	firstRun bool
	// incomplete: the copy names the bound id but holds no identity.
	incomplete bool
	recorded   string   // acceptance_run as read at the start
	listed     []string // acceptance_created: the names whose CREATE returned nil
	hasList    bool     // acceptance_created is present
	created    []string // this run's names listed so far
	listBad    bool     // acceptance_created is not a list of strings
	owned      bool     // the record belongs to the bound database
	admin      storetest.TargetCheck
	acct       storetest.TargetCheck
	failed     bool
	// reset_as_admin: refused or leftover make it true; a completed read of
	// DBA_ROLES with neither makes it false; otherwise it is left as it was.
	refused, leftover, dbaRolesOK bool
	recordDone                    bool
	keptRun                       string // the acceptance run kept for an unconfirmed role
	sessionLimit                  *string
	hnswNeeds                     *bool
}

// Run is the account phase. It returns the exit status.
func Run(ctx context.Context, cfg Config) int {
	r := &runner{ctx: ctx, cfg: cfg}
	defer func() {
		if r.acct.Close != nil {
			_ = r.acct.Close()
		}
		if r.admin.Close != nil {
			_ = r.admin.Close()
		}
	}()
	return r.run()
}

func (r *runner) say(format string, args ...any) {
	_, _ = fmt.Fprintf(r.cfg.Out, "adbsetup: "+format+"\n", args...)
}

func (r *runner) fail(code int, format string, args ...any) int {
	_, _ = fmt.Fprintf(r.cfg.Err, "adbsetup: "+format+"\n", args...)
	return code
}

// item prints an acceptance item's outcome.
func (r *runner) item(name string, err error) bool {
	if err != nil {
		r.failed = true
		r.say("FAILED: %s (%v)", name, err)
		return false
	}
	r.say("%s: ok", name)
	return true
}

func (r *runner) describe(op string, err error) error {
	return storetest.DescribeError(op, err)
}

func (r *runner) run() int {
	if r.cfg.AdminPW.IsZero() || r.cfg.AccountPW.IsZero() {
		return r.fail(exitFail, "AGENTMESH_TEST_ADB_ADMIN_PW and AGENTMESH_TEST_ADB_PW must both be set (run through scripts/provision-test-adb.sh)")
	}
	if !accountPasswordOK(r.cfg.AccountPW.Reveal()) {
		return r.fail(exitFail, "AGENTMESH_TEST_ADB_PW is not the key file's form, 24 letters and digits; nothing was changed")
	}
	if code, ok := r.load(); !ok {
		return code
	}
	if code, ok := r.adminLogin(); !ok {
		return code
	}
	if code, ok := r.account(); !ok {
		return code
	}
	if code, ok := r.record(); !ok {
		return code
	}
	r.readSessionLimit()
	if code, ok := r.acceptance(); !ok {
		return code
	}
	r.roles()
	r.adminRecord()
	if err := r.endMerge(); err != nil {
		return r.fail(exitFail, "write .local/test-db.json: %v", err)
	}
	if r.refused || r.leftover {
		r.say("reset_as_admin: true (resetting as ADMIN is an explicit operator step; see the commands above)")
	}
	if r.failed {
		return r.fail(exitFail, "one or more items FAILED (see above)")
	}
	r.say("done")
	return exitOK
}

// load reads the target and decides the path. A copy whose account_adb_ocid
// is not the binding's adb_ocid (or has no identity) is a first run: its
// keys count as absent, and DBName is read from .local/test-adb.json.
func (r *runner) load() (int, bool) {
	t, err := storetest.LoadOracleTarget(r.cfg.KeysDir, r.cfg.LocalDir)
	if err != nil {
		return r.fail(exitFail, "%v", err), false
	}
	_, o, err := storetest.ReadCopy(r.cfg.LocalDir)
	if err != nil {
		return r.fail(exitFail, "%v", err), false
	}
	acct, err := storetest.CopyString(o, "account_adb_ocid")
	if err != nil {
		return r.fail(exitFail, "%v", err), false
	}
	if r.recorded, err = storetest.CopyString(o, "acceptance_run"); err != nil {
		return r.fail(exitFail, "%v", err), false
	}
	if raw, ok := o["acceptance_created"]; ok {
		r.hasList = true
		// A malformed list is refused only when the record is this database's
		// (record()); another database's record is set aside whatever it holds.
		r.listBad = string(raw) == "null" || json.Unmarshal(raw, &r.listed) != nil
	}
	r.firstRun = acct == "" || acct != t.AdbOCID || t.IdentityAttr == ""
	r.incomplete = acct != "" && acct == t.AdbOCID && t.IdentityAttr == ""
	// The record belongs to the database the copy named when the run began.
	r.owned = !r.firstRun && r.recorded != ""
	if !r.firstRun && r.recorded == "" && r.hasList {
		return r.fail(exitFail, "the copy's oracle.acceptance_created has no acceptance_run beside it (the two keys live together); nothing was dropped, created or overwritten"), false
	}
	if r.firstRun {
		name, err := adbDBName(r.cfg.LocalDir)
		if err != nil {
			return r.fail(exitFail, "%v", err), false
		}
		t.DBName, t.IdentityAttr, t.IdentityValue, t.CloudIDChecked = name, "", "", false
	}
	r.t = t
	return 0, true
}

func adbDBName(localDir string) (string, error) {
	path := filepath.Join(localDir, "test-adb.json")
	raw, err := os.ReadFile(path) //nolint:gosec // a fixed name under the checkout's .local/
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, errors.Unwrap(err))
	}
	var v struct {
		DBName string `json:"adb_db_name"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || v.DBName == "" {
		return "", fmt.Errorf("%s: adb_db_name is missing", path)
	}
	return v.DBName, nil
}

// adminLogin is ADMIN's one login of the run: CheckTarget over a Dialer that
// wraps the factory's connector in OnceConnector, then the session's own
// status read, before any other statement.
func (r *runner) adminLogin() (int, bool) {
	dial := func(_ context.Context, walletDir, descriptor string) (*sql.DB, error) {
		c, err := r.cfg.AdminConnector(walletDir, descriptor)
		if err != nil {
			return nil, err
		}
		return sql.OpenDB(storetest.OnceConnector(c)), nil
	}
	tc, err := storetest.CheckTarget(r.ctx, r.t, r.t.Connect, dial)
	if err != nil {
		return r.adminDialFailed(err), false
	}
	r.admin = tc
	r.say("cloud id readable as ADMIN: %s", readable(tc.CloudIDChecked))
	var status string
	var expiry sql.NullTime
	err = tc.Conn.QueryRowContext(r.ctx, "SELECT account_status, expiry_date FROM user_users").Scan(&status, &expiry)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return r.fail(exitFail, "ADMIN's status read (USER_USERS) returned no row"), false
	case err != nil:
		return r.fail(exitFail, "ADMIN's status read (USER_USERS) failed: %v", r.describe("read USER_USERS", err)), false
	case strings.Contains(status, "EXPIRED"):
		return r.fail(exitAdminLocked, "ADMIN's password has expired (account status %s); nothing was changed", quoted(status)), false
	case status != "OPEN" && status != "OPEN & IN ROLLOVER":
		return r.fail(exitFail, "ADMIN's account status is %s, neither OPEN nor OPEN & IN ROLLOVER; nothing was changed", quoted(status)), false
	}
	if expiry.Valid {
		// Printed for the gate's .local/ note only; it stays out of tracked files.
		r.say("ADMIN password expiry date: %s", expiry.Time.UTC().Format(time.DateOnly))
	} else {
		r.say("ADMIN password expiry date: none")
	}
	return 0, true
}

func readable(ok bool) string {
	if ok {
		return "ok"
	}
	return "not readable"
}

// quoted prints a database value quoted and bounded.
func quoted(s string) string {
	if len(s) > 40 {
		s = s[:40] + "..."
	}
	return strconv.Quote(s)
}

func (r *runner) adminDialFailed(err error) int {
	if storetest.IsTargetRefused(err) {
		return r.fail(exitFail, "%v", err)
	}
	if !storetest.IsDialError(err) {
		// The session opened; an identity query refused or failed.
		return r.fail(exitFail, "ADMIN's target check: %v", err)
	}
	switch storetest.AdminLoginStatus(err) {
	case exitAdminPW:
		return r.fail(exitAdminPW, "ADMIN's login was refused as a wrong password (ORA-01017); nothing was changed")
	case exitAdminLocked:
		return r.fail(exitAdminLocked, "ADMIN's login was refused (%s): ADMIN is locked, or its password has expired or expires soon; nothing was changed", oraCode(err))
	}
	if r.ctx.Err() != nil {
		// Only the run's own context ending is an interruption; a deadline of
		// the connector under a live run is status 3 below.
		return r.fail(exitFail, "the run was interrupted during ADMIN's login (a cancel or a timeout of the run itself); nothing was changed; one login attempt may have counted against ADMIN, since the password may have gone out: do not repeat the run freely")
	}
	if storetest.NoLoginAnswered(err) {
		// The class only: the error's text may name the host or an address.
		// A timeout after the authentication packet went out cannot be told
		// from one before it, so the caution is on every status 3.
		return r.fail(exitConn, "the connection as ADMIN failed before any login was answered (network, TLS, wallet or listener; %s); one login attempt may have counted against ADMIN, since the password may have gone out: do not repeat the run freely", oraCode(err))
	}
	return r.fail(exitFail, "ADMIN's login was refused with %s; nothing was changed", oraCode(err))
}

func oraCode(err error) string {
	var oe *network.OracleError
	if errors.As(err, &oe) {
		return fmt.Sprintf("ORA-%05d", oe.ErrCode)
	}
	return "no database code"
}

func oraIs(err error, codes ...int) bool {
	var oe *network.OracleError
	if !errors.As(err, &oe) {
		return false
	}
	for _, c := range codes {
		if oe.ErrCode == c {
			return true
		}
	}
	return false
}

// account looks the account up by its stored name and creates it, or logs
// it in first; then the grants, and the early merge on the first-run path.
func (r *runner) account() (int, bool) {
	var n int64
	q := "SELECT COUNT(*) FROM dba_users WHERE username = '" + accountUpper + "'"
	if err := r.admin.Conn.QueryRowContext(r.ctx, q).Scan(&n); err != nil {
		return r.fail(exitFail, "ADMIN's lookup of %s failed: %v", accountName, r.describe("look up the account", err)), false
	}
	if n == 0 {
		pw := r.cfg.AccountPW.Reveal()
		stmt := createAccountStatement(pw)
		if _, err := r.admin.Conn.ExecContext(r.ctx, stmt); err != nil {
			return r.fail(exitFail, "%v", r.describe("create "+accountName, err)), false
		}
		r.say("account %s: created", accountName)
		if code, ok := r.grant(); !ok {
			return code, false
		}
		tc, err := storetest.CheckTarget(r.ctx, r.t, r.t.Connect, r.cfg.AccountDial)
		if err != nil {
			return r.accountFailed(err, false), false
		}
		r.acct = tc
	} else {
		tc, err := storetest.CheckTarget(r.ctx, r.t, r.t.Connect, r.cfg.AccountDial)
		if err != nil && storetest.IsDialError(err) && oraIs(err, 1045) {
			// The account lacks CREATE SESSION, as after a run killed between
			// its CREATE USER and its grants: the grants again, one more login.
			r.say("account %s: its login answered ORA-01045 (no CREATE SESSION); issuing the grants again", accountName)
			if code, ok := r.grant(); !ok {
				return code, false
			}
			tc, err = storetest.CheckTarget(r.ctx, r.t, r.t.Connect, r.cfg.AccountDial)
			if err != nil {
				return r.accountFailed(err, false), false
			}
		} else if err != nil {
			return r.accountFailed(err, true), false
		}
		r.acct = tc
		r.say("account %s: kept", accountName)
	}
	r.say("cloud id readable as %s: %s", accountName, readable(r.acct.CloudIDChecked))
	if r.firstRun {
		if code, ok := r.earlyMerge(); !ok {
			return code, false
		}
	}
	if n != 0 {
		if code, ok := r.grant(); !ok {
			return code, false
		}
	}
	return 0, true
}

// accountFailed classifies a failed check of the account. existing marks
// the first login of an account that exists, where a refusal is status 5.
func (r *runner) accountFailed(err error, existing bool) int {
	switch {
	case storetest.IsTargetRefused(err):
		return r.fail(exitFail, "%v", err)
	case !storetest.IsDialError(err):
		return r.fail(exitFail, "the account's target check: %v", err)
	case storetest.NoLoginAnswered(err):
		return r.fail(exitConn, "the connection as %s failed before any login was answered (network, TLS, wallet or listener; %s)", accountName, oraCode(err))
	case existing && oraIs(err, 1017, 28000, 28001, 28002):
		return r.fail(exitAccount, "the account %s exists and its login with the key file's password was refused (%s); nothing was changed in the database", accountName, oraCode(err))
	}
	return r.fail(exitFail, "the login as %s failed with %s", accountName, oraCode(err))
}

// grant issues the account's grants as ADMIN on its pinned session.
func (r *runner) grant() (int, bool) {
	for _, g := range grantStatements {
		if _, err := r.admin.Conn.ExecContext(r.ctx, g); err != nil {
			if g == pdbsGrant && refusedGrant(err) {
				r.say("grant SELECT on SYS.V_$PDBS: refused (%s); the account's target check rests on the wallet's provenance", oraCode(err))
				continue
			}
			return r.fail(exitFail, "%v", r.describe("grant", err)), false
		}
	}
	r.say("grants: issued")
	return 0, true
}

// earlyMerge, on the first-run path, writes the checked identity and the
// bound id and removes every other key of this task, a record set aside
// included, before anything of the acceptance step exists.
func (r *runner) earlyMerge() (int, bool) {
	if r.recorded == "" && r.hasList {
		r.say("an acceptance_created without its acceptance_run in .local/test-db.json was set aside; nothing was dropped for it")
	}
	if r.recorded != "" {
		_, valid := namesOf(r.recorded)
		switch {
		case !valid || r.listBad:
			r.say("a malformed acceptance record in .local/test-db.json was set aside; nothing was dropped for it")
		case r.incomplete:
			r.say("the copy's identity record for this database is incomplete; the acceptance run %s was set aside and nothing was dropped for it", quoted(r.recorded))
		default:
			r.say("the acceptance run %s was recorded for another database and is set aside; nothing was dropped for it", quoted(r.recorded))
		}
	}
	err := mergeCopy(r.cfg.LocalDir, func(o map[string]any) {
		for _, k := range taskKeys {
			delete(o, k)
		}
		o["identity_attr"] = r.acct.IdentityAttr
		o["identity_value"] = r.acct.IdentityValue
		o["cloud_identity_checked"] = r.acct.CloudIDChecked
		o["account_adb_ocid"] = r.t.AdbOCID
	})
	if err != nil {
		return r.fail(exitFail, "write .local/test-db.json: %v", err), false
	}
	return 0, true
}

// record finishes the recorded acceptance run of this database before the
// new run is created.
func (r *runner) record() (int, bool) {
	if !r.owned {
		return 0, true
	}
	if _, ok := namesOf(r.recorded); !ok {
		return r.fail(exitFail, "acceptance_run in .local/test-db.json is not a run id; nothing was dropped or created"), false
	}
	if !r.hasList || r.listBad {
		return r.fail(exitFail, "acceptance_created in .local/test-db.json is missing or not a list of names (it lives beside acceptance_run); nothing was dropped or created"), false
	}
	names, ok := listedNames(r.recorded, r.listed)
	if !ok {
		return r.fail(exitFail, "acceptance_created in .local/test-db.json holds a name that is not of the recorded run; nothing was dropped or created"), false
	}
	if len(r.listed) == 0 {
		// Nothing was confirmed created: nothing is dropped by name (a user
		// whose CREATE reply was lost is left to dbreset's age sweep).
		if err := clearRecord(r.cfg.LocalDir); err != nil {
			return r.fail(exitFail, "write .local/test-db.json: %v", err), false
		}
		r.say("recorded acceptance run %s: no name was confirmed created; nothing dropped, record removed", quoted(r.recorded))
		return 0, true
	}
	inferred, err := storetest.DropRunInferred(r.ctx, storetest.AdoptOracleCheck(r.acct), names)
	if err != nil {
		if refusedOnly(err) {
			if merr := mergeCopy(r.cfg.LocalDir, func(o map[string]any) { o["reset_as_admin"] = true }); merr != nil {
				return r.fail(exitFail, "write .local/test-db.json: %v", merr), false
			}
			return r.fail(exitFail, "the drop of the recorded acceptance run %s was refused (%v); reset_as_admin is now true and the record is kept. %s", quoted(r.recorded), err, escalation(r.recorded, r.listed)), false
		}
		return r.fail(exitFail, "the drop of the recorded acceptance run %s failed: %v", r.recorded, err), false
	}
	if !r.confirmAbsent(inferred) {
		if merr := mergeCopy(r.cfg.LocalDir, func(o map[string]any) { o["reset_as_admin"] = true }); merr != nil {
			return r.fail(exitFail, "write .local/test-db.json: %v", merr), false
		}
		return r.fail(exitFail, "the drop of the recorded acceptance run %s left a role whose absence ADMIN could not confirm; reset_as_admin is now true and the record is kept. %s", quoted(r.recorded), escalation(r.recorded, r.listed)), false
	}
	if err := clearRecord(r.cfg.LocalDir); err != nil {
		return r.fail(exitFail, "write .local/test-db.json: %v", err), false
	}
	r.say("recorded acceptance run %s: its %d listed names dropped", quoted(r.recorded), len(r.listed))
	return 0, true
}

// escalation is the operator step for a refused drop of an acceptance record:
// exactly the listed names, as ADMIN, through the record (never by run id).
func escalation(runID string, listed []string) string {
	q := make([]string, 0, len(listed))
	for _, n := range listed {
		q = append(q, quoted(strings.ToLower(n)))
	}
	return "Remove exactly the listed names (" + strings.Join(q, ", ") + ") as ADMIN, an explicit operator step: dbreset --engine oracle --acceptance " + quoted(runID) + " --as-admin"
}

// listedNames builds the RunNames of the names listed as created; ok is false
// when a name is not a run name of id.
func listedNames(id string, listed []string) (storetest.RunNames, bool) {
	n := storetest.RunNames{RunID: id}
	for _, name := range listed {
		got, suffix, _, ok := storetest.ParseRunName(strings.ToLower(name))
		if !ok || got != id {
			return storetest.RunNames{}, false
		}
		switch suffix {
		case "o":
			n.Owner.Name = strings.ToLower(name)
		case "u":
			n.Runtime.Name = strings.ToLower(name)
		case "g":
			n.Role = strings.ToLower(name)
		default:
			return storetest.RunNames{}, false
		}
	}
	return n, true
}

// clearRecord removes the acceptance record (the id and its list).
func clearRecord(localDir string) error {
	return mergeCopy(localDir, func(o map[string]any) {
		delete(o, "acceptance_run")
		delete(o, "acceptance_created")
	})
}

// namesOf builds a run's three names from its id; ok is false when the
// names are not run names of that id.
func namesOf(id string) (storetest.RunNames, bool) {
	n := storetest.RunNames{RunID: id, Owner: storetest.RunUser{Name: storetest.RunName(id, "o")},
		Runtime: storetest.RunUser{Name: storetest.RunName(id, "u")}, Role: storetest.RunName(id, "g")}
	for _, name := range []string{n.Owner.Name, n.Runtime.Name, n.Role} {
		got, _, _, ok := storetest.ParseRunName(name)
		if !ok || got != id {
			return storetest.RunNames{}, false
		}
	}
	return n, true
}

// refusedGrant reports whether a grant was refused by the database on a live
// session (a database code that does not end the session).
func refusedGrant(err error) bool {
	var oe *network.OracleError
	return errors.As(err, &oe) && ora.Classify(err) != dialect.LostConnection && !oe.Bad()
}

// errUnconfirmed marks a drop that returned nil after inferring a role's
// absence (ORA-01924) that ADMIN could not confirm in DBA_ROLES.
var errUnconfirmed = errors.New("a dropped role's absence was inferred and not confirmed in DBA_ROLES")

// confirmAbsent reads DBA_ROLES as ADMIN, on its pinned session, for each
// role whose absence DropRun inferred from ORA-01924 (a role that exists
// but is not granted to the account reads the same to the account). It is
// true only when every one reads absent; it names a role that exists or
// whose read failed.
func (r *runner) confirmAbsent(roles []string) bool {
	for _, role := range roles {
		var n int
		err := r.admin.Conn.QueryRowContext(r.ctx, "SELECT COUNT(*) FROM dba_roles WHERE role = :1", strings.ToUpper(role)).Scan(&n)
		switch {
		case err != nil:
			r.say("FAILED: ADMIN could not read DBA_ROLES for the role %s (%v)", quoted(strings.ToLower(role)), r.describe("dba_roles", err))
			return false
		case n != 0:
			r.say("the role %s still exists (DBA_ROLES) though the account no longer holds it", quoted(strings.ToLower(role)))
			return false
		}
	}
	return true
}

// refusedOnly reports whether err carries ORA-01031 and no other code.
func refusedOnly(err error) bool {
	var oe *network.OracleError
	return errors.As(err, &oe) && oe.ErrCode == 1031
}

func (r *runner) readSessionLimit() {
	var v string
	err := r.acct.Conn.QueryRowContext(r.ctx, "SELECT limit FROM user_resource_limits WHERE resource_name = 'SESSIONS_PER_USER'").Scan(&v)
	if r.item("read the session limit", r.wrapErr("session limit", err)) {
		r.sessionLimit = &v
		r.say("session limit (SESSIONS_PER_USER): %s", v)
	}
}

func (r *runner) wrapErr(op string, err error) error {
	if err == nil {
		return nil
	}
	return r.describe(op, err)
}

// acceptance runs the acceptance step as am_test_admin: a throwaway run,
// recorded in the copy before its first CREATE, and dropped by DropRun.
func (r *runner) acceptance() (int, bool) {
	runID := storetest.NewRunID(time.Now())
	names, err := storetest.NewRunNames(runID, 0)
	if err != nil {
		return r.fail(exitFail, "%v", err), false
	}
	if err := mergeCopy(r.cfg.LocalDir, func(o map[string]any) {
		o["acceptance_run"] = runID
		o["acceptance_created"] = []string{}
	}); err != nil {
		return r.fail(exitFail, "write .local/test-db.json: %v", err), false
	}
	r.say("acceptance run %s: recorded", runID)
	// Each name whose CREATE returned nil is listed before the next CREATE; a
	// failed update stops the creation there.
	listed := []string{}
	adm := storetest.AdoptOracleCheck(r.acct, func(name string) error {
		next := append(append([]string{}, listed...), name)
		if err := mergeCopy(r.cfg.LocalDir, func(o map[string]any) { o["acceptance_created"] = next }); err != nil {
			return fmt.Errorf("could not list %s in .local/test-db.json: %w", name, err)
		}
		listed = next
		r.created = next
		return nil
	})
	if cerr := adm.CreateRun(r.ctx, names); !r.item("create the throwaway owner, runtime user and role", cerr) {
		return r.createFailed(adm, runID, cerr), false
	}
	r.ownerItems(names)
	r.runtimeItems(adm, names)
	inferred, err := storetest.DropRunInferred(r.ctx, adm, names)
	if err != nil && refusedOnly(err) {
		r.refused = true
		r.say("the drop of the acceptance run %s was refused; the record is kept. %s", quoted(runID), escalation(runID, r.created))
	}
	if err == nil && !r.confirmAbsent(inferred) {
		r.refused = true
		r.say("the drop of the acceptance run %s left a role whose absence ADMIN could not confirm; the record is kept. %s", quoted(runID), escalation(runID, r.created))
		r.keptRun = runID
		err = errUnconfirmed
	}
	if r.item("drop both users and the role (DropRun)", err) {
		r.recordDone = true
	}
	return 0, true
}

// createFailed rolls back only what this CreateRun created (a name that
// collided with an existing object is never created by this run, so never
// listed and never dropped). Both record keys are removed once that drop
// returned nil; otherwise the record keeps its confirmed list.
func (r *runner) createFailed(adm storetest.Admin, runID string, err error) int {
	created := storetest.RunNames{RunID: runID}
	var ce *storetest.CreateRunError
	if errors.As(err, &ce) {
		created = ce.Created
	}
	var derr error
	var inferred []string
	if created.Owner.Name != "" || created.Runtime.Name != "" || created.Role != "" || len(created.ExtraOwners) > 0 {
		inferred, derr = storetest.DropRunInferred(r.ctx, adm, created)
	}
	if derr == nil && !r.confirmAbsent(inferred) {
		derr = errUnconfirmed
		if mergeCopy(r.cfg.LocalDir, func(o map[string]any) { o["reset_as_admin"] = true }) == nil {
			r.say("what the acceptance run %s created left a role whose absence ADMIN could not confirm; the record is kept and reset_as_admin is now true. %s", quoted(runID), escalation(runID, r.created))
		} else {
			r.say("what the acceptance run %s created left a role whose absence ADMIN could not confirm; the record is kept. %s", quoted(runID), escalation(runID, r.created))
		}
	}
	collided := oraIs(err, 1920, 1921)
	if derr == nil {
		// The record lists only confirmed names, so both keys are removed once
		// those are dropped; a failed removal leaves the record for the next run.
		if clearRecord(r.cfg.LocalDir) == nil {
			r.recordDone = true
		}
	}
	if collided {
		msg := "a name of the acceptance run %s collided with an existing object (%s); only what this run created was dropped, and the existing object was left untouched"
		if derr != nil {
			msg += "; what this run created and could not drop stays in the record when it was listed, and a name whose list update and drop both failed is left to the stale-run sweep (by the time in its run id)"
		}
		return r.fail(exitFail, msg, quoted(runID), oraCode(err))
	}
	return r.fail(exitFail, "the acceptance step stopped")
}

func (r *runner) poolConfig(u storetest.RunUser, owner string) store.Config {
	return store.Config{Engine: dialect.Oracle, Connect: r.acct.Descriptor, WalletDir: r.acct.WalletDir,
		User: u.Name, Password: u.Password, Owner: owner, MaxOpenConns: 1, MaxIdleConns: 1}
}

// ownerItems: as the owner, on one session, a table whose row proves the
// quota given at creation, a VECTOR column, a CONTEXT index, the DDL lock
// timeout, a grant to the role, and the HNSW attempt.
func (r *runner) ownerItems(n storetest.RunNames) {
	pool, err := r.cfg.OpenPool(r.ctx, r.poolConfig(n.Owner, n.Owner.Name))
	if !r.item("log in as the owner", r.wrapErr("owner login", err)) {
		return
	}
	defer func() { _ = pool.Close() }()
	conn, err := pool.SQL().Conn(r.ctx)
	if !r.item("the owner's session", r.wrapErr("owner session", err)) {
		return
	}
	defer func() { _ = conn.Close() }()
	exec := func(name, stmt string) bool {
		_, err := conn.ExecContext(r.ctx, stmt)
		return r.item(name, r.wrapErr(name, err))
	}
	exec("ALTER SESSION SET DDL_LOCK_TIMEOUT = 30", "ALTER SESSION SET DDL_LOCK_TIMEOUT = 30")
	if !exec("a table", "CREATE TABLE probe (id NUMBER(16) NOT NULL, body VARCHAR2(200 BYTE))") {
		return
	}
	exec("a VECTOR column", "ALTER TABLE probe ADD (v VECTOR(3, FLOAT32))")
	exec("a row in the table (the quota given at creation)", "INSERT INTO probe (id, body, v) VALUES (1, 'probe', '[1,2,3]')")
	exec("a CONTEXT index", "CREATE INDEX probe_ctx ON probe (body) INDEXTYPE IS CTXSYS.CONTEXT")
	exec("a grant to the role", "GRANT SELECT ON probe TO \""+strings.ToUpper(n.Role)+"\"")
	// Only the vector pool's own codes mean that HNSW needs VECTOR_MEMORY_SIZE;
	// any other error is a FAILED item and leaves the key unset.
	needs := false
	_, err = conn.ExecContext(r.ctx, "CREATE VECTOR INDEX probe_hnsw ON probe (v) ORGANIZATION INMEMORY NEIGHBOR GRAPH DISTANCE COSINE")
	switch {
	case err == nil:
		r.say("HNSW index: created; hnsw_needs_vector_memory: false")
	case oraIs(err, 51961, 51962):
		needs = true
		r.say("HNSW index: not created (%s, no vector memory); hnsw_needs_vector_memory: true", oraCode(err))
	default:
		r.item("the HNSW index", r.describe("HNSW index", err))
		return
	}
	r.hnswNeeds = &needs
}

// runtimeItems: the runtime user reads the owner's table unqualified; the
// owner's ALL_USERS.CREATED; the runtime session found in GV$SESSION and
// killed. The pools are closed before the drop and before the account
// check's Close removes the snapshot they dial from.
func (r *runner) runtimeItems(adm storetest.Admin, n storetest.RunNames) {
	var created time.Time
	err := r.acct.Conn.QueryRowContext(r.ctx, "SELECT created FROM all_users WHERE username = :1", strings.ToUpper(n.Owner.Name)).Scan(&created)
	r.item("the owner's ALL_USERS.CREATED", r.wrapErr("all_users", err))

	pool, err := r.cfg.OpenPool(r.ctx, r.poolConfig(n.Runtime, n.Owner.Name))
	if !r.item("log in as the runtime user", r.wrapErr("runtime login", err)) {
		return
	}
	defer func() { _ = pool.Close() }()
	var count int64
	err = pool.SQL().QueryRowContext(r.ctx, "SELECT COUNT(*) FROM probe").Scan(&count)
	r.item("the runtime user reads the owner's table unqualified", r.wrapErr("runtime read", err))
	var sessions int64
	err = r.acct.Conn.QueryRowContext(r.ctx, "SELECT COUNT(*) FROM gv$session WHERE username = :1", strings.ToUpper(n.Runtime.Name)).Scan(&sessions)
	if err == nil && sessions == 0 {
		err = errors.New("no session found")
	}
	r.item("the runtime session found in GV$SESSION", r.wrapErr("gv$session", err))
	err = adm.KillSessions(r.ctx, n.Runtime.Name)
	if err != nil && refusedOnly(err) {
		// No escalation here: the final drop's outcome alone decides it.
		r.say("the kill of the runtime session was refused")
	}
	r.item("the runtime session killed as 'sid,serial#,@inst_id'", err)
}

// roles reads the account's own roles and, as ADMIN, DBA_ROLES; a role in
// ADMIN's listing that the account does not hold, of a name ParseRunName
// accepts, is reported with its operator step and is never dropped here.
func (r *runner) roles() {
	const pattern = `LIKE 'AMTEST\_%' ESCAPE '\'`
	own := map[string]bool{}
	ownErr := readNames(r.ctx, r.acct.Conn, "SELECT granted_role FROM user_role_privs WHERE granted_role "+pattern, func(s string) { own[s] = true })
	r.item("the account lists its own roles", r.wrapErr("user_role_privs", ownErr))
	var all []string
	err := readNames(r.ctx, r.admin.Conn, "SELECT role FROM dba_roles WHERE role "+pattern, func(s string) { all = append(all, s) })
	if err != nil {
		r.failed = true
		r.say("FAILED: ADMIN reads DBA_ROLES (%v)", r.describe("dba_roles", err))
		return
	}
	r.say("ADMIN reads DBA_ROLES: ok")
	// The account's own roles once more: a suite's role created between the
	// two reads is the account's own, never a leftover.
	if ownErr == nil {
		ownErr = readNames(r.ctx, r.acct.Conn, "SELECT granted_role FROM user_role_privs WHERE granted_role "+pattern, func(s string) { own[s] = true })
		r.item("the account lists its own roles again", r.wrapErr("user_role_privs", ownErr))
	}
	if ownErr != nil {
		return
	}
	r.dbaRolesOK = true
	for _, role := range all {
		if own[role] {
			continue
		}
		lc := strings.ToLower(role)
		id, suffix, _, ok := storetest.ParseRunName(lc)
		if !ok || suffix != "g" || id == r.keptRun {
			// The kept acceptance run's role is named once, with its
			// --acceptance step, never --run.
			continue
		}
		r.leftover = true
		r.say("leftover role %s (not the account's own): remove it as ADMIN, an explicit operator step: dbreset --engine oracle --run %s --as-admin", lc, id)
	}
}

// readLimits reads the profile's password limits, printed as returned
// (values such as 'UNLIMITED', 'DEFAULT' or '.0104' are never parsed).
func readLimits(ctx context.Context, conn *sql.Conn) ([]string, error) {
	rows, err := conn.QueryContext(ctx, "SELECT resource_name, limit FROM user_password_limits")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var lines []string
	for rows.Next() {
		var name, limit sql.NullString
		if err := rows.Scan(&name, &limit); err != nil {
			return nil, err
		}
		lines = append(lines, name.String+" = "+limit.String)
	}
	return lines, rows.Err()
}

func readNames(ctx context.Context, conn *sql.Conn, q string, fn func(string)) error {
	rows, err := conn.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return err
		}
		fn(s)
	}
	return rows.Err()
}

// adminRecord prints the read-only items of the gate's record for ADMIN:
// its profile and that profile's password limits, printed as returned.
func (r *runner) adminRecord() {
	var profile string
	err := r.admin.Conn.QueryRowContext(r.ctx, "SELECT profile FROM dba_users WHERE username = 'ADMIN'").Scan(&profile)
	if r.item("ADMIN's profile", r.wrapErr("profile", err)) {
		r.say("ADMIN profile: %s", profile)
	}
	lines, err := readLimits(r.ctx, r.admin.Conn)
	if r.item("ADMIN's password limits", r.wrapErr("password limits", err)) {
		for _, l := range lines {
			r.say("ADMIN password limit %s", l)
		}
	}
}

// endMerge writes this run's keys. On the first-run path a key the run did
// not derive is removed; reset_as_admin is written only when this run
// decided it.
func (r *runner) endMerge() error {
	return mergeCopy(r.cfg.LocalDir, func(o map[string]any) {
		if r.firstRun {
			for _, k := range taskKeys {
				// The acceptance record's two keys live and die together.
				if k != "acceptance_run" && k != "acceptance_created" {
					delete(o, k)
				}
			}
		}
		o["admin_user"] = accountName
		o["identity_attr"] = r.acct.IdentityAttr
		o["identity_value"] = r.acct.IdentityValue
		o["cloud_identity_checked"] = r.acct.CloudIDChecked
		o["connector"] = connectorKind
		o["account_adb_ocid"] = r.t.AdbOCID
		if r.sessionLimit != nil {
			o["session_limit"] = *r.sessionLimit
		}
		if r.hnswNeeds != nil {
			o["hnsw_needs_vector_memory"] = *r.hnswNeeds
		}
		switch {
		case r.refused || r.leftover:
			o["reset_as_admin"] = true
		case r.dbaRolesOK:
			o["reset_as_admin"] = false
		}
		if r.recordDone {
			delete(o, "acceptance_run")
			delete(o, "acceptance_created")
		}
	})
}

// mergeCopy edits the copy's oracle object under .local/test-db.json.lock
// (shared with the provisioning script and scripts/dev-db.sh), keeping every
// other key, and publishes it through an exclusive temporary file in .local/.
// A symlinked file or directory is refused.
func mergeCopy(localDir string, edit func(o map[string]any)) error {
	lock := filepath.Join(localDir, "test-db.json.lock")
	deadline := time.Now().Add(10 * time.Second)
	for os.Mkdir(lock, 0o700) != nil {
		if time.Now().After(deadline) {
			return fmt.Errorf("another run holds the lock %s (if none is running, remove that directory)", lock)
		}
		time.Sleep(200 * time.Millisecond)
	}
	defer func() { _ = os.Remove(lock) }()
	top, oraw, err := storetest.ReadCopy(localDir)
	if err != nil {
		return err
	}
	o := map[string]any{}
	for k, v := range oraw {
		var x any
		if err := json.Unmarshal(v, &x); err != nil {
			return err
		}
		o[k] = x
	}
	edit(o)
	raw, err := json.Marshal(o)
	if err != nil {
		return err
	}
	top["oracle"] = raw
	out, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(localDir, ".test-db.json.")
	if err != nil {
		return fmt.Errorf("could not create a temporary file in %s", localDir)
	}
	tmp := f.Name()
	_, err = f.Write(append(out, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(localDir, "test-db.json"))
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
