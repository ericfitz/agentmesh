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
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Synthetic values only: no id here is shaped like a real OCID.
const (
	tAdb     = "fake_adb_61"
	tAlias   = "fakedb1_tp"
	tAdminPW = "Zq8Lr2Mx7Np4Ks1Vt6Wy3Hb0" //nolint:gosec // a synthetic test password
	tns      = "fakedb1_tp = (description=(address=(protocol=tcps)(port=1522)(host=tp.example.test))(connect_data=(service_name=fake_tp.example.test)))\n"
	tRun     = "r0000000abcd"
)

// ---- the fake ADB (as ADMIN) ------------------------------------------

type fakeADB struct {
	mu       sync.Mutex
	users    map[string]bool // upper-case names
	roles    map[string]bool
	sessions map[string]int
	status   []driver.Value // the USER_USERS row; nil means no row
	connects int
	loginErr error
	rules    map[string]error // statement fragment -> its error (every time)
	breakOn  string           // a fragment from which the session answers ErrBadConn
	broken   bool
	log      []string
	lastGv   string
	killed   []string // the users whose sessions were killed
	dbaArg   string   // the role the last DBA_ROLES read bound
}

func newFakeADB() *fakeADB {
	return &fakeADB{users: map[string]bool{}, roles: map[string]bool{}, sessions: map[string]int{},
		status: []driver.Value{"OPEN"}, rules: map[string]error{}}
}

type fakeConnector struct{ db *fakeADB }

func (c *fakeConnector) Driver() driver.Driver { return fakeDriver{} }

func (c *fakeConnector) Connect(context.Context) (driver.Conn, error) {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	c.db.connects++
	if c.db.loginErr != nil {
		return nil, c.db.loginErr
	}
	return &fakeConn{db: c.db}, nil
}

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("fake: use the connector")
}

type fakeConn struct{ db *fakeADB }

func (c *fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("fake: no prepare") }
func (c *fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("fake: no transactions") }
func (c *fakeConn) Close() error                        { return nil }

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
	reDropUser = regexp.MustCompile(`^DROP USER "([A-Z0-9_]+)"`)
	reDropRole = regexp.MustCompile(`^DROP ROLE "([A-Z0-9_]+)"`)
)

func (c *fakeConn) handle(q string, args []driver.NamedValue) ([][]driver.Value, error) {
	db := c.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.broken {
		return nil, driver.ErrBadConn
	}
	if db.breakOn != "" && strings.Contains(q, db.breakOn) {
		db.broken = true
		return nil, driver.ErrBadConn
	}
	db.log = append(db.log, q)
	for frag, err := range db.rules {
		if strings.Contains(q, frag) {
			return nil, err
		}
	}
	arg := func() string {
		if len(args) > 0 {
			s, _ := args[0].Value.(string)
			return s
		}
		return ""
	}
	switch {
	case strings.Contains(q, "v$pdbs"):
		return nil, nil
	case strings.Contains(q, "SYS_CONTEXT"):
		return [][]driver.Value{{"FAKEDB1", "x_fakedb1", "FAKEDB1"}}, nil
	case strings.Contains(q, "FROM user_users"):
		if db.status == nil {
			return nil, nil
		}
		return [][]driver.Value{db.status}, nil
	case strings.Contains(q, "FROM dba_roles WHERE role = :1"):
		db.dbaArg = arg()
		n := int64(0)
		if db.roles[arg()] {
			n = 1
		}
		return [][]driver.Value{{n}}, nil
	case strings.Contains(q, "FROM all_users"):
		var rows [][]driver.Value
		for _, u := range sorted(db.users) {
			rows = append(rows, []driver.Value{u, "u"})
		}
		for _, r := range sorted(db.roles) {
			rows = append(rows, []driver.Value{r, "r"})
		}
		return rows, nil
	case strings.Contains(q, "FROM gv$session"):
		db.lastGv = arg()
		var rows [][]driver.Value
		for i := range db.sessions[arg()] {
			rows = append(rows, []driver.Value{int64(10 + i), int64(100 + i), int64(1)})
		}
		return rows, nil
	case strings.Contains(q, "KILL SESSION"):
		db.killed = append(db.killed, db.lastGv)
		if db.sessions[db.lastGv] > 0 {
			db.sessions[db.lastGv]--
		}
	case reDropUser.MatchString(q):
		n := reDropUser.FindStringSubmatch(q)[1]
		if !db.users[n] {
			return nil, network.NewOracleError(1918)
		}
		if db.sessions[n] > 0 {
			return nil, network.NewOracleError(1940)
		}
		delete(db.users, n)
	case reDropRole.MatchString(q):
		n := reDropRole.FindStringSubmatch(q)[1]
		if !db.roles[n] {
			return nil, network.NewOracleError(1919)
		}
		delete(db.roles, n)
	}
	return nil, nil
}

