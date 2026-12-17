package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sijms/go-ora/v2/network"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Synthetic values only: no id here is shaped like a real OCID.
const (
	tAdb      = "fake_adb_61"
	tAlias    = "fakedb1_tp"
	tAdminPW  = "Zq8Lr2Mx7Np4Ks1Vt6Wy3Hb0" //nolint:gosec // a synthetic test password
	tAcctPW   = "4b3Cd5Ef7Gh9Ij2Kl4Mn6Pq8" //nolint:gosec // a synthetic test password
	tAcct     = "AM_TEST_ADMIN"
	tAdmin    = "ADMIN"
	tns       = "fakedb1_tp = (description=(address=(protocol=tcps)(port=1522)(host=tp.example.test))(connect_data=(service_name=fake_tp.example.test)))\n"
	runPrefix = "AMTEST_"
)

// ---- the fake database ------------------------------------------------

type rule struct {
	login, frag string
	errs        []error
}

type rec struct{ login, q string }

// fakeOra is a small stateful stand-in for the ADB: users, roles, live
// sessions, and every statement each login sent, in order.
type fakeOra struct {
	mu        sync.Mutex
	users     map[string]bool
	roles     map[string]string // role -> creator login
	sessions  map[string]int
	cloudID   any
	attrs     [3]string
	status    []driver.Value // the USER_USERS row; nil means no row
	connects  map[string]int
	dials     int // the account Dialer's calls
	factory   int // the ADMIN connector factory's calls
	loginErrs map[string][]error
	rules     []rule
	log       []rec
	lostAfter map[string]string // login -> fragment after which that session answers ORA-03113
	onStmt    func(login, q string)
	hnswErr   error
	lastGv    string
	// role1924 answers the account's DROP ROLE of a role it did not create,
	// or of an absent role, with ORA-01924, as the ADB does.
	role1924 bool
}

func newFakeOra() *fakeOra {
	return &fakeOra{
		users: map[string]bool{}, roles: map[string]string{}, sessions: map[string]int{},
		attrs:    [3]string{"FAKEDB1", "x_fakedb1", "FAKEDB1"},
		status:   []driver.Value{"OPEN", time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)},
		connects: map[string]int{}, loginErrs: map[string][]error{}, lostAfter: map[string]string{},
	}
}

func (db *fakeOra) addRule(login, frag string, errs ...error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.rules = append(db.rules, rule{login, frag, errs})
}

func (db *fakeOra) stmts(login string) []string {
	db.mu.Lock()
	defer db.mu.Unlock()
	var out []string
	for _, r := range db.log {
		if login == "" || r.login == login {
			out = append(out, r.q)
		}
	}
	return out
}

func (db *fakeOra) logCopy() []rec {
	db.mu.Lock()
	defer db.mu.Unlock()
	return append([]rec(nil), db.log...)
}

type fakeConnector struct {
	db    *fakeOra
	login string
}

func (c *fakeConnector) Driver() driver.Driver { return fakeDriver{} }

func (c *fakeConnector) Connect(context.Context) (driver.Conn, error) {
	db := c.db
	db.mu.Lock()
	defer db.mu.Unlock()
	db.connects[c.login]++
	if errs := db.loginErrs[c.login]; len(errs) > 0 {
		e := errs[0]
		db.loginErrs[c.login] = errs[1:]
		if e != nil {
			return nil, e
		}
	}
	if c.login != tAdmin && !db.users[c.login] {
		return nil, network.NewOracleError(1017)
	}
	db.sessions[c.login]++
	return &fakeConn{db: db, login: c.login}, nil
}

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("fake: use the connector")
}

type fakeConn struct {
	db     *fakeOra
	login  string
	lost   bool
	closed bool
}

func (c *fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("fake: no prepare") }
func (c *fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("fake: no transactions") }
func (c *fakeConn) Close() error {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	if !c.closed && c.db.sessions[c.login] > 0 {
		c.db.sessions[c.login]--
	}
	c.closed = true
	return nil
}

func (c *fakeConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if _, err := c.handle(q, args); err != nil {
		return nil, err
	}
	return driver.RowsAffected(0), nil
}

func (c *fakeConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.handle(q, args)
	if err != nil {
		return nil, err
	}
	return &fakeRows{vals: rows}, nil
}

var (
	reCreateUser = regexp.MustCompile(`^CREATE USER "?([A-Za-z0-9_]+)"?`)
	reDropUser   = regexp.MustCompile(`^DROP USER "?([A-Za-z0-9_]+)"?`)
	reCreateRole = regexp.MustCompile(`^CREATE ROLE "?([A-Za-z0-9_]+)"?`)
	reDropRole   = regexp.MustCompile(`^DROP ROLE "?([A-Za-z0-9_]+)"?`)
)

func (c *fakeConn) handle(q string, args []driver.NamedValue) ([][]driver.Value, error) {
	db := c.db
	if db.onStmt != nil {
		db.onStmt(c.login, q)
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if c.lost {
		return nil, network.NewOracleError(3113)
	}
	db.log = append(db.log, rec{c.login, q})
	for i := range db.rules {
		r := &db.rules[i]
		if (r.login == "" || r.login == c.login) && strings.Contains(q, r.frag) && len(r.errs) > 0 {
			e := r.errs[0]
			if len(r.errs) > 1 {
				r.errs = r.errs[1:]
			}
			if errors.As(e, new(echoErr)) {
				return nil, fmt.Errorf("driver: failed near %s", q)
			}
			if e != nil {
				return nil, e
			}
		}
	}
	defer func() {
		if f, ok := db.lostAfter[c.login]; ok && strings.Contains(q, f) {
			c.lost = true
			delete(db.lostAfter, c.login)
		}
	}()
	arg := func() string {
		if len(args) > 0 {
			s, _ := args[0].Value.(string)
			return s
		}
		return ""
	}
	switch {
	case strings.Contains(q, "v$pdbs"):
		if db.cloudID == nil {
			return nil, nil
		}
		return [][]driver.Value{{db.cloudID}}, nil
	case strings.Contains(q, "SYS_CONTEXT"):
		return [][]driver.Value{{db.attrs[0], db.attrs[1], db.attrs[2]}}, nil
	case strings.Contains(q, "FROM user_users"):
		if db.status == nil {
			return nil, nil
		}
		return [][]driver.Value{db.status}, nil
	case strings.Contains(q, "FROM dba_users WHERE username = 'AM_TEST_ADMIN'"):
		n := int64(0)
		if db.users[tAcct] {
			n = 1
		}
		return [][]driver.Value{{n}}, nil
	case strings.Contains(q, "FROM dba_users WHERE username = 'ADMIN'"):
		return [][]driver.Value{{"DEFAULT"}}, nil
	case strings.Contains(q, "user_password_limits"):
		return [][]driver.Value{{"FAILED_LOGIN_ATTEMPTS", "10"}, {"PASSWORD_LIFE_TIME", "UNLIMITED"}, {"PASSWORD_GRACE_TIME", ".0104"}}, nil
	case strings.Contains(q, "user_resource_limits"):
		return [][]driver.Value{{"UNLIMITED"}}, nil
	case reCreateUser.MatchString(q):
		n := strings.ToUpper(reCreateUser.FindStringSubmatch(q)[1])
		if db.users[n] || db.roles[n] != "" {
			return nil, network.NewOracleError(1920)
		}
		db.users[n] = true
	case reDropUser.MatchString(q):
		n := strings.ToUpper(reDropUser.FindStringSubmatch(q)[1])
		if !db.users[n] {
			return nil, network.NewOracleError(1918)
		}
		delete(db.users, n)
		delete(db.sessions, n)
	case reCreateRole.MatchString(q):
		n := strings.ToUpper(reCreateRole.FindStringSubmatch(q)[1])
		if db.users[n] || db.roles[n] != "" {
			return nil, network.NewOracleError(1921)
		}
		db.roles[n] = c.login
	case reDropRole.MatchString(q):
		n := strings.ToUpper(reDropRole.FindStringSubmatch(q)[1])
		if db.role1924 && c.login == tAcct && db.roles[n] != tAcct {
			return nil, network.NewOracleError(1924)
		}
		if db.roles[n] == "" {
			return nil, network.NewOracleError(1919)
		}
		delete(db.roles, n)
	case strings.Contains(q, "FROM gv$session") && strings.Contains(q, "COUNT"):
		return [][]driver.Value{{int64(db.sessions[arg()])}}, nil
	case strings.Contains(q, "FROM gv$session"):
		db.lastGv = arg()
		var rows [][]driver.Value
		for i := range db.sessions[arg()] {
			rows = append(rows, []driver.Value{int64(10 + i), int64(100 + i), int64(1)})
		}
		return rows, nil
	case strings.Contains(q, "KILL SESSION"):
		if db.sessions[db.lastGv] > 0 {
			db.sessions[db.lastGv]--
		}
	case strings.Contains(q, "FROM dba_roles WHERE role = :1"):
		if c.login != tAdmin {
			return nil, network.NewOracleError(942)
		}
		n := int64(0)
		if db.roles[arg()] != "" {
			n = 1
		}
		return [][]driver.Value{{n}}, nil
	case strings.Contains(q, "FROM dba_roles"):
		var rows [][]driver.Value
		for _, r := range sortedKeys(db.roles) {
			if strings.HasPrefix(r, runPrefix) {
				rows = append(rows, []driver.Value{r})
			}
		}
		return rows, nil
	case strings.Contains(q, "FROM user_role_privs"):
		var rows [][]driver.Value
		for _, r := range sortedKeys(db.roles) {
			if db.roles[r] == c.login && strings.HasPrefix(r, runPrefix) && (len(args) == 0 || arg() == r) {
				rows = append(rows, []driver.Value{r})
			}
		}
		return rows, nil
	case strings.Contains(q, "FROM all_users"):
		return [][]driver.Value{{time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)}}, nil
	case strings.Contains(q, "CREATE VECTOR INDEX"):
		if db.hnswErr != nil {
			return nil, db.hnswErr
		}
	case strings.Contains(q, "SELECT COUNT(*) FROM probe"):
		return [][]driver.Value{{int64(1)}}, nil
	}
	return nil, nil
}

