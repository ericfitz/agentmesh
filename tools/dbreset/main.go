// Command dbreset drops test runs (the amtest_ users, roles and Postgres
// schemas the store harness creates) from a test database:
//
//	go run ./tools/dbreset --engine <postgres|oracle> (--run <run id> | --stale | --acceptance <run id>) [--as-admin]
//
// --run drops one run, --stale every run whose id encodes a time more than
// storetest.StaleAfter ago, and --acceptance (Oracle only) exactly the names
// listed in the acceptance record of .local/test-db.json for that run id.
// Every drop goes through the admin's DropRun after its identity check. It
// logs in as the test account, except with --as-admin (Oracle only, and only
// while the copy holds reset_as_admin: true), which logs in once as ADMIN
// with AGENTMESH_TEST_ADB_ADMIN_PW. Exit statuses: 0 done, 2 a refused
// command line, 3 ADMIN's connection failed before any login was answered,
// 4 any other failure, 6 ADMIN's login was refused as a wrong password, 7
// ADMIN is locked or its password has expired or expires soon. Under go run
// the shell sees 1 and go's line "exit status N"; the operator acts on the
// step the tool printed.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sijms/go-ora/v2/network"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Exit statuses.
const (
	exitOK          = 0
	exitUsage       = 2 // a refused command line; nothing was read from a database
	exitConn        = 3 // ADMIN's connection failed before any login was answered
	exitFail        = 4 // any other failure
	exitAdminPW     = 6 // ADMIN's login refused as a wrong password (ORA-01017)
	exitAdminLocked = 7 // ADMIN locked, or its password expired or about to (ORA-28000/28001/28002, EXPIRED)
)

// runTimeout bounds one run of the tool.
const runTimeout = 10 * time.Minute

// adminKey is the variable, and the key file's name, of ADMIN's password.
const adminKey = "AGENTMESH_TEST_ADB_ADMIN_PW" //nolint:gosec // a variable name, not a credential

// Config is one run's inputs. AdminConnector makes ADMIN's connector for a
// wallet snapshot and descriptor (the tests' seam); the tool's own Dialer
// wraps it in storetest.OnceConnector. OpenAdmin makes the account's admin.
type Config struct {
	WorkDir, KeysDir string
	AdminPW          secret.String
	AdminConnector   storetest.ConnectorFactory
	OpenAdmin        func(e dialect.Engine) (storetest.Admin, func() error, error)
	// OpenOracleAccount makes the account's Oracle admin over a target
	// loaded once (--acceptance), never reloaded.
	OpenOracleAccount func(t storetest.OracleTarget) (storetest.Admin, func() error, error)
	Now               func() time.Time
	Out, Err          io.Writer

	// afterRecord, in tests, runs after the record and the target are read.
	afterRecord func()
}

func main() {
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "dbreset:", err)
		os.Exit(exitFail)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "dbreset: the home directory:", err)
		os.Exit(exitFail)
	}
	pw := secret.New(os.Getenv(adminKey))
	cfg := Config{
		WorkDir: wd, KeysDir: filepath.Join(home, ".keys"), AdminPW: pw,
		AdminConnector: storetest.OraConnectorFactory("ADMIN", pw),
		OpenAdmin: func(e dialect.Engine) (storetest.Admin, func() error, error) {
			return storetest.OpenAdmin(os.Getenv, wd, e)
		},
		OpenOracleAccount: func(t storetest.OracleTarget) (storetest.Admin, func() error, error) {
			return storetest.OpenOracleAdminFor(os.Getenv, wd, t)
		},
		Now: time.Now, Out: os.Stdout, Err: os.Stderr,
	}
	// The whole run is bounded (a lock wait or a hung statement ends with it);
	// a signal cancels it sooner.
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	code := runMain(ctx, os.Args[1:], cfg)
	stop()
	cancel()
	os.Exit(code)
}