func sorted(m map[string]bool) []string {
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

// ---- the harness ----------------------------------------------------

type harness struct {
	t           *testing.T
	db          *fakeADB
	keys, local string
	work        string
	wallet      string
	out         bytes.Buffer
	cfg         Config
	factory     int
	openAdmin   int
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	base := t.TempDir()
	h := &harness{t: t, db: newFakeADB(), keys: filepath.Join(base, "keys"), work: filepath.Join(base, "repo")}
	h.local = filepath.Join(h.work, ".local")
	for _, d := range []string{h.keys, h.work, h.local} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(h.work, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	h.wallet = filepath.Join(h.keys, "agentmesh-adb-wallet")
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
	h.partialCopy(nil)
	h.cfg = Config{
		WorkDir: h.work, KeysDir: h.keys, AdminPW: secret.New(tAdminPW),
		AdminConnector: func(string, string) (driver.Connector, error) {
			h.factory++
			return &fakeConnector{db: h.db}, nil
		},
		OpenAdmin: func(dialect.Engine) (storetest.Admin, func() error, error) {
			h.openAdmin++
			return nil, nil, errors.New("fake: no account admin in this test")
		},
		OpenOracleAccount: func(t storetest.OracleTarget) (storetest.Admin, func() error, error) {
			h.openAdmin++
			a, c := storetest.NewOracleAdminFor(t, func(context.Context, string, string) (*sql.DB, error) {
				return sql.OpenDB(&fakeConnector{db: h.db}), nil
			})
			return a, c, nil
		},
		Now: time.Now, Out: &h.out, Err: &h.out,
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

// partialCopy is the copy of an interrupted first run after its refused
// cleanup (Task 6's TestFirstRunRecovery, second step): the script's keys,
// the four identity keys, the acceptance record and reset_as_admin, and no
// admin_user, session_limit or connector. extra overrides keys (nil deletes).
func (h *harness) partialCopy(extra map[string]any) {
	o := map[string]any{
		"wallet_dir": h.wallet, "connect": tAlias, "adb_ocid": tAdb, "wallet_adb_ocid": tAdb,
		"account_adb_ocid": tAdb, "identity_attr": "CON_NAME", "identity_value": "FAKEDB1", "cloud_identity_checked": false,
		"acceptance_run": tRun, "acceptance_created": []string{name("o"), name("u"), name("g")},
		"reset_as_admin": true,
	}
	for k, v := range extra {
		if v == nil {
			delete(o, k)
		} else {
			o[k] = v
		}
	}
	h.writeJSON(filepath.Join(h.local, "test-db.json"), map[string]any{"oracle": o, "postgres": map[string]any{"port": 55433}})
}

func name(suffix string) string { return storetest.RunName(tRun, suffix) }

// seed puts the run's three names, and an unrelated role of the same id, in
// the fake database; the runtime user has a live session.
func (h *harness) seed() {
	for _, s := range []string{"o", "u"} {
		h.db.users[strings.ToUpper(name(s))] = true
	}
	h.db.roles[strings.ToUpper(name("g"))] = true
	h.db.sessions[strings.ToUpper(name("u"))] = 1
}

func (h *harness) oracle() map[string]any {
	h.t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.local, "test-db.json"))
	if err != nil {
		h.t.Fatal(err)
	}
	var top map[string]map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		h.t.Fatal(err)
	}
	return top["oracle"]
}

func (h *harness) run(args ...string) int {
	h.out.Reset()
	return runMain(context.Background(), args, h.cfg)
}

// files digests every regular file under the keys and local directories.
func (h *harness) files() map[string][32]byte {
	out := map[string][32]byte{}
	for _, root := range []string{h.keys, h.local} {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				b, _ := os.ReadFile(p) //nolint:gosec // the test's own temporary directories
				out[p] = sha256.Sum256(b)
			}
			return nil
		})
	}
	return out
}