func sortedKeys(m map[string]string) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

type fakeRows struct {
	vals [][]driver.Value
	i    int
}

func (r *fakeRows) Columns() []string {
	n := 1
	if len(r.vals) > 0 {
		n = len(r.vals[0])
	}
	cols := make([]string, n)
	for i := range cols {
		cols[i] = fmt.Sprintf("c%d", i)
	}
	return cols
}
func (r *fakeRows) Close() error { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.i >= len(r.vals) {
		return io.EOF
	}
	copy(dest, r.vals[r.i])
	r.i++
	return nil
}

type fakePool struct{ db *sql.DB }

func (p fakePool) SQL() *sql.DB { return p.db }
func (p fakePool) Close() error { return p.db.Close() }

// ---- the harness ----------------------------------------------------

type harness struct {
	t                 *testing.T
	db                *fakeOra
	keys, local       string
	wallet, copyFile  string
	out               bytes.Buffer
	cfg               Config
	accountWalletDirs []string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	base := t.TempDir()
	h := &harness{t: t, db: newFakeOra(), keys: filepath.Join(base, "keys"), local: filepath.Join(base, "local")}
	for _, d := range []string{h.keys, h.local} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	h.wallet = filepath.Join(h.keys, "agentmesh-adb-wallet")
	h.copyFile = filepath.Join(h.local, "test-db.json")
	if err := os.Mkdir(h.wallet, 0o700); err != nil {
		t.Fatal(err)
	}
	for n, b := range map[string]string{"cwallet.sso": "synthetic\n", "tnsnames.ora": tns} {
		if err := os.WriteFile(filepath.Join(h.wallet, n), []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sum, err := storetest.WalletDigest(h.wallet)
	if err != nil {
		t.Fatal(err)
	}
	h.writeJSON(filepath.Join(h.keys, storetest.BindingFile), map[string]any{
		"oci_region": "fakeregion", "tenancy_ocid": "fake_tenancy_0", "compartment_ocid": "fake_compartment_50",
		"adb_ocid": tAdb, "wallet_adb_ocid": tAdb, "wallet_sha256": sum,
	})
	h.writeJSON(filepath.Join(h.local, "test-adb.json"), map[string]any{
		"oci_profile": "fakeprofile", "oci_region": "fakeregion", "compartment_name": "fake-compartment-x",
		"adb_display_name": "fake-adb-display", "adb_db_name": "FAKEDB1",
	})
	h.setCopy(map[string]any{})
	h.cfg = Config{
		KeysDir: h.keys, LocalDir: h.local,
		AdminPW: secret.New(tAdminPW), AccountPW: secret.New(tAcctPW),
		AdminConnector: func(string, string) (driver.Connector, error) {
			h.db.mu.Lock()
			h.db.factory++
			h.db.mu.Unlock()
			return &fakeConnector{db: h.db, login: tAdmin}, nil
		},
		AccountDial: func(_ context.Context, walletDir, _ string) (*sql.DB, error) {
			h.db.mu.Lock()
			h.db.dials++
			h.db.mu.Unlock()
			h.accountWalletDirs = append(h.accountWalletDirs, walletDir)
			return sql.OpenDB(&fakeConnector{db: h.db, login: tAcct}), nil
		},
		OpenPool: func(ctx context.Context, c store.Config) (Pool, error) {
			db := sql.OpenDB(&fakeConnector{db: h.db, login: strings.ToUpper(c.User)})
			if err := db.PingContext(ctx); err != nil {
				_ = db.Close()
				return nil, err
			}
			return fakePool{db}, nil
		},
		Out: &h.out, Err: &h.out,
	}
	return h
}

func (h *harness) writeJSON(path string, v any) {
	h.t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// setCopy writes the copy's oracle object, beside the provisioning script's
// keys and another top-level key.
func (h *harness) setCopy(extra map[string]any) {
	h.t.Helper()
	o := map[string]any{"wallet_dir": h.wallet, "connect": tAlias, "adb_ocid": tAdb, "script_key": "kept"}
	for k, v := range extra {
		if v == nil {
			delete(o, k)
		} else {
			o[k] = v
		}
	}
	h.writeJSON(h.copyFile, map[string]any{"oracle": o, "postgres": map[string]any{"port": 55433}})
}

// bound is a copy after an account phase of this database.
func (h *harness) bound(extra map[string]any) {
	base := map[string]any{"account_adb_ocid": tAdb, "identity_attr": "CON_NAME", "identity_value": "FAKEDB1",
		"cloud_identity_checked": false, "admin_user": "am_test_admin", "session_limit": "UNLIMITED",
		"reset_as_admin": false, "hnsw_needs_vector_memory": false, "connector": "connector"}
	for k, v := range extra {
		base[k] = v
	}
	h.setCopy(base)
	h.db.users[tAcct] = true
}

func (h *harness) oracle() map[string]any {
	h.t.Helper()
	raw, err := os.ReadFile(h.copyFile)
	if err != nil {
		h.t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		h.t.Fatal(err)
	}
	o, _ := top["oracle"].(map[string]any)
	return o
}

func (h *harness) run() int {
	h.out.Reset()
	return Run(context.Background(), h.cfg)
}

// files lists every regular file under the keys and local directories with
// a digest of its bytes.
func (h *harness) files() map[string][32]byte {
	h.t.Helper()
	out := map[string][32]byte{}
	for _, root := range []string{h.keys, h.local} {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				b, _ := os.ReadFile(p) //nolint:gosec // a file of the test's own temporary directories
				out[p] = sha256.Sum256(b)
			}
			return nil
		})
	}
	return out
}

func (h *harness) noPasswords() {
	h.t.Helper()
	for _, pw := range []string{tAdminPW, tAcctPW} {
		if strings.Contains(h.out.String(), pw) {
			h.t.Errorf("the output holds a password: %s", redactAll(h.out.String()))
		}
	}
}

func redactAll(s string) string {
	return strings.NewReplacer(tAdminPW, "<admin-pw>", tAcctPW, "<acct-pw>").Replace(s)
}

// afterIdentity returns the statements of login after its identity queries.
func afterIdentity(db *fakeOra, login string) []string {
	var out []string
	for _, s := range db.stmts(login) {
		if !strings.Contains(s, "v$pdbs") && !strings.Contains(s, "SYS_CONTEXT") {
			out = append(out, s)
		}
	}
	return out
}

func firstIndex(log []rec, pred func(rec) bool) int {
	for i, r := range log {
		if pred(r) {
			return i
		}
	}
	return -1
}

func privileged(q string) bool {
	for _, p := range []string{"GRANT", "CREATE", "ALTER", "DROP", "KILL"} {
		if strings.HasPrefix(q, p) {
			return true
		}
	}
	return false
}

// ---- tests ------------------------------------------------------------

func TestGrantStatements(t *testing.T) {
	want := []string{
		"GRANT CREATE USER TO am_test_admin",
		"GRANT DROP USER TO am_test_admin",
		"GRANT CREATE SESSION TO am_test_admin WITH ADMIN OPTION",
		"GRANT CREATE TABLE TO am_test_admin WITH ADMIN OPTION",
		"GRANT CREATE SEQUENCE TO am_test_admin WITH ADMIN OPTION",
		"GRANT CREATE PROCEDURE TO am_test_admin WITH ADMIN OPTION",
		"GRANT CTXAPP TO am_test_admin WITH ADMIN OPTION",
		"GRANT CREATE ROLE TO am_test_admin",
		"GRANT SELECT ON SYS.GV_$SESSION TO am_test_admin",
		"GRANT SELECT ON SYS.GV_$SQL TO am_test_admin",
		"GRANT SELECT ON SYS.GV_$SQL_PLAN_STATISTICS_ALL TO am_test_admin",
		"GRANT SELECT ON SYS.V_$PDBS TO am_test_admin", // this plan's addition
		"GRANT ALTER SYSTEM TO am_test_admin",          // kill sessions
	}
	if !slices.Equal(grantStatements, want) {
		t.Errorf("grants:\n%s\nwant:\n%s", strings.Join(grantStatements, "\n"), strings.Join(want, "\n"))
	}
	for _, s := range grantStatements {
		u := strings.ToUpper(s)
		for _, bad := range []string{"GV$SESSION", "GV$SQL", "V$PDBS", "ALTER USER", "UNLIMITED TABLESPACE", "QUOTA", "DROP ANY ROLE", "IDENTIFIED", tAcctPW} {
			if strings.Contains(u, strings.ToUpper(bad)) {
				t.Errorf("%q holds %s", s, bad)
			}
		}
	}
}