type options struct {
	engine     dialect.Engine
	run        string
	stale      bool
	acceptance string
	asAdmin    bool
}

const accepted = "accepted: --engine <postgres|oracle> (--run <run id> | --stale | --acceptance <run id>) [--as-admin]"

func usage(cfg Config, format string, args ...any) int {
	_, _ = fmt.Fprintf(cfg.Err, "dbreset: "+format+" ("+accepted+")\n", args...)
	return exitUsage
}

// parseArgs reads the command line; anything it does not know is refused by
// name with status 2.
func parseArgs(args []string, cfg Config) (options, int) {
	var o options
	seen := map[string]bool{}
	for len(args) > 0 {
		flag := args[0]
		if seen[flag] {
			return o, usage(cfg, "%s is given twice", flag)
		}
		seen[flag] = true
		switch flag {
		case "--stale":
			o.stale = true
			args = args[1:]
			continue
		case "--as-admin":
			o.asAdmin = true
			args = args[1:]
			continue
		case "--engine", "--run", "--acceptance":
		default:
			return o, usage(cfg, "unknown argument %s", strconv.Quote(flag))
		}
		if len(args) < 2 || args[1] == "" || strings.HasPrefix(args[1], "--") {
			return o, usage(cfg, "%s needs a value", flag)
		}
		v := args[1]
		args = args[2:]
		switch flag {
		case "--engine":
			o.engine = dialect.Engine(v)
			if !o.engine.Valid() {
				return o, usage(cfg, "unknown engine %s", strconv.Quote(v))
			}
		case "--run", "--acceptance":
			if !validRunID(v) {
				return o, usage(cfg, "%s %s is not a run id", flag, strconv.Quote(v))
			}
			if flag == "--run" {
				o.run = v
			} else {
				o.acceptance = v
			}
		}
	}
	modes := 0
	for _, on := range []bool{o.run != "", o.stale, o.acceptance != ""} {
		if on {
			modes++
		}
	}
	switch {
	case o.engine == "":
		return o, usage(cfg, "--engine is required")
	case modes == 0:
		return o, usage(cfg, "give one of --run, --stale and --acceptance")
	case modes > 1:
		return o, usage(cfg, "give only one of --run, --stale and --acceptance")
	case o.engine != dialect.Oracle && o.acceptance != "":
		return o, usage(cfg, "--acceptance is for --engine oracle only")
	case o.engine != dialect.Oracle && o.asAdmin:
		return o, usage(cfg, "--as-admin is for --engine oracle only")
	}
	return o, 0
}

func validRunID(id string) bool {
	got, suffix, _, ok := storetest.ParseRunName(storetest.RunName(id, "o"))
	return ok && got == id && suffix == "o"
}

// checkAsAdmin refuses --as-admin unless the copy holds reset_as_admin: true.
func checkAsAdmin(localDir string, cfg Config) int {
	_, o, err := storetest.ReadCopy(localDir)
	if err != nil {
		return usage(cfg, "--as-admin: %v", err)
	}
	if b, err := storetest.CopyBool(o, "reset_as_admin"); err != nil || !b {
		return usage(cfg, "--as-admin is refused: .local/test-db.json does not hold oracle.reset_as_admin: true (only the provisioning script sets it)")
	}
	return 0
}

type runner struct {
	ctx   context.Context
	cfg   Config
	o     options
	local string
	// tc is ADMIN's one check (--as-admin); closers run at the end of the run.
	tc      storetest.TargetCheck
	closers []func() error
}

func runMain(ctx context.Context, args []string, cfg Config) int {
	o, code := parseArgs(args, cfg)
	if code != 0 {
		return code
	}
	r := &runner{ctx: ctx, cfg: cfg, o: o}
	if o.asAdmin || o.acceptance != "" {
		local, err := storetest.FindLocalDir(cfg.WorkDir)
		if err != nil {
			return r.fail(exitFail, "%v", err)
		}
		r.local = local
	}
	if o.asAdmin {
		if code := checkAsAdmin(r.local, cfg); code != 0 {
			return code
		}
	}
	defer func() {
		for _, c := range r.closers {
			_ = c()
		}
	}()
	if o.acceptance != "" {
		return r.acceptance()
	}
	return r.reset()
}