// sentAfterStatus lists the statements sent after the USER_USERS read.
func (h *harness) sentAfterStatus() []string {
	h.db.mu.Lock()
	defer h.db.mu.Unlock()
	for i, q := range h.db.log {
		if strings.Contains(q, "user_users") {
			return append([]string(nil), h.db.log[i+1:]...)
		}
	}
	return nil
}

func (h *harness) noSecrets() {
	h.t.Helper()
	if strings.Contains(h.out.String(), tAdminPW) {
		h.t.Error("the output holds the password")
	}
	if strings.Contains(h.out.String(), "run the provisioning script") {
		h.t.Errorf("the output holds the account's sentence: %s", h.out.String())
	}
}

// ---- tests ------------------------------------------------------------

func TestDbreset_Flags(t *testing.T) {
	h := newHarness(t)
	h.cfg.AdminConnector = func(string, string) (driver.Connector, error) {
		t.Error("a flag error dialed")
		return nil, errors.New("no")
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--engine", "postgres"}, "one of --run, --stale and --acceptance"},
		{[]string{"--engine", "postgres", "--run", tRun, "--stale"}, "only one of"},
		{[]string{"--engine", "postgres", "--stale", "--bogus"}, "--bogus"},
		{[]string{"--engine", "mysql", "--stale"}, "mysql"},
		{[]string{"--stale"}, "--engine"},
		{[]string{"--engine", "postgres", "--run", "r0000000ABCD"}, "r0000000ABCD"},
		{[]string{"--engine", "postgres", "--run"}, "--run"},
		{[]string{"--engine", "postgres", "--acceptance", tRun}, "--acceptance"},
		{[]string{"--engine", "postgres", "--stale", "--as-admin"}, "--as-admin"},
		{[]string{"--engine", "postgres", "--stale", "--stale"}, "--stale"},
	} {
		if code := h.run(tc.args...); code != exitUsage || !strings.Contains(h.out.String(), tc.want) {
			t.Errorf("%v: exit %d, output %q, want 2 naming %q", tc.args, code, h.out.String(), tc.want)
		}
	}
	// --as-admin needs reset_as_admin: true.
	for _, v := range []any{false, nil, "true"} {
		h.partialCopy(map[string]any{"reset_as_admin": v})
		if code := h.run("--engine", "oracle", "--stale", "--as-admin"); code != exitUsage || !strings.Contains(h.out.String(), "reset_as_admin") {
			t.Errorf("reset_as_admin %v: exit %d %q", v, code, h.out.String())
		}
	}
	if h.factory != 0 || h.openAdmin != 0 {
		t.Errorf("a refused command reached an admin: %d %d", h.factory, h.openAdmin)
	}
	// Over the partial copy, --acceptance --as-admin passes the flag check and
	// the loader returns the identity.
	h.partialCopy(nil)
	opts, code := parseArgs([]string{"--engine", "oracle", "--acceptance", tRun, "--as-admin"}, h.cfg)
	if code != 0 || !opts.asAdmin || opts.acceptance != tRun {
		t.Fatalf("parse: %+v %d", opts, code)
	}
	if code := checkAsAdmin(h.local, h.cfg); code != 0 {
		t.Fatalf("flag check: %d %s", code, h.out.String())
	}
	tg, err := storetest.LoadOracleTarget(h.keys, h.local)
	if err != nil || tg.IdentityAttr != "CON_NAME" || tg.IdentityValue != "FAKEDB1" {
		t.Fatalf("target %+v, %v", tg, err)
	}
}