// A refused GV_$SQL grant is reported and does not fail the phase; any other
// grant's refusal does.
func TestOptionalGrantsRefused(t *testing.T) {
	for _, frag := range []string{"SYS.GV_$SQL TO", "SYS.GV_$SQL_PLAN_STATISTICS_ALL TO"} {
		h := newHarness(t)
		h.bound(nil)
		h.db.addRule(tAdmin, frag, network.NewOracleError(1031))
		if got := h.run(); got != exitOK {
			t.Errorf("%s refused: exit %d\n%s", frag, got, redactAll(h.out.String()))
		}
		if !strings.Contains(h.out.String(), "ORA-01031") {
			t.Errorf("%s refused: the refusal is not reported", frag)
		}
	}
	h := newHarness(t)
	h.bound(nil)
	h.db.addRule(tAdmin, "SYS.GV_$SESSION TO", network.NewOracleError(1031))
	if got := h.run(); got != exitFail {
		t.Errorf("GV_$SESSION refused: exit %d, want %d", got, exitFail)
	}
}

func TestAccountStatement_NeverLogged(t *testing.T) {
	if s := createAccountStatement("4abc"); s != `CREATE USER am_test_admin IDENTIFIED BY "4abc"` {
		t.Errorf("statement %q does not quote the password", s)
	}
	const sentinel = "SENTINELpw7f3aSENTINELpw" // the key file's form: 24 letters and digits
	h := newHarness(t)
	h.cfg.AccountPW = secret.New(sentinel)
	// The fake echoes the statement in a driver error, as some drivers do.
	h.db.addRule(tAdmin, "CREATE USER am_test_admin", echoErr{})
	code := h.run()
	if code != exitFail {
		t.Errorf("exit %d, want %d", code, exitFail)
	}
	if strings.Contains(h.out.String(), sentinel) {
		t.Errorf("the output holds the password")
	}
	n := 0
	for _, s := range h.db.stmts("") {
		if strings.Contains(s, sentinel) {
			n++
			if !strings.HasPrefix(s, "CREATE USER am_test_admin IDENTIFIED BY \"") {
				t.Errorf("another statement carries the password")
			}
		}
		if strings.Contains(s, "ALTER USER") {
			t.Errorf("an ALTER USER was sent")
		}
	}
	if n != 1 {
		t.Errorf("%d statements carry the password, want the CREATE USER alone", n)
	}
	// A quote can never reach the literal.
	// Only the key file's form, 24 letters and digits, reaches any statement.
	for _, pw := range []string{`ab"cd`, "SENTINEL-pw-7f3a", "short1Aa", "SENTINELpw7f3aSENTINELp", "SENTINELpw7f3aSENTINELpw1", "SENTINELpw7f3a!ENTINELpw", "SENTINELpw7f3a ENTINELpw"} {
		h = newHarness(t)
		h.cfg.AccountPW = secret.New(pw)
		if code := h.run(); code != exitFail || len(h.db.stmts("")) != 0 {
			t.Errorf("password of length %d out of form: exit %d, %d statements", len(pw), code, len(h.db.stmts("")))
		}
	}
}

// echoErr is a driver error whose text is filled with the statement.
type echoErr struct{}

func (echoErr) Error() string { return "echo" }

func TestRun_FirstAndSecond(t *testing.T) {
	h := newHarness(t)
	if code := h.run(); code != exitOK {
		t.Fatalf("first run: exit %d\n%s", code, redactAll(h.out.String()))
	}
	h.noPasswords()
	o := h.oracle()
	for k, want := range map[string]any{
		"admin_user": "am_test_admin", "session_limit": "UNLIMITED", "identity_attr": "CON_NAME", "identity_value": "FAKEDB1",
		"reset_as_admin": false, "cloud_identity_checked": false, "hnsw_needs_vector_memory": false, "connector": "connector",
		"account_adb_ocid": tAdb, "script_key": "kept",
	} {
		if o[k] != want {
			t.Errorf("%s = %v, want %v", k, o[k], want)
		}
	}
	if _, ok := o["acceptance_run"]; ok {
		t.Error("acceptance_run left after a passing run")
	}
	for _, item := range []string{"ADMIN reads DBA_ROLES: ok", "FAILED:"} {
		has := strings.Contains(h.out.String(), item)
		if has != (item != "FAILED:") {
			t.Errorf("output holds %q = %v:\n%s", item, has, redactAll(h.out.String()))
		}
	}
	// The account's check dialed from a snapshot, never the named wallet.
	for _, d := range h.accountWalletDirs {
		if d == h.wallet || filepath.Dir(d) != filepath.Join(h.keys, storetest.SnapRootName) {
			t.Errorf("the account dialed %s", d)
		}
	}
	if es, _ := os.ReadDir(filepath.Join(h.keys, storetest.SnapRootName)); len(es) != 0 {
		t.Errorf("snapshots left: %d", len(es))
	}
	// Second run: no password change, the acceptance again.
	h.db.log = nil
	if code := h.run(); code != exitOK {
		t.Fatalf("second run: exit %d\n%s", code, redactAll(h.out.String()))
	}
	for _, s := range h.db.stmts("") {
		if strings.Contains(s, "IDENTIFIED BY") && strings.Contains(s, "am_test_admin") {
			t.Error("the second run set the account's password")
		}
	}
	if h.db.connects[tAdmin] != 2 {
		t.Errorf("ADMIN logged in %d times over two runs", h.db.connects[tAdmin])
	}
	// No flag is accepted.
	if code := runMain([]string{"--set-password"}, h.cfg); code != exitFail || !strings.Contains(h.out.String(), "--set-password") {
		t.Errorf("--set-password: exit %d", code)
	}
}

func TestLoginCodes(t *testing.T) {
	// ADMIN refused at login: 6 or 7, one Connect, nothing sent, no file written.
	for code, want := range map[int]int{1017: exitAdminPW, 28000: exitAdminLocked, 28001: exitAdminLocked, 28002: exitAdminLocked} {
		h := newHarness(t)
		before := h.files()
		h.db.loginErrs[tAdmin] = []error{network.NewOracleError(code)}
		if got := h.run(); got != want {
			t.Errorf("ADMIN ORA-%05d: exit %d, want %d", code, got, want)
		}
		if h.db.connects[tAdmin] != 1 || h.db.factory != 1 || len(h.db.stmts("")) != 0 {
			t.Errorf("ADMIN ORA-%05d: %d connects, %d statements", code, h.db.connects[tAdmin], len(h.db.stmts("")))
		}
		if !maps(before, h.files()) {
			t.Errorf("ADMIN ORA-%05d: a file changed", code)
		}
		h.noPasswords()
	}
	// A bad connection at ADMIN's first dial: one Connect, status 3, and the
	// message says one login attempt may have counted.
	h := newHarness(t)
	h.db.loginErrs[tAdmin] = []error{driver.ErrBadConn}
	if got := h.run(); got != exitConn || h.db.connects[tAdmin] != 1 || len(h.db.stmts("")) != 0 ||
		!strings.Contains(h.out.String(), "one login attempt may have counted against ADMIN") {
		t.Errorf("ErrBadConn: exit %d, %d connects:\n%s", got, h.db.connects[tAdmin], redactAll(h.out.String()))
	}
	h.noPasswords()
	// Before any login was answered: 3, never 4, 6 or 7.
	for name, err := range map[string]error{
		"refused":   errors.New("dial tcp: connection refused"),
		"tls":       errors.New("tls: failed to verify certificate"),
		"wallet":    errors.New("open cwallet.sso: permission denied"),
		"ORA-12514": network.NewOracleError(12514),
	} {
		h := newHarness(t)
		h.db.loginErrs[tAdmin] = []error{err}
		if got := h.run(); got != exitConn {
			t.Errorf("ADMIN %s: exit %d, want 3", name, got)
		}
		h.noPasswords()
	}
	// Another code at ADMIN's login: 4, naming it.
	h = newHarness(t)
	h.db.loginErrs[tAdmin] = []error{network.NewOracleError(28040)}
	if got := h.run(); got != exitFail || !strings.Contains(h.out.String(), "ORA-28040") {
		t.Errorf("ORA-28040: exit %d:\n%s", got, h.out.String())
	}
	h.noPasswords()
	// The status read: EXPIRED(GRACE) is 7 and nothing follows the read.
	for status, want := range map[string]int{"EXPIRED(GRACE)": exitAdminLocked, "EXPIRED & LOCKED(TIMED)": exitAdminLocked,
		"LOCKED(TIMED)": exitFail, "OPEN": exitOK, "OPEN & IN ROLLOVER": exitOK} {
		h := newHarness(t)
		h.db.status = []driver.Value{status, nil}
		if got := h.run(); got != want {
			t.Errorf("status %s: exit %d, want %d:\n%s", status, got, want, redactAll(h.out.String()))
		}
		if want != exitOK {
			if s := afterIdentity(h.db, tAdmin); len(s) != 1 || !strings.Contains(s[0], "user_users") || len(h.db.stmts(tAcct)) != 0 {
				t.Errorf("status %s: statements after the identity queries %q", status, s)
			}
		}
		if want == exitFail && !strings.Contains(h.out.String(), `"`+status+`"`) {
			t.Errorf("status %s: the value is not named, quoted:\n%s", status, h.out.String())
		}
		h.noPasswords()
	}
	for name, set := range map[string]func(db *fakeOra){
		"no row":      func(db *fakeOra) { db.status = nil },
		"read failed": func(db *fakeOra) { db.addRule(tAdmin, "user_users", network.NewOracleError(942)) },
	} {
		h := newHarness(t)
		set(h.db)
		if got := h.run(); got != exitFail {
			t.Errorf("status %s: exit %d", name, got)
		}
		if s := afterIdentity(h.db, tAdmin); len(s) != 1 {
			t.Errorf("status %s: statements %q", name, s)
		}
		if !strings.Contains(h.out.String(), "status read (USER_USERS)") {
			t.Errorf("status %s: the failure is not named:\n%s", name, h.out.String())
		}
		h.noPasswords()
	}
	// ADMIN's session lost in mid-run: 4, one Connect.
	for _, code := range []int{12537, 3113} {
		h := newHarness(t)
		h.db.addRule(tAdmin, "FROM dba_users WHERE username = 'AM_TEST_ADMIN'", network.NewOracleError(code))
		if got := h.run(); got != exitFail || h.db.connects[tAdmin] != 1 {
			t.Errorf("ADMIN lost with ORA-%05d: exit %d, %d connects", code, got, h.db.connects[tAdmin])
		}
	}
	// The account exists and its login is refused: 5, nothing sent as ADMIN after the lookup.
	for _, code := range []int{1017, 28000, 28001, 28002} {
		h := newHarness(t)
		h.bound(nil)
		h.db.loginErrs[tAcct] = []error{network.NewOracleError(code)}
		if got := h.run(); got != exitAccount {
			t.Errorf("account ORA-%05d: exit %d, want 5", code, got)
		}
		checkNothingAfterLookup(t, h.db, fmt.Sprintf("account ORA-%05d", code))
		h.noPasswords()
	}
	// ORA-12514 at the account's first dial: 3, nothing sent as ADMIN after the lookup.
	h = newHarness(t)
	h.bound(nil)
	h.db.loginErrs[tAcct] = []error{network.NewOracleError(12514)}
	if got := h.run(); got != exitConn {
		t.Errorf("account ORA-12514: exit %d", got)
	}
	checkNothingAfterLookup(t, h.db, "account ORA-12514")
	// ORA-01045: the grants again, one more login.
	for name, tc := range map[string]struct {
		second error
		want   int
		names  string
	}{
		"passes":            {nil, exitOK, ""},
		"01045 again":       {network.NewOracleError(1045), exitFail, "ORA-01045"},
		"01017":             {network.NewOracleError(1017), exitFail, "ORA-01017"},
		"12514 (no answer)": {network.NewOracleError(12514), exitConn, ""},
	} {
		h := newHarness(t)
		h.bound(nil)
		h.db.loginErrs[tAcct] = []error{network.NewOracleError(1045), tc.second}
		if got := h.run(); got != tc.want {
			t.Errorf("ORA-01045 then %s: exit %d, want %d:\n%s", name, got, tc.want, redactAll(h.out.String()))
		}
		if h.db.dials != 2 || h.db.connects[tAdmin] != 1 {
			t.Errorf("ORA-01045 then %s: account dialed %d times, ADMIN %d", name, h.db.dials, h.db.connects[tAdmin])
		}
		if tc.names != "" && !strings.Contains(h.out.String(), tc.names) {
			t.Errorf("ORA-01045 then %s: the code is not named", name)
		}
		grants := 0
		for _, s := range h.db.stmts(tAdmin) {
			if strings.HasPrefix(s, "GRANT") {
				grants++
			}
		}
		if grants < len(grantStatements) {
			t.Errorf("ORA-01045 then %s: %d grants re-issued", name, grants)
		}
	}
	// The order: an existing account logs in before the first GRANT; an absent
	// one is created, granted, then logs in.
	h = newHarness(t)
	h.bound(nil)
	if got := h.run(); got != exitOK {
		t.Fatalf("existing account: exit %d", got)
	}
	log := h.db.logCopy()
	login := firstIndex(log, func(r rec) bool { return r.login == tAcct })
	grant := firstIndex(log, func(r rec) bool { return strings.HasPrefix(r.q, "GRANT") && r.login == tAdmin })
	if login < 0 || grant < 0 || login > grant {
		t.Errorf("existing account: login at %d, first GRANT at %d", login, grant)
	}
	h = newHarness(t)
	if got := h.run(); got != exitOK {
		t.Fatalf("absent account: exit %d", got)
	}
	log = h.db.logCopy()
	create := firstIndex(log, func(r rec) bool { return strings.HasPrefix(r.q, "CREATE USER am_test_admin") })
	grant = firstIndex(log, func(r rec) bool { return strings.HasPrefix(r.q, "GRANT") && r.login == tAdmin })
	login = firstIndex(log, func(r rec) bool { return r.login == tAcct })
	if create < 0 || create > grant || grant > login {
		t.Errorf("absent account: CREATE USER %d, GRANT %d, login %d", create, grant, login)
	}
}