func (r *runner) say(format string, args ...any) {
	_, _ = fmt.Fprintf(r.cfg.Out, "dbreset: "+format+"\n", args...)
}

func (r *runner) fail(code int, format string, args ...any) int {
	_, _ = fmt.Fprintf(r.cfg.Err, "dbreset: "+format+"\n", args...)
	return code
}

// admin returns the admin of the run: ADMIN over its one checked session
// (--as-admin), or the account's admin, unchecked. t, when given, is the
// target loaded once by the caller; it is used and never reloaded.
func (r *runner) admin(t *storetest.OracleTarget) (a storetest.Admin, inner storetest.Admin, code int) {
	if r.o.asAdmin {
		if code := r.adminLogin(t); code != 0 {
			return nil, nil, code
		}
		inner := storetest.AdoptOracleAdminCheck(r.tc)
		return &checkedOnce{Admin: inner}, inner, 0
	}
	var closeFn func() error
	var err error
	if t != nil {
		a, closeFn, err = r.cfg.OpenOracleAccount(*t)
	} else {
		a, closeFn, err = r.cfg.OpenAdmin(r.o.engine)
	}
	if err != nil {
		return nil, nil, r.fail(exitFail, "%v", err)
	}
	r.closers = append(r.closers, closeFn)
	return a, a, 0
}

// checkedOnce is ADMIN's admin for Reset: its identity was checked by the
// run's one CheckTarget, so the first CheckIdentity passes without a
// statement; any later one refuses (a lost session is never replaced: the
// run fails, and the next run is the next login).
type checkedOnce struct {
	storetest.Admin
	used bool
}

func (c *checkedOnce) CheckIdentity(context.Context) error {
	if c.used {
		return errors.New("ADMIN's session cannot be checked again in this run (one login per run); run the same command again")
	}
	c.used = true
	return nil
}

func (r *runner) reset() int {
	a, _, code := r.admin(nil)
	if code != 0 {
		return code
	}
	opts := storetest.ResetOptions{RunID: r.o.run, Stale: r.o.stale}
	if r.o.stale {
		opts.Now = r.cfg.Now()
	}
	res, err := storetest.Reset(r.ctx, a, opts)
	if err != nil {
		return r.fail(exitFail, "%s reset failed: %v", r.o.engine, err)
	}
	if len(res.Users)+len(res.Roles)+len(res.Schemas) == 0 {
		r.say("%s: no run to drop", r.o.engine)
		return exitOK
	}
	r.say("%s: dropped users %s; roles %s; schemas %s", r.o.engine, list(res.Users), list(res.Roles), list(res.Schemas))
	return exitOK
}