func TestDbreset_AsAdmin(t *testing.T) {
	t.Run("reset on the partial copy", func(t *testing.T) {
		h := newHarness(t)
		h.seed()
		before := h.oracle()
		if code := h.run("--engine", "oracle", "--acceptance", tRun, "--as-admin"); code != 0 {
			t.Fatalf("exit %d\n%s", code, h.out.String())
		}
		if h.db.connects != 1 || h.factory != 1 {
			t.Errorf("dialed %d times (factory %d), want once", h.db.connects, h.factory)
		}
		if len(h.db.users) != 0 || h.db.roles[strings.ToUpper(name("g"))] {
			t.Errorf("left users %v roles %v", h.db.users, h.db.roles)
		}
		listed := []string{strings.ToUpper(name("o")), strings.ToUpper(name("u")), strings.ToUpper(name("g"))}
		for _, q := range h.sentAfterStatus() {
			for _, re := range []*regexp.Regexp{reDropUser, reDropRole} {
				if m := re.FindStringSubmatch(q); m != nil && !slices.Contains(listed, m[1]) {
					t.Errorf("a drop of another name: %s", q)
				}
			}
		}
		if !slices.Equal(h.db.killed, []string{strings.ToUpper(name("u"))}) {
			t.Errorf("killed the sessions of %v", h.db.killed)
		}
		after := h.oracle()
		delete(before, "acceptance_run")
		delete(before, "acceptance_created")
		b1, _ := json.Marshal(before)
		b2, _ := json.Marshal(after)
		if !bytes.Equal(b1, b2) || after["reset_as_admin"] != true {
			t.Errorf("the copy changed beyond the record:\n%s\n%s", b1, b2)
		}
		h.noSecrets()
	})
	t.Run("without --as-admin, refused before any dial", func(t *testing.T) {
		h := newHarness(t)
		h.cfg.OpenOracleAccount = func(t storetest.OracleTarget) (storetest.Admin, func() error, error) {
			h.openAdmin++
			return storetest.OpenOracleAdminFor(func(string) string { return "" }, h.work, t)
		}
		if code := h.run("--engine", "oracle", "--acceptance", tRun); code != exitFail || !strings.Contains(h.out.String(), "admin_user") {
			t.Errorf("exit %d %q", code, h.out.String())
		}
		if h.factory != 0 || h.db.connects != 0 {
			t.Error("dialed")
		}
	})
	steps := []struct {
		name   string
		err    error
		status []driver.Value
		code   int
	}{
		{"ORA-01017", network.NewOracleError(1017), nil, exitAdminPW},
		{"ORA-28000", network.NewOracleError(28000), nil, exitAdminLocked},
		{"ORA-28001", network.NewOracleError(28001), nil, exitAdminLocked},
		{"ORA-28002", network.NewOracleError(28002), nil, exitAdminLocked},
		{"EXPIRED(GRACE)", nil, []driver.Value{"EXPIRED(GRACE)"}, exitAdminLocked},
	}
	for _, tc := range steps {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.seed()
			h.db.loginErr = tc.err
			if tc.status != nil {
				h.db.status = tc.status
			}
			files := h.files()
			code := h.run("--engine", "oracle", "--acceptance", tRun, "--as-admin")
			out := h.out.String()
			if code != tc.code {
				t.Fatalf("exit %d, want %d\n%s", code, tc.code, out)
			}
			if h.db.connects != 1 {
				t.Errorf("dialed %d times", h.db.connects)
			}
			if len(h.sentAfterStatus()) != 0 || len(h.db.users) != 2 {
				t.Errorf("sent after the status read: %v", h.sentAfterStatus())
			}
			if !maps(files, h.files()) {
				t.Error("a file was written")
			}
			binding := filepath.Join(h.keys, storetest.BindingFile)
			if !strings.Contains(out, "open the database whose OCID equals adb_ocid in "+binding) || strings.Contains(out, tAdb) {
				t.Errorf("the step's first sentence, or an id: %s", out)
			}
			if !strings.Contains(out, "run the same dbreset command again") || strings.Contains(out, "run the script again") || strings.Contains(out, "provision-test-adb") {
				t.Errorf("the step's end: %s", out)
			}
			admin := filepath.Join(h.keys, "AGENTMESH_TEST_ADB_ADMIN_PW")
			switch tc.code {
			case exitAdminPW:
				if !strings.Contains(out, "to the value already in "+admin) || !strings.Contains(out, "If the console refuses that value") {
					t.Errorf("status 6 step: %s", out)
				}
			case exitAdminLocked:
				if strings.Contains(out, "value already in") {
					t.Errorf("status 7 says to set the old value: %s", out)
				}
				for _, w := range []string{"24 letters and digits", "never in or by an agent's session", "in an editor in your own terminal, not with a shell command",
					"no backup or swap file in " + h.keys, "export AGENTMESH_TEST_ADB_ADMIN_PW='<password>'", "no tool writes this file"} {
					if !strings.Contains(out, w) {
						t.Errorf("status 7 step lacks %q: %s", w, out)
					}
				}
			}
			h.noSecrets()
		})
	}
	t.Run("ErrBadConn at the first dial", func(t *testing.T) {
		h := newHarness(t)
		h.db.loginErr = driver.ErrBadConn
		code := h.run("--engine", "oracle", "--acceptance", tRun, "--as-admin")
		if code != exitConn || h.db.connects != 1 || !strings.Contains(h.out.String(), "one login attempt may have counted against ADMIN") {
			t.Errorf("exit %d, dials %d\n%s", code, h.db.connects, h.out.String())
		}
		h.noSecrets()
	})
	t.Run("ORA-12514 is neither 6 nor 7", func(t *testing.T) {
		h := newHarness(t)
		h.db.loginErr = network.NewOracleError(12514)
		if code := h.run("--engine", "oracle", "--acceptance", tRun, "--as-admin"); code != exitConn || h.db.connects != 1 {
			t.Errorf("exit %d, dials %d", code, h.db.connects)
		}
	})
	for _, tc := range []struct {
		name   string
		status []driver.Value
		rule   error
		want   string
	}{
		{"LOCKED(TIMED)", []driver.Value{"LOCKED(TIMED)"}, nil, "LOCKED(TIMED)"},
		{"no row", nil, nil, "no row"},
		{"a failed read", []driver.Value{"OPEN"}, network.NewOracleError(942), "ORA-00942"},
	} {
		t.Run("status "+tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.seed()
			h.db.status = tc.status
			if tc.rule != nil {
				h.db.rules["user_users"] = tc.rule
			}
			code := h.run("--engine", "oracle", "--acceptance", tRun, "--as-admin")
			if code != exitFail || !strings.Contains(h.out.String(), tc.want) || len(h.sentAfterStatus()) != 0 || h.db.connects != 1 {
				t.Errorf("exit %d, after %v\n%s", code, h.sentAfterStatus(), h.out.String())
			}
		})
	}
	t.Run("a session broken after the check", func(t *testing.T) {
		h := newHarness(t)
		h.seed()
		h.db.breakOn = "gv$session"
		code := h.run("--engine", "oracle", "--acceptance", tRun, "--as-admin")
		if code == 0 || h.db.connects != 1 {
			t.Errorf("exit %d, dials %d\n%s", code, h.db.connects, h.out.String())
		}
		if _, ok := h.oracle()["acceptance_run"]; !ok {
			t.Error("the record was removed after a failed run")
		}
	})
	t.Run("--stale as ADMIN reads DBA_ROLES and drops a lone role", func(t *testing.T) {
		h := newHarness(t)
		old := storetest.NewRunID(time.Now().Add(-5 * time.Hour))
		h.db.roles[strings.ToUpper(storetest.RunName(old, "g"))] = true
		h.db.roles[strings.ToUpper(name("g"))] = true // tRun encodes 1970: stale too
		if code := h.run("--engine", "oracle", "--stale", "--as-admin"); code != 0 {
			t.Fatalf("exit %d\n%s", code, h.out.String())
		}
		if len(h.db.roles) != 0 || h.db.connects != 1 {
			t.Errorf("roles %v dials %d", h.db.roles, h.db.connects)
		}
		var listed bool
		for _, q := range h.db.log {
			listed = listed || strings.Contains(q, "dba_roles")
		}
		if !listed {
			t.Error("the roles were not read from DBA_ROLES")
		}
		if h.oracle()["reset_as_admin"] != true {
			t.Error("the flag changed")
		}
	})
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