func checkNothingAfterLookup(t *testing.T, db *fakeOra, name string) {
	t.Helper()
	seen := false
	for _, s := range db.stmts(tAdmin) {
		if strings.Contains(s, "username = 'AM_TEST_ADMIN'") {
			seen = true
			continue
		}
		if seen && privileged(s) {
			t.Errorf("%s: ADMIN sent %q after the lookup", name, s)
		}
	}
	if !seen {
		t.Errorf("%s: no account lookup", name)
	}
}

func maps(a, b map[string][32]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestIdentityAttr(t *testing.T) {
	for _, tc := range []struct {
		vals [3]string
		want string
	}{
		{[3]string{"FAKEDB1", "a", "b"}, "CON_NAME"},
		{[3]string{"fakedb12", "abc_FAKEDB1", "FAKEDB1"}, "DB_UNIQUE_NAME"},
		{[3]string{"FAKEDB12", "xfakedb1", "fakedb1"}, "DB_NAME"},
		{[3]string{"FAKEDB12", "xFAKEDB1", "fakedb1x"}, ""},
	} {
		attr, _, err := storetest.ChooseIdentityAttr(tc.vals, "FAKEDB1")
		if tc.want == "" {
			if err == nil || !strings.Contains(err.Error(), "CON_NAME, DB_UNIQUE_NAME, DB_NAME") {
				t.Errorf("%v: %s, %v; want an error naming the three", tc.vals, attr, err)
			}
		} else if attr != tc.want {
			t.Errorf("%v: %s, want %s (%v)", tc.vals, attr, tc.want, err)
		}
	}
	// The first run through adbsetup records the chosen attribute.
	h := newHarness(t)
	h.db.attrs = [3]string{"CDB1_X", "abc_fakedb1", "FAKEDB1"}
	if code := h.run(); code != exitOK || h.oracle()["identity_attr"] != "DB_UNIQUE_NAME" {
		t.Errorf("exit %d, identity_attr %v", code, h.oracle()["identity_attr"])
	}
}

// names of a run id, upper case as the catalog stores them.
func upperNames(id string) (o, u, g string) {
	return strings.ToUpper(storetest.RunName(id, "o")), strings.ToUpper(storetest.RunName(id, "u")), strings.ToUpper(storetest.RunName(id, "g"))
}

const runA, runB = "r00000a0aaaa", "r00000b0bbbb"

func TestLeftoverNames(t *testing.T) {
	// A recorded run A (its role, no users) beside run B's role, both the
	// account's: A is dropped first, B is untouched.
	h := newHarness(t)
	_, _, ag := upperNames(runA)
	h.bound(map[string]any{"acceptance_run": runA, "acceptance_created": []string{strings.ToLower(ag)}})
	_, _, bg := upperNames(runB)
	h.db.roles[ag], h.db.roles[bg] = tAcct, tAcct
	var recordAtCreate string
	h.db.onStmt = func(_, q string) {
		if recordAtCreate == "" && strings.HasPrefix(q, `CREATE USER "AMTEST_`) {
			o := h.oracle()
			recordAtCreate, _ = o["acceptance_run"].(string)
			if !strings.Contains(strings.ToLower(q), recordAtCreate) || recordAtCreate == runA {
				t.Errorf("at the first CREATE the record is %q", recordAtCreate)
			}
		}
	}
	if code := h.run(); code != exitOK {
		t.Fatalf("exit %d\n%s", code, redactAll(h.out.String()))
	}
	log := h.db.logCopy()
	firstCreate := firstIndex(log, func(r rec) bool { return strings.HasPrefix(r.q, `CREATE USER "AMTEST_`) })
	drops := 0
	for i, r := range log {
		if strings.Contains(r.q, strings.ToUpper(runB)) {
			t.Errorf("a statement names run B: %q", r.q)
		}
		if strings.HasPrefix(r.q, "DROP ROLE") && strings.Contains(r.q, strings.ToUpper(runA)) {
			drops++
			if i > firstCreate {
				t.Error("run A was dropped after the new run's first CREATE")
			}
		}
	}
	if drops != 1 || h.db.roles[bg] == "" || h.db.roles[ag] != "" {
		t.Errorf("A dropped %d times; B's role present %v; A's role present %v", drops, h.db.roles[bg] != "", h.db.roles[ag] != "")
	}
	if recordAtCreate == "" {
		t.Error("no CREATE seen")
	}
	if _, ok := h.oracle()["acceptance_run"]; ok {
		t.Error("the record is left after a passing run")
	}

	// No record: nothing is dropped before the new run is created.
	h = newHarness(t)
	h.bound(nil)
	h.db.roles[bg] = tAcct
	if code := h.run(); code != exitOK {
		t.Fatalf("no record: exit %d", code)
	}
	log = h.db.logCopy()
	firstCreate = firstIndex(log, func(r rec) bool { return strings.HasPrefix(r.q, `CREATE USER "AMTEST_`) })
	if d := firstIndex(log, func(r rec) bool { return strings.HasPrefix(r.q, "DROP") || strings.Contains(r.q, "KILL") }); d >= 0 && d < firstCreate {
		t.Errorf("no record: %q before the first CREATE", log[d].q)
	}

	// A recorded value that is no run id: 4 naming the key, nothing dropped or created.
	h = newHarness(t)
	h.bound(map[string]any{"acceptance_run": "not-a-run"})
	if code := h.run(); code != exitFail || !strings.Contains(h.out.String(), "acceptance_run") {
		t.Errorf("bad record: exit %d\n%s", code, h.out.String())
	}
	for _, s := range h.db.stmts("") {
		if strings.HasPrefix(s, "DROP") || strings.HasPrefix(s, `CREATE USER "AMTEST`) || strings.HasPrefix(s, "CREATE ROLE") {
			t.Errorf("bad record: sent %q", s)
		}
	}

	// The recorded run's drop is refused (ORA-01031): 4, record kept, nothing
	// created, reset_as_admin true and the whole command printed. Another code
	// (ORA-00604): no flag, no command.
	for _, tc := range []struct {
		code int
		flag bool
	}{{1031, true}, {604, false}} {
		h := newHarness(t)
		h.bound(map[string]any{"acceptance_run": runA, "acceptance_created": []string{strings.ToLower(ag)}})
		h.db.roles[ag] = "OLDACCOUNT"
		h.db.addRule(tAcct, "DROP ROLE \""+ag, network.NewOracleError(tc.code))
		if code := h.run(); code != exitFail {
			t.Errorf("ORA-%05d: exit %d", tc.code, code)
		}
		o := h.oracle()
		cmd := "dbreset --engine oracle --acceptance " + quoted(runA) + " --as-admin"
		if strings.Contains(h.out.String(), "--run ") {
			t.Errorf("ORA-%05d: a --run command was printed:\n%s", tc.code, h.out.String())
		}
		if l, _ := o["acceptance_created"].([]any); len(l) != 1 {
			t.Errorf("ORA-%05d: the list was not kept: %v", tc.code, o["acceptance_created"])
		}
		if o["acceptance_run"] != runA || (o["reset_as_admin"] == true) != tc.flag || strings.Contains(h.out.String(), cmd) != tc.flag {
			t.Errorf("ORA-%05d: record %v, flag %v, command printed %v:\n%s", tc.code, o["acceptance_run"], o["reset_as_admin"], strings.Contains(h.out.String(), cmd), h.out.String())
		}
		if tc.flag && !strings.Contains(h.out.String(), runA) {
			t.Error("the run id is not named")
		}
		for _, s := range h.db.stmts("") {
			if strings.HasPrefix(s, `CREATE USER "AMTEST`) || strings.HasPrefix(s, "CREATE ROLE") {
				t.Errorf("ORA-%05d: created %q", tc.code, s)
			}
		}
	}

	// A run that fails before its own drop keeps its record.
	h = newHarness(t)
	h.bound(nil)
	h.db.addRule(tAcct, "CREATE ROLE", network.NewOracleError(1031))
	h.db.lostAfter[tAcct] = `CREATE USER "AMTEST_`
	if code := h.run(); code != exitFail {
		t.Errorf("failed acceptance: exit %d", code)
	}
	if r, _ := h.oracle()["acceptance_run"].(string); r == "" {
		t.Error("a run that failed before its drop lost its record")
	}

	// The report: a role in ADMIN's listing and not in the account's own.
	h = newHarness(t)
	h.bound(nil)
	h.db.roles["AMTEST_R0000000AAAA_G"] = "OLDACCOUNT"
	h.db.roles["AMTEST_ZZ"] = "OLDACCOUNT"
	h.db.roles["AMTEST_X"] = "OLDACCOUNT"
	if code := h.run(); code != exitOK {
		t.Fatalf("report: exit %d\n%s", code, h.out.String())
	}
	out := h.out.String()
	if !strings.Contains(out, "amtest_r0000000aaaa_g") || !strings.Contains(out, "dbreset --engine oracle --run r0000000aaaa --as-admin") ||
		strings.Contains(strings.ToLower(out), "amtest_zz") || strings.Contains(strings.ToLower(out), "amtest_x\n") || strings.Contains(out, "AMTEST_X") {
		t.Errorf("report:\n%s", out)
	}
	if h.oracle()["reset_as_admin"] != true || h.db.roles["AMTEST_R0000000AAAA_G"] == "" {
		t.Error("the leftover role was dropped or the flag not set")
	}
	// The lookups use the stored, upper-case names.
	var lookup, own, dba bool
	for _, s := range h.db.stmts("") {
		lookup = lookup || strings.Contains(s, "USERNAME = 'AM_TEST_ADMIN'") || strings.Contains(s, "username = 'AM_TEST_ADMIN'")
		own = own || (strings.Contains(s, "user_role_privs") && strings.Contains(s, `'AMTEST\_%' ESCAPE '\'`))
		dba = dba || (strings.Contains(s, "dba_roles") && strings.Contains(s, `'AMTEST\_%' ESCAPE '\'`))
	}
	if !lookup || !own || !dba {
		t.Errorf("upper-case lookups: account %v, own roles %v, DBA_ROLES %v", lookup, own, dba)
	}
}

func TestAccountKeys(t *testing.T) {
	// The merge keeps every other key and writes the eight and account_adb_ocid.
	h := newHarness(t)
	h.bound(map[string]any{"session_limit": "OLD", "hnsw_needs_vector_memory": true})
	if code := h.run(); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	o := h.oracle()
	if o["script_key"] != "kept" || o["session_limit"] != "UNLIMITED" || o["hnsw_needs_vector_memory"] != false {
		t.Errorf("merge: %v", o)
	}
	raw, _ := os.ReadFile(h.copyFile)
	if !strings.Contains(string(raw), `"postgres"`) {
		t.Error("the postgres key was dropped")
	}

	// Keys of another database (or none) are read as absent and none survives.
	for _, other := range []any{"fake_adb_98", nil} {
		h := newHarness(t)
		h.bound(map[string]any{"account_adb_ocid": other, "identity_attr": "DB_NAME", "identity_value": "OLDDB",
			"session_limit": "OLD", "hnsw_needs_vector_memory": true, "reset_as_admin": true, "cloud_identity_checked": true})
		var atRecord map[string]any
		h.db.onStmt = func(_, q string) {
			if atRecord == nil && strings.HasPrefix(q, `CREATE USER "AMTEST_`) {
				atRecord = h.oracle()
			}
		}
		if code := h.run(); code != exitOK {
			t.Fatalf("account_adb_ocid %v: exit %d\n%s", other, code, h.out.String())
		}
		for k, want := range map[string]any{"identity_attr": "CON_NAME", "identity_value": "FAKEDB1", "account_adb_ocid": tAdb, "cloud_identity_checked": false} {
			if atRecord[k] != want {
				t.Errorf("account_adb_ocid %v: at the record %s = %v, want %v", other, k, atRecord[k], want)
			}
		}
		for _, k := range []string{"admin_user", "session_limit", "reset_as_admin", "hnsw_needs_vector_memory", "connector"} {
			if _, ok := atRecord[k]; ok {
				t.Errorf("account_adb_ocid %v: at the record %s is present", other, k)
			}
		}
		if atRecord["acceptance_run"] == nil || atRecord["script_key"] != "kept" {
			t.Errorf("account_adb_ocid %v: the record or the script's key is missing: %v", other, atRecord)
		}
		o := h.oracle()
		if o["session_limit"] == "OLD" || o["identity_value"] == "OLDDB" || o["reset_as_admin"] != false {
			t.Errorf("account_adb_ocid %v: an earlier value survived: %v", other, o)
		}
	}

	// A record beside another database's id (or none) is set aside.
	for _, other := range []any{"fake_adb_first", nil} {
		h := newHarness(t)
		h.bound(map[string]any{"account_adb_ocid": other, "acceptance_run": runA})
		ao, au, ag := upperNames(runA)
		h.db.users[ao], h.db.users[au], h.db.roles[ag] = true, true, tAcct
		var atRecord map[string]any
		h.db.onStmt = func(_, q string) {
			if atRecord == nil && strings.HasPrefix(q, `CREATE USER "AMTEST_`) {
				atRecord = h.oracle()
			}
		}
		if code := h.run(); code != exitOK {
			t.Fatalf("set aside (%v): exit %d\n%s", other, code, h.out.String())
		}
		for _, s := range h.db.stmts("") {
			if strings.Contains(s, strings.ToUpper(runA)) {
				t.Errorf("set aside (%v): %q", other, s)
			}
		}
		if !h.db.users[ao] || !h.db.users[au] || h.db.roles[ag] == "" {
			t.Errorf("set aside (%v): A's names are gone", other)
		}
		out := h.out.String()
		if !strings.Contains(out, runA) || !strings.Contains(out, "recorded for another database") || !strings.Contains(out, "nothing was dropped") ||
			strings.Contains(out, "dbreset") || strings.Contains(out, tAdb) || strings.Contains(out, "fake_adb_first") {
			t.Errorf("set aside (%v): output\n%s", other, out)
		}
		if atRecord["acceptance_run"] == runA {
			t.Errorf("set aside (%v): the copy still names A at the record", other)
		}
		if h.oracle()["reset_as_admin"] == true {
			t.Errorf("set aside (%v): reset_as_admin set", other)
		}
	}
}

func TestFirstRunRecovery(t *testing.T) {
	h := newHarness(t)
	// (1) A first run is interrupted once the acceptance role exists.
	h.db.lostAfter[tAcct] = `CREATE ROLE "AMTEST_`
	if code := h.run(); code != exitFail {
		t.Fatalf("(1) exit %d\n%s", code, h.out.String())
	}
	o := h.oracle()
	id, _ := o["acceptance_run"].(string)
	if id == "" || o["identity_attr"] != "CON_NAME" || o["identity_value"] != "FAKEDB1" || o["account_adb_ocid"] != tAdb || o["cloud_identity_checked"] != false {
		t.Fatalf("(1) copy %v", o)
	}
	// (2) The next run's cleanup is refused.
	_, _, g := upperNames(id)
	h.db.addRule(tAcct, `DROP ROLE "`+g, network.NewOracleError(1031))
	if code := h.run(); code != exitFail {
		t.Fatalf("(2) exit %d", code)
	}
	o = h.oracle()
	cmd := "dbreset --engine oracle --acceptance " + quoted(id) + " --as-admin"
	if o["reset_as_admin"] != true || o["acceptance_run"] != id || !strings.Contains(h.out.String(), cmd) {
		t.Fatalf("(2) copy %v\n%s", o, h.out.String())
	}
	h.db.rules = nil
	// (3) The authorized reset passes its target check on the state on disk.
	tg, err := storetest.LoadOracleTarget(h.keys, h.local)
	if err != nil || tg.IdentityAttr != "CON_NAME" {
		t.Fatalf("(3) target %+v, %v", tg, err)
	}
	adminDial := func(_ context.Context, wd, d string) (*sql.DB, error) {
		c, err := h.cfg.AdminConnector(wd, d)
		if err != nil {
			return nil, err
		}
		return sql.OpenDB(storetest.OnceConnector(c)), nil
	}
	bare := tg
	bare.IdentityAttr, bare.IdentityValue = "", ""
	before := h.db.factory
	if _, err := storetest.CheckTarget(context.Background(), bare, bare.Connect, adminDial); err == nil || h.db.factory != before {
		t.Fatalf("(3) a copy without the identity: %v, dialed %v", err, h.db.factory != before)
	}
	tc, err := storetest.CheckTarget(context.Background(), tg, tg.Connect, adminDial)
	if err != nil {
		t.Fatalf("(3) %v", err)
	}
	o2, u2, g2 := upperNames(id)
	names := storetest.RunNames{RunID: id, Owner: storetest.RunUser{Name: strings.ToLower(o2)}, Runtime: storetest.RunUser{Name: strings.ToLower(u2)}, Role: strings.ToLower(g2)}
	if err := storetest.AdoptOracleCheck(tc).DropRun(context.Background(), names); err != nil {
		t.Fatalf("(3) DropRun: %v", err)
	}
	_ = tc.Close()
	if h.db.users[o2] || h.db.roles[g2] != "" || h.oracle()["reset_as_admin"] != true {
		t.Fatalf("(3) names left, or the flag cleared")
	}
	// (4) variant first: the ADMIN read of DBA_ROLES fails; the flag stays true.
	h.db.addRule(tAdmin, "dba_roles", network.NewOracleError(942))
	_ = h.run()
	if h.oracle()["reset_as_admin"] != true || !strings.Contains(h.out.String(), "FAILED: ADMIN reads DBA_ROLES") {
		t.Errorf("(4) variant: flag %v\n%s", h.oracle()["reset_as_admin"], h.out.String())
	}
	h.db.rules = nil
	// (4) The next run completes and writes false.
	if code := h.run(); code != exitOK {
		t.Fatalf("(4) exit %d\n%s", code, h.out.String())
	}
	o = h.oracle()
	if _, ok := o["acceptance_run"]; ok || o["reset_as_admin"] != false {
		t.Errorf("(4) copy %v", o)
	}
}

// Fix round 1 of the reviews.

func TestHNSWNeedsVectorMemory(t *testing.T) {
	for code, want := range map[int]int{51961: exitOK, 51962: exitOK, 600: exitFail} {
		h := newHarness(t)
		h.db.hnswErr = network.NewOracleError(code)
		got := h.run()
		if got != want {
			t.Errorf("HNSW ORA-%05d: exit %d, want %d\n%s", code, got, want, redactAll(h.out.String()))
		}
		needs := h.oracle()["hnsw_needs_vector_memory"]
		if want == exitOK && needs != true {
			t.Errorf("HNSW ORA-%05d: hnsw_needs_vector_memory = %v, want true", code, needs)
		}
		if want == exitFail && (needs == true || !strings.Contains(h.out.String(), "FAILED: the HNSW index")) {
			t.Errorf("HNSW ORA-%05d: needs %v, output:\n%s", code, needs, redactAll(h.out.String()))
		}
	}
}

func TestCloudIDReadableLines(t *testing.T) {
	h := newHarness(t)
	if code := h.run(); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	for _, l := range []string{"cloud id readable as ADMIN: not readable", "cloud id readable as am_test_admin: not readable"} {
		if !strings.Contains(h.out.String(), l) {
			t.Errorf("output lacks %q", l)
		}
	}
	h = newHarness(t)
	h.db.cloudID = tAdb
	if code := h.run(); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	for _, l := range []string{"cloud id readable as ADMIN: ok", "cloud id readable as am_test_admin: ok"} {
		if !strings.Contains(h.out.String(), l) {
			t.Errorf("output lacks %q", l)
		}
	}
}

func TestStatus3Messages(t *testing.T) {
	for name, err := range map[string]error{
		"timeout after the auth packet": errors.New("read tcp 192.0.2.7:51234->adb.example.test:1522: i/o timeout"),
		"refused":                       errors.New("dial tcp adb.example.test:1522: connection refused"),
	} {
		h := newHarness(t)
		h.db.loginErrs[tAdmin] = []error{err}
		if got := h.run(); got != exitConn {
			t.Errorf("%s: exit %d, want 3", name, got)
		}
		out := h.out.String()
		if !strings.Contains(out, "one login attempt may have counted against ADMIN") {
			t.Errorf("%s: no caution:\n%s", name, out)
		}
		if strings.Contains(out, "example.test") || strings.Contains(out, "192.0.2.7") {
			t.Errorf("%s: a host or address is printed:\n%s", name, out)
		}
	}
	// The account's status 3 names no host either.
	h := newHarness(t)
	h.bound(nil)
	h.db.loginErrs[tAcct] = []error{errors.New("dial tcp adb.example.test:1522: connection refused")}
	if got := h.run(); got != exitConn || strings.Contains(h.out.String(), "example.test") {
		t.Errorf("account: exit %d:\n%s", got, h.out.String())
	}
}

func TestInterruptedDial(t *testing.T) {
	// The run's own context ends during ADMIN's dial: 4, interrupted, with the caution.
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	inner := h.cfg.AdminConnector
	h.cfg.AdminConnector = func(w, d string) (driver.Connector, error) {
		cancel()
		return inner(w, d)
	}
	h.db.loginErrs[tAdmin] = []error{context.Canceled}
	got := Run(ctx, h.cfg)
	out := h.out.String()
	if got != exitFail || !strings.Contains(out, "interrupted") || !strings.Contains(out, "one login attempt may have counted against ADMIN") {
		t.Errorf("run context canceled: exit %d:\n%s", got, out)
	}
	// A deadline of the connector itself under a live run context: status 3, with the caution.
	for _, err := range []error{context.DeadlineExceeded, context.Canceled} {
		h := newHarness(t)
		h.db.loginErrs[tAdmin] = []error{err}
		got := h.run()
		out := h.out.String()
		if got != exitConn || strings.Contains(out, "interrupted") || !strings.Contains(out, "one login attempt may have counted against ADMIN") {
			t.Errorf("%v under a live run context: exit %d:\n%s", err, got, out)
		}
	}
}

func TestSetAsideRecordPrinting(t *testing.T) {
	// A record for another database, malformed: never printed.
	h := newHarness(t)
	h.setCopy(map[string]any{"account_adb_ocid": "fake_adb_98", "identity_attr": "CON_NAME", "identity_value": "FAKEDB1",
		"acceptance_run": "r0000\nadbsetup: done"})
	h.run()
	out := h.out.String()
	if strings.Contains(out, "r0000") || !strings.Contains(out, "a malformed acceptance record") {
		t.Errorf("malformed record:\n%s", out)
	}
	// A record for another database, well formed: printed quoted.
	h = newHarness(t)
	h.setCopy(map[string]any{"account_adb_ocid": "fake_adb_98", "identity_attr": "CON_NAME", "identity_value": "FAKEDB1",
		"acceptance_run": runA})
	h.run()
	if !strings.Contains(h.out.String(), `"`+runA+`" was recorded for another database`) {
		t.Errorf("well-formed record:\n%s", h.out.String())
	}
	// The bound id with no identity: an incomplete record, not another database.
	h = newHarness(t)
	h.setCopy(map[string]any{"account_adb_ocid": tAdb, "acceptance_run": runA})
	h.run()
	if out := h.out.String(); strings.Contains(out, "another database") || !strings.Contains(out, "incomplete") {
		t.Errorf("incomplete record:\n%s", out)
	}
}

func TestRolesReadAgain(t *testing.T) {
	h := newHarness(t)
	h.bound(nil)
	h.db.onStmt = func(_, q string) {
		if strings.Contains(q, "FROM dba_roles") {
			h.db.roles["AMTEST_R0000000BBBB_G"] = tAcct // a suite's role, made between the two reads
		}
	}
	if code := h.run(); code != exitOK {
		t.Fatalf("exit %d\n%s", code, redactAll(h.out.String()))
	}
	if strings.Contains(h.out.String(), "leftover role") {
		t.Errorf("a role created between the reads was reported:\n%s", h.out.String())
	}
}

func TestCreateRunCollision(t *testing.T) {
	for _, at := range []string{`CREATE USER "AMTEST_`, `CREATE ROLE "AMTEST_`} {
		h := newHarness(t)
		h.bound(nil)
		var pre string
		h.db.onStmt = func(_, q string) {
			if pre != "" || !strings.HasPrefix(q, at) {
				return
			}
			m := reCreateUser.FindStringSubmatch(q)
			if m == nil {
				m = reCreateRole.FindStringSubmatch(q)
			}
			pre = strings.ToUpper(m[1])
			if strings.HasPrefix(at, "CREATE USER") {
				h.db.users[pre] = true
			} else {
				h.db.roles[pre] = "OTHER"
			}
		}
		got := h.run()
		out := h.out.String()
		if got != exitFail || !strings.Contains(out, "collided") || strings.Contains(out, "--as-admin") {
			t.Errorf("%s: exit %d:\n%s", at, got, redactAll(out))
		}
		exists := func() bool { return h.db.users[pre] || h.db.roles[pre] == "OTHER" }
		if !exists() {
			t.Errorf("%s: the pre-existing %s was dropped", at, pre)
		}
		if r, ok := h.oracle()["acceptance_run"]; ok {
			t.Errorf("%s: acceptance_run %v kept", at, r)
		}
		for _, q := range h.db.stmts(tAcct) {
			if strings.Contains(q, "DROP") && strings.Contains(q, pre) {
				t.Errorf("%s: %q was sent", at, q)
			}
		}
		if strings.HasPrefix(at, "CREATE ROLE") {
			for u := range h.db.users {
				if strings.HasPrefix(u, "AMTEST_") && strings.HasSuffix(u, "_O") {
					t.Errorf("the run's own owner %s was not dropped", u)
				}
			}
		}
		// The next run leaves it untouched as well.
		h.db.onStmt = nil
		h.run()
		if !exists() {
			t.Errorf("%s: the next run dropped the pre-existing %s", at, pre)
		}
	}
}

// Fix round 2: the acceptance record lists only names confirmed created.

func TestAcceptanceRecordListsCreated(t *testing.T) {
	// A collision on the first CREATE, the record update then failing, and a
	// retry once the file is writable: the existing object and its sessions
	// are never touched.
	h := newHarness(t)
	h.bound(nil)
	var pre string
	h.db.onStmt = func(_, q string) {
		if pre == "" && strings.HasPrefix(q, `CREATE USER "AMTEST_`) {
			pre = strings.ToUpper(reCreateUser.FindStringSubmatch(q)[1])
			h.db.users[pre] = true
			h.db.sessions[pre] = 1
			_ = os.Chmod(h.local, 0o500) //nolint:gosec // the record update fails, on purpose
		}
	}
	if got := h.run(); got != exitFail {
		t.Errorf("collision: exit %d", got)
	}
	_ = os.Chmod(h.local, 0o700) //nolint:gosec // writable again
	h.db.onStmt = nil
	h.run()
	if !h.db.users[pre] || h.db.sessions[pre] != 1 {
		t.Errorf("the existing %s or its session was touched", pre)
	}
	for _, q := range h.db.stmts("") {
		if strings.Contains(q, pre) && !strings.HasPrefix(q, "CREATE USER") {
			t.Errorf("%q was sent", q)
		}
	}

	// A lost reply on the first CREATE: the user exists, is never listed, and
	// is never dropped by name.
	h = newHarness(t)
	h.bound(nil)
	lostReply(h, `CREATE USER "AMTEST_`, false)
	h.run()
	var lost string
	for u := range h.db.users {
		if strings.HasPrefix(u, "AMTEST_") {
			lost = u
		}
	}
	if lost == "" {
		t.Fatal("the lost-reply user does not exist")
	}
	if l, _ := h.oracle()["acceptance_created"].([]any); len(l) != 0 {
		t.Errorf("a lost-reply name was listed: %v", l)
	}
	h.db.rules, h.db.onStmt = nil, nil
	h.run()
	if !h.db.users[lost] {
		t.Errorf("the lost-reply user %s was dropped by name", lost)
	}
	for _, q := range h.db.stmts("") {
		if strings.HasPrefix(q, "DROP USER") && strings.Contains(q, lost) {
			t.Errorf("%q was sent", q)
		}
	}

	// A partial create: the owner listed, the role's reply lost; recovery
	// drops the owner alone.
	h = newHarness(t)
	h.bound(nil)
	lostReply(h, `CREATE ROLE "AMTEST_`, true)
	h.run()
	var owner, role string
	for u := range h.db.users {
		if strings.HasPrefix(u, "AMTEST_") && strings.HasSuffix(u, "_O") {
			owner = u
		}
	}
	for r := range h.db.roles {
		if strings.HasPrefix(r, "AMTEST_") {
			role = r
		}
	}
	if owner == "" || role == "" {
		t.Fatalf("owner %q role %q", owner, role)
	}
	if l, _ := h.oracle()["acceptance_created"].([]any); len(l) != 1 || !strings.EqualFold(l[0].(string), owner) {
		t.Errorf("listed %v, want the owner alone", l)
	}
	h.db.rules, h.db.onStmt = nil, nil
	h.run()
	if h.db.users[owner] {
		t.Errorf("the listed owner %s was not dropped on recovery", owner)
	}
	if h.db.roles[role] == "" {
		t.Errorf("the unlisted role %s was dropped", role)
	}
}

func TestOracleAccountName(t *testing.T) {
	if !strings.Contains(createAccountStatement("4abc"), storetest.OracleAccount) {
		t.Error("the CREATE USER does not name storetest.OracleAccount")
	}
}

// lostReply makes the account's first statement holding frag take effect
// while its reply is lost (ORA-03113); with cut, the account's session is
// gone afterwards, so the immediate cleanup cannot drop anything either.
func lostReply(h *harness, frag string, cut bool) {
	done := false
	h.db.onStmt = func(login, q string) {
		if done || login != tAcct || !strings.HasPrefix(q, frag) {
			return
		}
		done = true
		if m := reCreateUser.FindStringSubmatch(q); m != nil {
			h.db.users[strings.ToUpper(m[1])] = true
		} else if m := reCreateRole.FindStringSubmatch(q); m != nil {
			h.db.roles[strings.ToUpper(m[1])] = tAcct
		}
	}
	h.db.addRule(tAcct, frag, network.NewOracleError(3113))
	if cut {
		h.db.addRule(tAcct, "gv$session", network.NewOracleError(3113))
		h.db.addRule(tAcct, "DROP ", network.NewOracleError(3113))
	}
}

// Fix round 3.

func TestRecordKeysTogether(t *testing.T) {
	for _, e := range []error{network.NewOracleError(1031), network.NewOracleError(3113)} {
		h := newHarness(t) // a fresh copy: the first-run path
		h.db.addRule(tAcct, `DROP ROLE "AMTEST_`, e)
		if code := h.run(); code != exitFail {
			t.Errorf("%v: exit %d", e, code)
		}
		o := h.oracle()
		id, _ := o["acceptance_run"].(string)
		l, _ := o["acceptance_created"].([]any)
		if id == "" || len(l) != 3 {
			t.Fatalf("%v: after the failed final drop: run %q, list %v", e, id, o["acceptance_created"])
		}
		if strings.Contains(h.out.String(), "--run") {
			t.Errorf("%v: a --run command was printed for the kept record %s:\n%s", e, id, h.out.String())
		}
		ou, uu, gu := upperNames(id)
		h.db.rules = nil
		if code := h.run(); code != exitOK {
			t.Fatalf("%v: retry exit %d\n%s", e, code, redactAll(h.out.String()))
		}
		if h.db.users[ou] || h.db.users[uu] || h.db.roles[gu] != "" {
			t.Errorf("%v: the listed objects of %s were not dropped", e, id)
		}
		o = h.oracle()
		if _, ok := o["acceptance_run"]; ok {
			t.Errorf("%v: acceptance_run kept after the retry", e)
		}
		if _, ok := o["acceptance_created"]; ok {
			t.Errorf("%v: acceptance_created kept after the retry", e)
		}
	}
}

func TestRefusedDropNamesTheList(t *testing.T) {
	h := newHarness(t)
	ao, _, ag := upperNames(runA)
	h.bound(map[string]any{"acceptance_run": runA, "acceptance_created": []string{strings.ToLower(ao)}})
	h.db.users[ao] = true
	h.db.roles[ag] = "OTHER" // the same id's role, never listed
	h.db.addRule(tAcct, `DROP USER "`+ao, network.NewOracleError(1031))
	if code := h.run(); code != exitFail {
		t.Errorf("exit %d", code)
	}
	out := h.out.String()
	if !strings.Contains(out, `"`+strings.ToLower(ao)+`"`) || strings.Contains(out, strings.ToLower(ag)) ||
		!strings.Contains(out, "dbreset --engine oracle --acceptance "+quoted(runA)+" --as-admin") || strings.Contains(out, "--run") {
		t.Errorf("output:\n%s", out)
	}
	o := h.oracle()
	if l, _ := o["acceptance_created"].([]any); o["acceptance_run"] != runA || len(l) != 1 {
		t.Errorf("record %v", o)
	}
	if h.db.roles[ag] == "" {
		t.Error("the unlisted role was dropped")
	}
}

func TestMalformedList(t *testing.T) {
	ao, _, _ := upperNames(runA)
	bo, _, _ := upperNames(runB)
	for name, list := range map[string]any{
		"null":        json.RawMessage("null"),
		"a number":    7,
		"mixed":       []any{strings.ToLower(ao), 1},
		"another run": []string{strings.ToLower(bo)},
		"extra owner": []string{strings.ToLower(storetest.RunName(runA, "a1o"))},
	} {
		h := newHarness(t)
		h.bound(map[string]any{"acceptance_run": runA, "acceptance_created": list})
		if code := h.run(); code != exitFail || !strings.Contains(h.out.String(), "acceptance_created") {
			t.Errorf("%s: exit %d\n%s", name, code, h.out.String())
		}
		for _, q := range h.db.stmts("") {
			if strings.HasPrefix(q, "DROP") || strings.HasPrefix(q, `CREATE USER "AMTEST`) {
				t.Errorf("%s: %q was sent", name, q)
			}
		}
		// The same record for another database: set aside, nothing dropped.
		h = newHarness(t)
		h.setCopy(map[string]any{"account_adb_ocid": "fake_adb_98", "identity_attr": "CON_NAME", "identity_value": "FAKEDB1",
			"acceptance_run": runA, "acceptance_created": list})
		if code := h.run(); code != exitOK || !strings.Contains(h.out.String(), "set aside") {
			t.Errorf("%s, another database: exit %d\n%s", name, code, h.out.String())
		}
	}
}

func TestDescribeHidesText(t *testing.T) {
	h := newHarness(t)
	h.db.addRule(tAdmin, "dba_roles", errors.New("read tcp 192.0.2.7:5000->adb.example.test:1522: connection reset"))
	h.run()
	out := h.out.String()
	if !strings.Contains(out, "FAILED: ADMIN reads DBA_ROLES") || strings.Contains(out, "example.test") || strings.Contains(out, "192.0.2.7") {
		t.Errorf("output:\n%s", out)
	}
}

// Fix round 4.

func TestKillRefusalEscalatesFromDrop(t *testing.T) {
	const cmd = "dbreset --engine oracle --acceptance "
	// A refused kill, then a drop that succeeds: no escalation.
	h := newHarness(t)
	h.db.addRule(tAcct, "ALTER SYSTEM KILL SESSION", network.NewOracleError(1031))
	h.run()
	out := h.out.String()
	o := h.oracle()
	if strings.Contains(out, cmd) || strings.Contains(out, "record is kept") || o["reset_as_admin"] == true {
		t.Errorf("drop succeeded: flag %v\n%s", o["reset_as_admin"], out)
	}
	if _, ok := o["acceptance_run"]; ok {
		t.Errorf("drop succeeded: record kept %v", o)
	}
	// A refused kill, then a refused drop: the command once, record kept.
	h = newHarness(t)
	h.db.addRule(tAcct, "ALTER SYSTEM KILL SESSION", network.NewOracleError(1031))
	h.db.addRule(tAcct, `DROP ROLE "AMTEST_`, network.NewOracleError(1031))
	h.run()
	out = h.out.String()
	o = h.oracle()
	id, _ := o["acceptance_run"].(string)
	if strings.Count(out, cmd+quoted(id)+" --as-admin") != 1 || o["reset_as_admin"] != true || id == "" {
		t.Errorf("drop refused: %d commands, flag %v, record %v\n%s", strings.Count(out, cmd), o["reset_as_admin"], o["acceptance_run"], out)
	}
}

func TestListWithoutRun(t *testing.T) {
	ao, _, _ := upperNames(runA)
	list := []string{strings.ToLower(ao)}
	h := newHarness(t)
	h.bound(map[string]any{"acceptance_created": list})
	if code := h.run(); code != exitFail || !strings.Contains(h.out.String(), "acceptance_created") {
		t.Errorf("exit %d\n%s", code, h.out.String())
	}
	for _, q := range h.db.stmts("") {
		if strings.HasPrefix(q, "DROP") || strings.HasPrefix(q, "CREATE") {
			t.Errorf("%q was sent", q)
		}
	}
	if l, _ := h.oracle()["acceptance_created"].([]any); len(l) != 1 {
		t.Errorf("the list was overwritten: %v", h.oracle()["acceptance_created"])
	}
	// Another database's: set aside.
	h = newHarness(t)
	h.setCopy(map[string]any{"account_adb_ocid": "fake_adb_98", "identity_attr": "CON_NAME", "identity_value": "FAKEDB1", "acceptance_created": list})
	if code := h.run(); code != exitOK || !strings.Contains(h.out.String(), "an acceptance_created without its acceptance_run in .local/test-db.json was set aside; nothing was dropped for it") {
		t.Errorf("another database: exit %d\n%s", code, h.out.String())
	}
}

func TestRunWithoutList(t *testing.T) {
	h := newHarness(t)
	h.bound(map[string]any{"acceptance_run": runA})
	if code := h.run(); code != exitFail || !strings.Contains(h.out.String(), "acceptance_created") {
		t.Errorf("exit %d\n%s", code, h.out.String())
	}
	for _, q := range h.db.stmts("") {
		if strings.HasPrefix(q, "DROP") || strings.HasPrefix(q, `CREATE USER "AMTEST`) {
			t.Errorf("%q was sent", q)
		}
	}
	if h.oracle()["acceptance_run"] != runA {
		t.Error("the record was not kept")
	}
}

// Fix round 1 of Task 7: a role whose absence DropRun inferred from
// ORA-01924 is confirmed absent in DBA_ROLES as ADMIN before the record is
// cleared; a role that still exists keeps the record and prints the
// --acceptance step, never --run. The run's unlisted user (a sibling name)
// is never named or dropped.
func TestInferredRoleAbsence(t *testing.T) {
	for _, path := range []string{"recorded run", "fresh acceptance", "failed create"} {
		for _, exists := range []bool{false, true} {
			name := path + map[bool]string{false: ", role gone", true: ", role exists"}[exists]
			t.Run(name, func(t *testing.T) {
				h := newHarness(t)
				h.db.role1924 = true
				var sibling string
				switch path {
				case "recorded run":
					ao, _, ag := upperNames(runA)
					h.bound(map[string]any{"acceptance_run": runA, "acceptance_created": []string{strings.ToLower(ag)}})
					sibling = ao
					h.db.users[ao] = true
					if exists {
						h.db.roles[ag] = "OLDACCOUNT"
					}
				default:
					h.bound(nil)
					if path == "failed create" {
						h.db.addRule(tAcct, `_U" IDENTIFIED BY`, network.NewOracleError(1031))
					}
					// Just before the account drops its own new role, the role
					// is either gone or held by another account.
					h.db.onStmt = func(login, q string) {
						if login != tAcct || !strings.HasPrefix(q, `DROP ROLE "AMTEST_`) {
							return
						}
						n := strings.ToUpper(reDropRole.FindStringSubmatch(q)[1])
						h.db.mu.Lock()
						if exists {
							h.db.roles[n] = "OLDACCOUNT"
						} else {
							delete(h.db.roles, n)
						}
						h.db.mu.Unlock()
					}
				}
				code := h.run()
				out := h.out.String()
				o := h.oracle()
				_, kept := o["acceptance_run"]
				if exists {
					if code != exitFail || !kept || o["reset_as_admin"] != true ||
						!strings.Contains(out, "--acceptance ") || strings.Contains(out, "--run") || !strings.Contains(out, "DBA_ROLES") {
						t.Errorf("exit %d, record kept %v, reset_as_admin %v:\n%s", code, kept, o["reset_as_admin"], out)
					}
				} else if kept || (path != "failed create" && code != exitOK) {
					t.Errorf("exit %d, record kept %v:\n%s", code, kept, out)
				}
				if sibling != "" {
					if strings.Contains(out, strings.ToLower(sibling)) || !h.db.users[sibling] {
						t.Errorf("the unlisted sibling %s was named or dropped:\n%s", sibling, out)
					}
					for _, q := range h.db.stmts("") {
						if strings.Contains(q, sibling) {
							t.Errorf("a statement named the sibling: %q", q)
						}
					}
				}
				confirmed := false
				for _, q := range h.db.stmts(tAdmin) {
					if strings.Contains(q, "FROM dba_roles WHERE role = :1") {
						confirmed = true
					}
				}
				if !confirmed {
					t.Error("ADMIN never read DBA_ROLES for the inferred role")
				}
			})
		}
	}
}

// TestAppendWritesBothKeys: each per-name append writes acceptance_run and
// the list together, so keys removed between two appends come back whole:
// never a list without its run id.
func TestAppendWritesBothKeys(t *testing.T) {
	h := newHarness(t)
	h.bound(nil)
	h.db.onStmt = func(_, q string) {
		if strings.HasPrefix(q, `CREATE ROLE "AMTEST_`) {
			if err := mergeCopy(h.local, func(o map[string]any) {
				delete(o, "acceptance_run")
				delete(o, "acceptance_created")
			}); err != nil {
				t.Error(err)
			}
		}
	}
	// The run stops after the runtime user is listed: its session is lost.
	h.db.lostAfter[tAcct] = `GRANT CREATE SESSION, "AMTEST_`
	if code := h.run(); code != exitFail {
		t.Fatalf("exit %d\n%s", code, h.out.String())
	}
	o := h.oracle()
	id, _ := o["acceptance_run"].(string)
	list, _ := o["acceptance_created"].([]any)
	if id == "" || len(list) != 3 {
		t.Fatalf("record %v %v", o["acceptance_run"], o["acceptance_created"])
	}
	for i, s := range []string{"o", "g", "u"} {
		if list[i] != storetest.RunName(id, s) {
			t.Errorf("list %v", list)
		}
	}
}

// A leftover role is reported only when its stored bytes are the upper-case
// grammar exactly: a lower-case or Kelvin-sign spelling is not a run's role.
func TestLeftoverRoleExactGrammar(t *testing.T) {
	h := newHarness(t)
	h.bound(nil)
	h.db.roles["amtest_r0000000cccc_g"] = "OLDACCOUNT"
	h.db.roles["AMTEST_R0000000DDDK_G"] = "OLDACCOUNT"
	if code := h.run(); code != exitOK {
		t.Fatalf("exit %d\n%s", code, h.out.String())
	}
	if out := h.out.String(); strings.Contains(out, "leftover role") {
		t.Errorf("a name outside the stored grammar was reported:\n%s", out)
	}
}