func list(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// record is the acceptance record, and the target, as read once under the
// copy's lock.
type record struct {
	run          string
	hasRun       bool
	listRaw      json.RawMessage
	hasList      bool
	accountAdb   string
	resetAsAdmin bool
	t            storetest.OracleTarget
	tErr         error
}

func (r *runner) readRecord() (record, error) {
	var rec record
	err := storetest.WithCopyLock(r.local, func() error {
		_, o, err := storetest.ReadCopy(r.local)
		if err != nil {
			return err
		}
		_, rec.hasRun = o["acceptance_run"]
		if rec.run, err = storetest.CopyString(o, "acceptance_run"); err != nil {
			return err
		}
		rec.listRaw, rec.hasList = o["acceptance_created"]
		if rec.resetAsAdmin, err = storetest.CopyBool(o, "reset_as_admin"); err != nil {
			return err
		}
		if rec.accountAdb, err = storetest.CopyString(o, "account_adb_ocid"); err != nil {
			return err
		}
		// The one load of the target, beside the record it validates.
		rec.t, rec.tErr = storetest.LoadOracleTarget(r.cfg.KeysDir, r.local)
		return nil
	})
	return rec, err
}

// acceptance drops exactly the names listed in the acceptance record of the
// run id on the command line, then removes the record. The record and the
// target are read once; the same target serves the record's check, the
// login and the identity check.
func (r *runner) acceptance() int {
	id := r.o.acceptance
	rec, err := r.readRecord()
	if err != nil {
		return r.fail(exitFail, "%v", err)
	}
	const nothing = "; nothing was killed or dropped"
	switch {
	case !rec.hasRun && !rec.hasList:
		r.say("no acceptance record in .local/test-db.json: the run was already finished; nothing to do")
		return exitOK
	case !rec.hasRun:
		return r.fail(exitFail, "oracle.acceptance_created in .local/test-db.json has no acceptance_run beside it (the two keys live together)"+nothing)
	case rec.run != id:
		return r.fail(exitFail, "oracle.acceptance_run in .local/test-db.json is %s, not %s: the command is for another run's record"+nothing, strconv.Quote(rec.run), strconv.Quote(id))
	case !rec.hasList:
		return r.fail(exitFail, "oracle.acceptance_created is missing beside acceptance_run in .local/test-db.json (the two keys live together)"+nothing)
	}
	var listed []string
	if string(rec.listRaw) == "null" || json.Unmarshal(rec.listRaw, &listed) != nil {
		return r.fail(exitFail, "oracle.acceptance_created in .local/test-db.json is not a list of names"+nothing)
	}
	names, ok := storetest.ListedNames(id, listed)
	if !ok {
		return r.fail(exitFail, "oracle.acceptance_created in .local/test-db.json holds a name that is not a run name of %s with the suffix o, u or g"+nothing, id)
	}
	if rec.tErr != nil {
		return r.fail(exitFail, "%v", rec.tErr)
	}
	if rec.accountAdb == "" || rec.accountAdb != rec.t.AdbOCID {
		return r.fail(exitFail, "oracle.account_adb_ocid in .local/test-db.json is not the binding's adb_ocid: the record is another database's"+nothing)
	}
	if r.o.asAdmin && !rec.resetAsAdmin {
		return r.fail(exitFail, "oracle.reset_as_admin in .local/test-db.json is no longer true"+nothing)
	}
	if r.cfg.afterRecord != nil {
		r.cfg.afterRecord()
	}
	if code := r.dropListed(names, rec.t); code != 0 {
		return code
	}
	return r.removeRecord(id, listed, rec.accountAdb)
}

// removeRecord removes both keys only when the record is still the one read
// at the start: the same run id, the same list and the same database.
func (r *runner) removeRecord(id string, listed []string, accountAdb string) int {
	var removed, gone bool
	err := storetest.MergeCopy(r.local, func(o map[string]any) {
		_, hasRun := o["acceptance_run"]
		_, hasList := o["acceptance_created"]
		if !hasRun && !hasList {
			gone = true
			return
		}
		run, _ := o["acceptance_run"].(string)
		adb, _ := o["account_adb_ocid"].(string)
		if run != id || adb != accountAdb || !sameList(o["acceptance_created"], listed) {
			return
		}
		delete(o, "acceptance_run")
		delete(o, "acceptance_created")
		removed = true
	})
	switch {
	case err != nil:
		return r.fail(exitFail, "write .local/test-db.json: %v", err)
	case gone:
		r.say("acceptance run %s: its %d listed names are gone; the record was already removed by another reset", id, len(listed))
		return exitOK
	case !removed:
		return r.fail(exitFail, "the listed names of %s are gone, but the acceptance record changed during the reset; it was left as it is: run the command again", id)
	}
	r.say("acceptance run %s: its %d listed names are gone; the record is removed", id, len(listed))
	return exitOK
}

// sameList reports whether v (a decoded JSON value) is exactly the list want.
func sameList(v any, want []string) bool {
	got, ok := v.([]any)
	if !ok || len(got) != len(want) {
		return false
	}
	for i, x := range got {
		if s, ok := x.(string); !ok || s != want[i] {
			return false
		}
	}
	return true
}

// dropListed checks the identity of t on the admin's pinned session (also
// for an empty list, as every reset does) and drops exactly names through
// DropRun on that session.
func (r *runner) dropListed(names storetest.RunNames, t storetest.OracleTarget) int {
	a, inner, code := r.admin(&t)
	if code != 0 {
		return code
	}
	if err := a.CheckIdentity(r.ctx); err != nil {
		return r.fail(exitFail, "oracle identity check: %v; the record is kept", err)
	}
	if names.Owner.Name == "" && names.Runtime.Name == "" && names.Role == "" {
		return 0
	}
	inferred, err := storetest.DropRunInferred(r.ctx, inner, names)
	if err != nil {
		return r.fail(exitFail, "the drop of the listed names failed: %v; the record is kept", err)
	}
	if len(inferred) == 0 {
		return 0
	}
	if !r.o.asAdmin {
		return r.fail(exitFail, "the role %s answered ORA-01924 and the account no longer holds it: its absence is inferred, not seen; the record is kept. Confirm it as ADMIN: dbreset --engine oracle --acceptance %s --as-admin", strings.Join(inferred, ", "), names.RunID)
	}
	for _, role := range inferred {
		var n int
		err := r.tc.Conn.QueryRowContext(r.ctx, "SELECT COUNT(*) FROM dba_roles WHERE role = :1", strings.ToUpper(role)).Scan(&n)
		switch {
		case err != nil:
			return r.fail(exitFail, "ADMIN could not read DBA_ROLES for the role %s (%v); the record is kept", role, storetest.DescribeError("dba_roles", err))
		case n != 0:
			return r.fail(exitFail, "the role %s still exists (DBA_ROLES); the record is kept", role)
		}
	}
	return 0
}

// adminLogin is ADMIN's one login of the run: CheckTarget over the tool's
// Dialer (the connector wrapped in OnceConnector), then the session's status
// read, before any other statement.
func (r *runner) adminLogin(given *storetest.OracleTarget) int {
	if r.cfg.AdminPW.IsZero() {
		return r.fail(exitFail, "%s is not set (run through scripts/with-keys.sh %s -- ...); nothing was dialed", adminKey, adminKey)
	}
	var t storetest.OracleTarget
	if given != nil {
		t = *given
	} else {
		var err error
		if t, err = storetest.LoadOracleTarget(r.cfg.KeysDir, r.local); err != nil {
			return r.fail(exitFail, "%v", err)
		}
	}
	dialed := false
	dial := func(_ context.Context, walletDir, descriptor string) (*sql.DB, error) {
		if dialed {
			return nil, errors.New("dbreset: a second dial as ADMIN was refused (one login per run)")
		}
		dialed = true
		c, err := r.cfg.AdminConnector(walletDir, descriptor)
		if err != nil {
			return nil, err
		}
		return sql.OpenDB(storetest.OnceConnector(c)), nil
	}
	tc, err := storetest.CheckTarget(r.ctx, t, t.Connect, dial)
	if err != nil {
		return r.adminDialFailed(err)
	}
	r.tc = tc
	r.closers = append(r.closers, tc.Close)
	var status string
	err = tc.Conn.QueryRowContext(r.ctx, "SELECT account_status FROM user_users").Scan(&status)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return r.fail(exitFail, "ADMIN's status read (USER_USERS) returned no row; nothing was dropped")
	case err != nil:
		return r.fail(exitFail, "ADMIN's status read (USER_USERS) failed: %v; nothing was dropped", storetest.DescribeError("read USER_USERS", err))
	case strings.Contains(status, "EXPIRED"):
		r.fail(exitAdminLocked, "ADMIN's password has expired (account status %s); nothing was dropped", quoted(status))
		return r.step(exitAdminLocked)
	case status != "OPEN" && status != "OPEN & IN ROLLOVER":
		return r.fail(exitFail, "ADMIN's account status is %s, neither OPEN nor OPEN & IN ROLLOVER; nothing was dropped", quoted(status))
	}
	return 0
}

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
		return r.fail(exitFail, "ADMIN's target check: %v; nothing was dropped", err)
	}
	switch storetest.AdminLoginStatus(err) {
	case exitAdminPW:
		r.fail(exitAdminPW, "ADMIN's login was refused as a wrong password (ORA-01017); nothing was dropped")
		return r.step(exitAdminPW)
	case exitAdminLocked:
		r.fail(exitAdminLocked, "ADMIN's login was refused (%s): ADMIN is locked, or its password has expired or expires soon; nothing was dropped", oraCode(err))
		return r.step(exitAdminLocked)
	}
	const caution = "one login attempt may have counted against ADMIN, since the password may have gone out: do not repeat the run freely"
	if r.ctx.Err() != nil {
		return r.fail(exitFail, "the run was interrupted during ADMIN's login; nothing was dropped; "+caution)
	}
	if storetest.NoLoginAnswered(err) {
		return r.fail(exitConn, "the connection as ADMIN failed before any login was answered (network, TLS, wallet or listener; %s); nothing was dropped; "+caution, oraCode(err))
	}
	return r.fail(exitFail, "ADMIN's login was refused with %s; nothing was dropped", oraCode(err))
}