// TestDbreset_Acceptance: the record's checks; each refusal names the key
// and drops nothing.
func TestDbreset_Acceptance(t *testing.T) {
	t.Run("a partial record (owner only) leaves the unrelated role", func(t *testing.T) {
		h := newHarness(t)
		h.seed()
		h.partialCopy(map[string]any{"acceptance_created": []string{name("o")}})
		if code := h.run("--engine", "oracle", "--acceptance", tRun, "--as-admin"); code != 0 {
			t.Fatalf("exit %d\n%s", code, h.out.String())
		}
		if h.db.users[strings.ToUpper(name("o"))] || !h.db.users[strings.ToUpper(name("u"))] || !h.db.roles[strings.ToUpper(name("g"))] {
			t.Errorf("users %v roles %v", h.db.users, h.db.roles)
		}
		if _, ok := h.oracle()["acceptance_run"]; ok {
			t.Error("the record is kept")
		}
	})
	refusals := []struct {
		name  string
		extra map[string]any
		key   string
	}{
		{"another run id", map[string]any{"acceptance_run": "r0000000wxyz"}, "acceptance_run"},
		{"a list without its run id", map[string]any{"acceptance_run": nil}, "acceptance_created"},
		{"a run id without its list", map[string]any{"acceptance_created": nil}, "acceptance_created"},
		{"a malformed list", map[string]any{"acceptance_created": "nope"}, "acceptance_created"},
		{"a name of another run", map[string]any{"acceptance_created": []string{storetest.RunName("r0000000wxyz", "o")}}, "acceptance_created"},
		{"an extra owner listed", map[string]any{"acceptance_created": []string{name("a1o")}}, "acceptance_created"},
		{"another database", map[string]any{"account_adb_ocid": "fake_adb_99"}, "account_adb_ocid"},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.seed()
			h.partialCopy(tc.extra)
			files := h.files()
			code := h.run("--engine", "oracle", "--acceptance", tRun, "--as-admin")
			if code != exitFail || !strings.Contains(h.out.String(), tc.key) {
				t.Errorf("exit %d %q", code, h.out.String())
			}
			if h.db.connects != 0 || !maps(files, h.files()) || len(h.db.users) != 2 {
				t.Errorf("dialed %d, or a file or name changed", h.db.connects)
			}
		})
	}
	t.Run("a missing record does nothing", func(t *testing.T) {
		h := newHarness(t)
		h.partialCopy(map[string]any{"acceptance_run": nil, "acceptance_created": nil})
		files := h.files()
		if code := h.run("--engine", "oracle", "--acceptance", tRun, "--as-admin"); code != 0 || h.db.connects != 0 || !maps(files, h.files()) {
			t.Errorf("exit %d dials %d\n%s", code, h.db.connects, h.out.String())
		}
	})
	t.Run("an empty list removes both keys and drops nothing", func(t *testing.T) {
		h := newHarness(t)
		h.seed()
		h.partialCopy(map[string]any{"acceptance_created": []string{}})
		if code := h.run("--engine", "oracle", "--acceptance", tRun, "--as-admin"); code != 0 {
			t.Fatalf("exit %d\n%s", code, h.out.String())
		}
		o := h.oracle()
		_, r := o["acceptance_run"]
		_, c := o["acceptance_created"]
		if r || c || len(h.db.users) != 2 || o["reset_as_admin"] != true || h.db.connects != 1 {
			t.Errorf("copy %v users %v dials %d", o, h.db.users, h.db.connects)
		}
	})
	t.Run("an empty list still checks the identity first", func(t *testing.T) {
		h := newHarness(t)
		h.partialCopy(map[string]any{"acceptance_created": []string{}, "identity_value": "OTHERDB"})
		if code := h.run("--engine", "oracle", "--acceptance", tRun, "--as-admin"); code != exitFail {
			t.Errorf("exit %d\n%s", code, h.out.String())
		}
		if _, ok := h.oracle()["acceptance_run"]; !ok {
			t.Error("the keys were removed after a failed identity check")
		}
	})
	t.Run("a record rewritten meanwhile is not removed", func(t *testing.T) {
		h := newHarness(t)
		h.seed()
		var once sync.Once
		orig := h.cfg.AdminConnector
		h.cfg.AdminConnector = func(w, d string) (driver.Connector, error) {
			once.Do(func() { h.partialCopy(map[string]any{"acceptance_run": "r0000000wxyz"}) })
			return orig(w, d)
		}
		if code := h.run("--engine", "oracle", "--acceptance", tRun, "--as-admin"); code != exitFail {
			t.Errorf("exit %d\n%s", code, h.out.String())
		}
		if h.oracle()["acceptance_run"] != "r0000000wxyz" {
			t.Error("the newer record was removed")
		}
	})
	for name, change := range map[string]map[string]any{
		"a list that grew meanwhile": {"acceptance_created": []string{name("o"), name("u"), name("g"), name("o")}},
		"another database meanwhile": {"account_adb_ocid": "fake_adb_99"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.seed()
			h.cfg.afterRecord = func() { h.partialCopy(change) }
			code := h.run("--engine", "oracle", "--acceptance", tRun, "--as-admin")
			if code != exitFail || !strings.Contains(h.out.String(), "changed during the reset") {
				t.Errorf("exit %d\n%s", code, h.out.String())
			}
			if _, ok := h.oracle()["acceptance_run"]; !ok {
				t.Error("the changed record was removed")
			}
		})
	}
	t.Run("a record already removed by another reset", func(t *testing.T) {
		h := newHarness(t)
		h.seed()
		h.cfg.afterRecord = func() { h.partialCopy(map[string]any{"acceptance_run": nil, "acceptance_created": nil}) }
		code := h.run("--engine", "oracle", "--acceptance", tRun, "--as-admin")
		if code != 0 || !strings.Contains(h.out.String(), "already removed by another reset") {
			t.Errorf("exit %d\n%s", code, h.out.String())
		}
	})
}

// TestSteps_MatchScript pins the steps' shared words to the provisioning
// script's, so the two cannot drift.
func TestSteps_MatchScript(t *testing.T) {
	raw, err := os.ReadFile("../../scripts/provision-test-adb.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	get := func(v string) string {
		m := regexp.MustCompile(`(?m)^` + v + `="((?:[^"\\]|\\.)*)"$`).FindStringSubmatch(src)
		if m == nil {
			t.Fatalf("%s not found in the script", v)
		}
		return strings.NewReplacer(`\"`, `"`, "$binding_file", "B/agentmesh-adb-binding.json",
			"$admin_file", "B/AGENTMESH_TEST_ADB_ADMIN_PW", "$admin_key", "AGENTMESH_TEST_ADB_ADMIN_PW", "$keys_dir", "B").Replace(m[1])
	}
	if got, want := ocidCheck("B"), get("ocid_check"); got != want {
		t.Errorf("ocid check:\n got %s\nwant %s", got, want)
	}
	if got, want := newPasswordStep("B")+"; then run the script again", get("newpw_step"); got != want {
		t.Errorf("new password step:\n got %s\nwant %s", got, want)
	}
}

// TestRunMain_PrintsResult: a plain reset through the account's admin prints
// what it dropped.
func TestRunMain_PrintsResult(t *testing.T) {
	h := newHarness(t)
	h.cfg.OpenAdmin = func(dialect.Engine) (storetest.Admin, func() error, error) {
		return &fakeAccount{}, func() error { return nil }, nil
	}
	if code := h.run("--engine", "postgres", "--run", tRun); code != 0 || !strings.Contains(h.out.String(), name("o")) {
		t.Errorf("exit %d %q", code, h.out.String())
	}
	if code := h.run("--engine", "postgres", "--stale"); code != 0 {
		t.Errorf("stale: exit %d %q", code, h.out.String())
	}
}