func oraCode(err error) string {
	var oe *network.OracleError
	if errors.As(err, &oe) {
		return fmt.Sprintf("ORA-%05d", oe.ErrCode)
	}
	return "no database code"
}

// The operator steps of statuses 6 and 7, in the provisioning script's words
// (TestSteps_MatchScript pins them), each ending with this command again.
func ocidCheck(keysDir string) string {
	return "in the OCI console, open the database whose OCID equals adb_ocid in " + filepath.Join(keysDir, storetest.BindingFile) +
		", comparing the two yourself on this machine; if they differ, change nothing, in the console or in any file"
}

func newPasswordStep(keysDir string) string {
	return "set a new ADMIN password in the console (this also unlocks ADMIN); generate it yourself, in your own terminal, never in or by an agent's session, in the generator's form: 24 letters and digits, with an upper-case letter, a lower-case letter and a digit, and without \"admin\"; before the next run, write it into " +
		filepath.Join(keysDir, adminKey) + " yourself, in an editor in your own terminal, not with a shell command and not from an agent's session; keep the file's one line, export " +
		adminKey + "='<password>', and its mode 600; check afterwards that the editor left no backup or swap file in " + keysDir +
		"; never paste the password into a chat or an agent's prompt; no tool writes this file"
}

const again = "Then run the same dbreset command again."

func (r *runner) step(code int) int {
	k := r.cfg.KeysDir
	first := strings.ToUpper(ocidCheck(k)[:1]) + ocidCheck(k)[1:]
	var s string
	switch code {
	case exitAdminPW:
		s = first + ". Then set ADMIN's password there to the value already in " + filepath.Join(k, adminKey) +
			" (the password change also unlocks ADMIN). No tool rewrites the key file; read the value from the file yourself and never paste it into a chat or an agent's prompt. If the console refuses that value, as it refuses a recent password, take this step instead: " +
			newPasswordStep(k) + ". " + again
	default:
		s = first + ". Then " + newPasswordStep(k) + ". The database is kept: change nothing else. " + again
	}
	_, _ = fmt.Fprintln(r.cfg.Err, "dbreset: step: "+s)
	return code
}