type fakeAccount struct{ dropped bool }

func (f *fakeAccount) CreateRun(context.Context, storetest.RunNames) error { return nil }
func (f *fakeAccount) DropRun(context.Context, storetest.RunNames) error {
	f.dropped = true
	return nil
}
func (f *fakeAccount) KillSessions(context.Context, string) error { return nil }
func (f *fakeAccount) Engine() dialect.Engine                     { return dialect.Postgres }
func (f *fakeAccount) CheckIdentity(context.Context) error        { return nil }
func (f *fakeAccount) ListRunNames(context.Context) ([]string, []string, error) {
	if f.dropped {
		return nil, nil, nil
	}
	return []string{name("o")}, nil, nil
}

// TestDbreset_OneTarget: the binding and the copy rewritten between the
// record's check and the login change nothing: the target read with the
// record is the one dialed and checked, on both paths.
func TestDbreset_OneTarget(t *testing.T) {
	for _, asAdmin := range []bool{true, false} {
		t.Run(fmt.Sprintf("as-admin=%v", asAdmin), func(t *testing.T) {
			h := newHarness(t)
			h.seed()
			h.cfg.afterRecord = func() {
				h.partialCopy(map[string]any{"identity_value": "OTHERDB", "connect": "other_tp"})
				h.writeJSON(filepath.Join(h.keys, storetest.BindingFile), map[string]any{
					"oci_region": "fakeregion", "tenancy_ocid": "fake_tenancy_0", "compartment_ocid": "fake_compartment_50",
					"adb_ocid": "fake_adb_99", "wallet_adb_ocid": "fake_adb_99", "wallet_sha256": "0",
				})
			}
			args := []string{"--engine", "oracle", "--acceptance", tRun}
			if asAdmin {
				args = append(args, "--as-admin")
			}
			if code := h.run(args...); code != 0 {
				t.Fatalf("exit %d\n%s", code, h.out.String())
			}
			if len(h.db.users) != 0 || h.db.connects != 1 {
				t.Errorf("users %v dials %d", h.db.users, h.db.connects)
			}
		})
	}
}

// TestDbreset_InferredRole: DROP ROLE answered ORA-01924 (the absence only
// inferred). As ADMIN, DBA_ROLES decides; as the account, the record stays.
func TestDbreset_InferredRole(t *testing.T) {
	role := strings.ToUpper(name("g"))
	for _, tc := range []struct {
		name     string
		asAdmin  bool
		present  bool
		readErr  error
		code     int
		keysKept bool
		want     string
	}{
		{"ADMIN, absent", true, false, nil, 0, false, ""},
		{"ADMIN, present", true, true, nil, exitFail, true, name("g")},
		{"ADMIN, read fails", true, false, network.NewOracleError(942), exitFail, true, name("g")},
		{"account", false, false, nil, exitFail, true, "--acceptance " + tRun + " --as-admin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.seed()
			if !tc.present {
				delete(h.db.roles, role)
			}
			h.db.rules["DROP ROLE"] = network.NewOracleError(1924)
			if tc.readErr != nil {
				h.db.rules["dba_roles WHERE role"] = tc.readErr
			}
			before := h.oracle()
			args := []string{"--engine", "oracle", "--acceptance", tRun}
			if tc.asAdmin {
				args = append(args, "--as-admin")
			}
			code := h.run(args...)
			if code != tc.code || !strings.Contains(h.out.String(), tc.want) || h.db.connects != 1 {
				t.Errorf("exit %d, dials %d\n%s", code, h.db.connects, h.out.String())
			}
			after := h.oracle()
			if tc.keysKept {
				b1, _ := json.Marshal(before)
				b2, _ := json.Marshal(after)
				if !bytes.Equal(b1, b2) {
					t.Errorf("the record changed:\n%s\n%s", b1, b2)
				}
			} else if _, ok := after["acceptance_run"]; ok {
				t.Error("the record was kept")
			}
			if !tc.asAdmin && !strings.Contains(h.out.String(), name("g")) {
				t.Errorf("the account case does not name the role: %s", h.out.String())
			}
			if tc.asAdmin && tc.readErr == nil && h.db.dbaArg != role {
				t.Errorf("DBA_ROLES read bound %q", h.db.dbaArg)
			}
		})
	}
}
