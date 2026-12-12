package storetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sijms/go-ora/v2/network"
)

// The ids here are synthetic and shaped like no real OCID.
const (
	fxAdb    = "fake_adb_61"
	fxAlias  = "fakedb1_tp"
	fxDBName = "FAKEDB1"
)

const fxTNS = "fakedb1_tp = (description=(address=(protocol=tcps)(port=1522)(host=tp.example.test))(connect_data=(service_name=fake_tp.example.test)))\n"

// oraFixture is a synthetic keys directory, wallet and copy.
type oraFixture struct {
	keys, local, wallet, binding, copyFile string
}

func newOraFixture(t *testing.T) *oraFixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	base := t.TempDir()
	f := &oraFixture{keys: filepath.Join(base, "keys"), local: filepath.Join(base, "local")}
	for _, d := range []string{f.keys, f.local} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f.wallet = filepath.Join(f.keys, "agentmesh-adb-wallet")
	f.binding = filepath.Join(f.keys, "agentmesh-adb-binding.json")
	f.copyFile = filepath.Join(f.local, "test-db.json")
	f.writeWallet(t, f.wallet, fxTNS)
	sum, err := WalletDigest(f.wallet)
	if err != nil {
		t.Fatal(err)
	}
	f.writeBinding(t, map[string]any{
		"oci_region": "fakeregion", "tenancy_ocid": "fake_tenancy_0", "compartment_ocid": "fake_compartment_50",
		"adb_ocid": fxAdb, "wallet_adb_ocid": fxAdb, "wallet_sha256": sum,
	})
	f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias})
	return f
}

func (f *oraFixture) writeWallet(t *testing.T, dir, tns string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"cwallet.sso": "synthetic-wallet\n", "tnsnames.ora": tns, "sqlnet.ora": "WALLET_LOCATION = (x)\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *oraFixture) writeBinding(t *testing.T, b map[string]any) {
	t.Helper()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.binding, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f.binding, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *oraFixture) writeCopy(t *testing.T, oracle map[string]any) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"oracle": oracle, "postgres": map[string]any{"port": 55433}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.copyFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *oraFixture) target(t *testing.T) OracleTarget {
	t.Helper()
	tg, err := LoadOracleTarget(f.keys, f.local)
	if err != nil {
		t.Fatal(err)
	}
	return tg
}

// snaps lists the snapshot directories under the fixture's snapshot root.
func (f *oraFixture) snaps(t *testing.T) []string {
	t.Helper()
	es, err := os.ReadDir(filepath.Join(f.keys, ".agentmesh-wallet-snap"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestWalletDigest(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"cwallet.sso": "alpha\n", "tnsnames.ora": "beta = (x)\n", "sqlnet.ora": "gamma\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Produced by Task 3's shell pipeline (provision-test-adb.sh, wallet_sum)
	// over the same three files.
	const want = "5e50b06d6c15ee88fc8dd1e0c006cb8dd216afb507f0b4dc409a4af1ce9ba09c"
	got, err := WalletDigest(dir)
	if err != nil || got != want {
		t.Fatalf("WalletDigest = %q, %v; want %s", got, err, want)
	}
	seen := map[string]bool{want: true}
	for _, change := range []func() error{
		func() error { return os.WriteFile(filepath.Join(dir, "sqlnet.ora"), []byte("gamma2\n"), 0o600) },
		func() error { return os.WriteFile(filepath.Join(dir, "ewallet.p12"), []byte("delta\n"), 0o600) },
		func() error { return os.Remove(filepath.Join(dir, "cwallet.sso")) },
	} {
		if err := change(); err != nil {
			t.Fatal(err)
		}
		got, err := WalletDigest(dir)
		if err != nil || seen[got] {
			t.Errorf("after a change the digest is %q, %v; want a new one", got, err)
		}
		seen[got] = true
	}
	if _, err := WalletDigest(t.TempDir()); err == nil {
		t.Error("an empty directory has a digest")
	}
}

func TestSnapshotWallet(t *testing.T) {
	f := newOraFixture(t)
	want, _ := WalletDigest(f.wallet)
	dir, remove, err := SnapshotWallet(f.keys, f.wallet)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(dir) != filepath.Join(f.keys, ".agentmesh-wallet-snap") || !strings.HasPrefix(filepath.Base(dir), "snap-") {
		t.Errorf("snapshot %s is not under the snapshot root", dir)
	}
	if got, err := WalletDigest(dir); err != nil || got != want {
		t.Errorf("snapshot digest %q, %v; want %s", got, err, want)
	}
	if st, _ := os.Stat(dir); st == nil || st.Mode().Perm() != 0o700 {
		t.Errorf("snapshot mode %v, want 0700", st)
	}
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		st, _ := os.Stat(filepath.Join(dir, e.Name()))
		if st.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v, want 0600", e.Name(), st.Mode().Perm())
		}
	}
	if err := remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("remove left %s: %v", dir, err)
	}
	if err := remove(); err != nil {
		t.Errorf("a second remove: %v", err)
	}

	// A symlink, a subdirectory and a dot name in the source are refused, naming the entry.
	for _, tc := range []struct {
		entry string
		plant func(dir string) error
	}{
		{"link.ora", func(d string) error { return os.Symlink(filepath.Join(d, "sqlnet.ora"), filepath.Join(d, "link.ora")) }},
		{"sub", func(d string) error { return os.Mkdir(filepath.Join(d, "sub"), 0o700) }},
		{".hidden", func(d string) error { return os.WriteFile(filepath.Join(d, ".hidden"), nil, 0o600) }},
	} {
		g := newOraFixture(t)
		if err := tc.plant(g.wallet); err != nil {
			t.Fatal(err)
		}
		if _, _, err := SnapshotWallet(g.keys, g.wallet); err == nil || !strings.Contains(err.Error(), tc.entry) {
			t.Errorf("%s: %v, want a refusal naming it", tc.entry, err)
		}
		if s := g.snaps(t); len(s) != 0 {
			t.Errorf("%s: a refused snapshot left %v", tc.entry, s)
		}
	}

	// The sweep: a snapshot of 25 hours ago goes, one of an hour ago stays;
	// a symlink named snap-x and a directory of another name stay.
	g := newOraFixture(t)
	root := filepath.Join(g.keys, ".agentmesh-wallet-snap")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	old, recent := time.Now().Add(-25*time.Hour), time.Now().Add(-time.Hour)
	for name, when := range map[string]time.Time{"snap-old": old, "snap-recent": recent, "other": old} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(root, name), when, when); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "snap-x")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The link's target is old too: a sweep that followed the link would remove it.
	if err := os.Chtimes(outside, old, old); err != nil {
		t.Fatal(err)
	}
	_, rm, err := SnapshotWallet(g.keys, g.wallet)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rm() }()
	for name, want := range map[string]bool{"snap-old": false, "snap-recent": true, "other": true, "snap-x": true} {
		_, err := os.Lstat(filepath.Join(root, name))
		if (err == nil) != want {
			t.Errorf("after the sweep %s exists = %v, want %v", name, err == nil, want)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Errorf("the sweep reached through the symlink: %v", err)
	}
}

func TestSnapshotWallet_Root(t *testing.T) {
	// A root that is a symlink to a directory of the caller's, mode 0700,
	// holding a planted snapshot of 25 hours ago: refused naming the root,
	// nothing swept and nothing copied.
	f := newOraFixture(t)
	other := filepath.Join(t.TempDir(), "other")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	planted := filepath.Join(other, "snap-0000000000000000")
	if err := os.Mkdir(planted, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(planted, old, old); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(f.keys, ".agentmesh-wallet-snap")
	if err := os.Symlink(other, root); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SnapshotWallet(f.keys, f.wallet); err == nil || !strings.Contains(err.Error(), root) {
		t.Errorf("symlinked root: %v, want a refusal naming %s", err, root)
	}
	if es, _ := os.ReadDir(other); len(es) != 1 {
		t.Errorf("the symlinked root's target holds %d entries, want the planted one only", len(es))
	}
	// A root of mode 0755 and a root that is a regular file.
	for _, mk := range []func(string) error{
		func(p string) error { return os.Mkdir(p, 0o755) }, //nolint:gosec // a root of the wrong mode, on purpose
		func(p string) error { return os.WriteFile(p, nil, 0o600) },
	} {
		g := newOraFixture(t)
		root := filepath.Join(g.keys, ".agentmesh-wallet-snap")
		if err := mk(root); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(root, 0o755) //nolint:gosec // a root of the wrong mode, on purpose
		if _, _, err := SnapshotWallet(g.keys, g.wallet); err == nil || !strings.Contains(err.Error(), root) {
			t.Errorf("bad root: %v, want a refusal naming it", err)
		}
	}
	// The owner's rule, on the check itself.
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // the root's required mode
		t.Fatal(err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkSnapRoot(dir, fi, os.Getuid()); err != nil {
		t.Errorf("the caller's own root: %v", err)
	}
	if err := checkSnapRoot(dir, fi, os.Getuid()+1); err == nil || !strings.Contains(err.Error(), dir) {
		t.Errorf("another owner: %v, want a refusal naming the root", err)
	}
}

func TestLoadOracleTarget(t *testing.T) {
	f := newOraFixture(t)
	// The copy holds other ids and provenance: the binding wins.
	f.writeCopy(t, map[string]any{
		"wallet_dir": f.wallet, "connect": fxAlias, "adb_ocid": "fake_adb_99", "wallet_adb_ocid": "fake_adb_99", "wallet_sha256": "00",
		"account_adb_ocid": fxAdb, "identity_attr": "CON_NAME", "identity_value": "FAKEDB1", "cloud_identity_checked": true,
	})
	tg := f.target(t)
	sum, _ := WalletDigest(f.wallet)
	if tg.AdbOCID != fxAdb || tg.WalletAdbOCID != fxAdb || tg.WalletSHA256 != sum || tg.KeysDir != f.keys ||
		tg.WalletDir != f.wallet || tg.Connect != fxAlias || tg.DBName != "" {
		t.Errorf("target %+v does not take the ids from the binding and the rest from the copy", tg)
	}
	if tg.IdentityAttr != "CON_NAME" || tg.IdentityValue != "FAKEDB1" || !tg.CloudIDChecked {
		t.Errorf("identity keys not loaded for the bound id: %+v", tg)
	}
	for _, other := range []any{"fake_adb_98", nil} {
		o := map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "identity_attr": "CON_NAME", "identity_value": "FAKEDB1", "cloud_identity_checked": true}
		if other != nil {
			o["account_adb_ocid"] = other
		}
		f.writeCopy(t, o)
		tg := f.target(t)
		if tg.IdentityAttr != "" || tg.IdentityValue != "" || tg.CloudIDChecked {
			t.Errorf("account_adb_ocid %v: identity keys loaded: %+v", other, tg)
		}
	}

	// A present JSON null, an incomplete identity pair or an unknown attribute
	// is refused before anything dials.
	for name, o := range map[string]map[string]any{
		"null wallet_dir":       {"wallet_dir": nil, "connect": fxAlias},
		"null connect":          {"wallet_dir": f.wallet, "connect": nil},
		"null identity_attr":    {"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb, "identity_attr": nil, "identity_value": "FAKEDB1"},
		"null cloud flag":       {"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb, "identity_attr": "CON_NAME", "identity_value": "FAKEDB1", "cloud_identity_checked": nil},
		"attr without value":    {"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb, "identity_attr": "CON_NAME"},
		"value without attr":    {"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb, "identity_value": "FAKEDB1"},
		"empty value with attr": {"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb, "identity_attr": "CON_NAME", "identity_value": ""},
		"unknown attr":          {"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb, "identity_attr": "SERVICE_NAME", "identity_value": "FAKEDB1"},
	} {
		f.writeCopy(t, o)
		if _, err := LoadOracleTarget(f.keys, f.local); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}

	for name, spoil := range map[string]func(g *oraFixture){
		"missing":  func(g *oraFixture) { _ = os.Remove(g.binding) },
		"mode 644": func(g *oraFixture) { _ = os.Chmod(g.binding, 0o644) }, //nolint:gosec // the wrong mode, on purpose
		"symlink": func(g *oraFixture) {
			_ = os.Rename(g.binding, g.binding+".real")
			_ = os.Symlink(g.binding+".real", g.binding)
		},
		"unknown":   func(g *oraFixture) { g.rewriteBinding(t, func(m map[string]any) { m["extra"] = "x" }) },
		"empty":     func(g *oraFixture) { g.rewriteBinding(t, func(m map[string]any) { m["tenancy_ocid"] = "" }) },
		"not a str": func(g *oraFixture) { g.rewriteBinding(t, func(m map[string]any) { m["adb_ocid"] = 7 }) },
		"absent":    func(g *oraFixture) { g.rewriteBinding(t, func(m map[string]any) { delete(m, "wallet_sha256") }) },
	} {
		g := newOraFixture(t)
		spoil(g)
		if _, err := LoadOracleTarget(g.keys, g.local); err == nil || !strings.Contains(err.Error(), g.binding) {
			t.Errorf("%s: %v, want a refusal naming %s", name, err, g.binding)
		}
	}
}

func (f *oraFixture) rewriteBinding(t *testing.T, edit func(map[string]any)) {
	t.Helper()
	raw, err := os.ReadFile(f.binding)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]any{}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	edit(m)
	f.writeBinding(t, m)
}

// fakeDialer dials rc and records what it was handed.
type fakeDialer struct {
	rc         *recordingConnector
	calls      int
	walletDirs []string
	descs      []string
	before     func()
	err        error
	dbs        []*sql.DB
}

func (d *fakeDialer) dial(_ context.Context, walletDir, desc string) (*sql.DB, error) {
	d.calls++
	d.walletDirs = append(d.walletDirs, walletDir)
	d.descs = append(d.descs, desc)
	if d.before != nil {
		d.before()
	}
	if d.err != nil {
		return nil, d.err
	}
	db := sql.OpenDB(d.rc)
	d.dbs = append(d.dbs, db)
	return db, nil
}

// identityDB answers the identity queries: the cloud id and the three
// SYS_CONTEXT values.
func identityDB(cloudID any, con, uniq, name string) *recordingConnector {
	rc := newRecordingConnector("x")
	if cloudID != nil {
		rc.rows["v$pdbs"] = [][]driver.Value{{cloudID}}
	}
	rc.rows["SYS_CONTEXT"] = [][]driver.Value{{con, uniq, name}}
	return rc
}

// onlyIdentity reports whether every statement any session saw is an identity query.
func onlyIdentity(rc *recordingConnector) bool {
	for _, s := range rc.all() {
		if !strings.Contains(s, "v$pdbs") && !strings.Contains(s, "SYS_CONTEXT") {
			return false
		}
	}
	return true
}

func TestCheckTarget(t *testing.T) {
	ctx := context.Background()
	recorded := func(f *oraFixture, cloudChecked bool) OracleTarget {
		f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb,
			"identity_attr": "CON_NAME", "identity_value": "FAKEDB1", "cloud_identity_checked": cloudChecked})
		return f.target(t)
	}

	// Before dialing: each refused, the dialer never called, no snapshot left.
	for name, spoil := range map[string]func(f *oraFixture) (OracleTarget, string){
		"no binding": func(f *oraFixture) (OracleTarget, string) {
			_ = recorded(f, false)
			_ = os.Remove(f.binding)
			_, err := LoadOracleTarget(f.keys, f.local)
			if err == nil {
				t.Error("no binding: loaded")
			}
			return OracleTarget{}, fxAlias
		},
		"wallet for another id": func(f *oraFixture) (OracleTarget, string) {
			tg := recorded(f, false)
			tg.WalletAdbOCID = "fake_adb_98"
			return tg, fxAlias
		},
		"wallet file changed": func(f *oraFixture) (OracleTarget, string) {
			tg := recorded(f, false)
			_ = os.WriteFile(filepath.Join(f.wallet, "sqlnet.ora"), []byte("changed\n"), 0o600)
			return tg, fxAlias
		},
		"wallet file added": func(f *oraFixture) (OracleTarget, string) {
			tg := recorded(f, false)
			_ = os.WriteFile(filepath.Join(f.wallet, "ewallet.p12"), []byte("x\n"), 0o600)
			return tg, fxAlias
		},
		"wallet file removed": func(f *oraFixture) (OracleTarget, string) {
			tg := recorded(f, false)
			_ = os.Remove(filepath.Join(f.wallet, "sqlnet.ora"))
			return tg, fxAlias
		},
		"another connect": func(f *oraFixture) (OracleTarget, string) { return recorded(f, false), "fakedb1_low" },
		"unknown identity_attr": func(f *oraFixture) (OracleTarget, string) {
			tg := recorded(f, false)
			tg.IdentityAttr = "SERVICE_NAME"
			return tg, fxAlias
		},
		"no identity and no name": func(f *oraFixture) (OracleTarget, string) {
			tg := recorded(f, false)
			tg.IdentityAttr, tg.IdentityValue = "", ""
			return tg, fxAlias
		},
		// The review's same-name case: the name would match and the cloud id is
		// unavailable, but the wallet's provenance does not hold.
		"same name, provenance broken": func(f *oraFixture) (OracleTarget, string) {
			tg := recorded(f, false)
			tg.IdentityAttr, tg.IdentityValue, tg.DBName = "", "", fxDBName
			tg.WalletSHA256 = strings.Repeat("0", 64)
			return tg, fxAlias
		},
	} {
		f := newOraFixture(t)
		tg, connect := spoil(f)
		d := &fakeDialer{rc: identityDB(nil, "FAKEDB1", "x", "y")}
		if _, err := CheckTarget(ctx, tg, connect, d.dial); err == nil {
			t.Errorf("%s: passed", name)
		} else if !IsTargetRefused(err) {
			t.Errorf("%s: %v is not a refusal before dialing", name, err)
		}
		if d.calls != 0 || len(d.rc.all()) != 0 {
			t.Errorf("%s: dialed %d times, %d statements", name, d.calls, len(d.rc.all()))
		}
		if s := f.snaps(t); len(s) != 0 {
			t.Errorf("%s: snapshots left: %v", name, s)
		}
	}

	// After connecting: another cloud id, another identity value; refused,
	// only the identity queries were sent.
	for name, rc := range map[string]*recordingConnector{
		"another cloud id":       identityDB("fake_adb_98", "FAKEDB1", "x", "y"),
		"another identity value": identityDB(fxAdb, "OTHERDB", "x", "y"),
	} {
		f := newOraFixture(t)
		d := &fakeDialer{rc: rc}
		if _, err := CheckTarget(ctx, recorded(f, false), fxAlias, d.dial); err == nil {
			t.Errorf("%s: passed", name)
		}
		if d.calls != 1 || !onlyIdentity(rc) || len(rc.all()) == 0 {
			t.Errorf("%s: %d dials, statements %q", name, d.calls, rc.all())
		}
		if s := f.snaps(t); len(s) != 0 {
			t.Errorf("%s: snapshots left: %v", name, s)
		}
	}

	// The first-run path: the name matches and the provenance holds.
	f := newOraFixture(t)
	tg := f.target(t)
	tg.DBName = fxDBName
	d := &fakeDialer{rc: identityDB(nil, "x", "abc_fakedb1", "FAKEDB1")}
	tc, err := CheckTarget(ctx, tg, fxAlias, d.dial)
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	if tc.IdentityAttr != "DB_UNIQUE_NAME" || tc.IdentityValue != "abc_fakedb1" || tc.CloudIDChecked {
		t.Errorf("first run: %+v", tc)
	}
	_ = tc.Close()

	// The cloud id's rule.
	unavailable := map[string]func(rc *recordingConnector){
		"ORA-00942": func(rc *recordingConnector) { rc.failOn["v$pdbs"] = []error{network.NewOracleError(942)} },
		"ORA-01031": func(rc *recordingConnector) { rc.failOn["v$pdbs"] = []error{network.NewOracleError(1031)} },
		"no value":  func(*recordingConnector) {},
		"null":      func(rc *recordingConnector) { rc.rows["v$pdbs"] = [][]driver.Value{{nil}} },
	}
	for name, set := range unavailable {
		for _, checked := range []bool{false, true} {
			f := newOraFixture(t)
			rc := identityDB(nil, "FAKEDB1", "x", "y")
			set(rc)
			d := &fakeDialer{rc: rc}
			tc, err := CheckTarget(ctx, recorded(f, checked), fxAlias, d.dial)
			if checked != (err != nil) {
				t.Errorf("%s with CloudIDChecked %v: err = %v", name, checked, err)
			}
			if err == nil {
				if tc.CloudIDChecked {
					t.Errorf("%s: CloudIDChecked reported true", name)
				}
				_ = tc.Close()
			} else if !onlyIdentity(rc) {
				t.Errorf("%s: statements %q", name, rc.all())
			}
		}
	}
	for _, checked := range []bool{false, true} {
		f := newOraFixture(t)
		rc := identityDB(nil, "FAKEDB1", "x", "y")
		rc.failOn["v$pdbs"] = []error{network.NewOracleError(904)}
		d := &fakeDialer{rc: rc}
		if _, err := CheckTarget(ctx, recorded(f, checked), fxAlias, d.dial); err == nil {
			t.Errorf("ORA-00904 with CloudIDChecked %v: passed", checked)
		}
	}
	// A readable cloud id that matches is recorded as checked.
	f = newOraFixture(t)
	d = &fakeDialer{rc: identityDB(fxAdb, "FAKEDB1", "x", "y")}
	tc, err = CheckTarget(ctx, recorded(f, true), fxAlias, d.dial)
	if err != nil || !tc.CloudIDChecked {
		t.Fatalf("matching cloud id: %+v, %v", tc, err)
	}
	_ = tc.Close()
}

// The cloud id is an OCID: the database may report it in another case.
func TestCheckTarget_CloudIDCase(t *testing.T) {
	ctx := context.Background()
	f := newOraFixture(t)
	f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb,
		"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
	d := &fakeDialer{rc: identityDB(strings.ToUpper(fxAdb), "FAKEDB1", "x", "y")}
	tc, err := CheckTarget(ctx, f.target(t), fxAlias, d.dial)
	if err != nil {
		t.Fatalf("an upper-case cloud id of the bound database: %v", err)
	}
	if !tc.CloudIDChecked {
		t.Error("the cloud id was not counted as checked")
	}
	_ = tc.Close()
	d = &fakeDialer{rc: identityDB(strings.ToUpper("fake_adb_98"), "FAKEDB1", "x", "y")}
	if _, err := CheckTarget(ctx, f.target(t), fxAlias, d.dial); err == nil || !strings.Contains(err.Error(), "cloud id") {
		t.Errorf("another cloud id in upper case: %v", err)
	}
	if s := d.rc.statements(1); len(s) != 1 {
		t.Errorf("statements after another cloud id: %q; want the cloud-id read alone", s)
	}
}

// A failed dial names the class or the code, never the network error's text.
func TestCheckTarget_DialErrorText(t *testing.T) {
	f := newOraFixture(t)
	f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb,
		"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
	for _, inner := range []error{
		errors.New("dial tcp adb.example.test:1522: connect: connection refused"),
		fmt.Errorf("read tcp 192.0.2.7:5000->adb.example.test:1522: %w", driver.ErrBadConn),
	} {
		d := &fakeDialer{rc: identityDB(nil, "FAKEDB1", "x", "y"), err: inner}
		_, err := CheckTarget(context.Background(), f.target(t), fxAlias, d.dial)
		if !IsDialError(err) {
			t.Fatalf("%v: not a dial error", err)
		}
		if msg := err.Error(); strings.Contains(msg, "example.test") || strings.Contains(msg, "192.0.2.7") {
			t.Errorf("the dial error names a host or address: %s", msg)
		}
		if !errors.Is(err, inner) {
			t.Errorf("the dial error does not wrap its cause")
		}
	}
}

// The check pool keeps no idle connection beyond the pinned session.
func TestCheckTarget_NoIdle(t *testing.T) {
	f := newOraFixture(t)
	f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb,
		"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
	d := &fakeDialer{rc: identityDB(nil, "FAKEDB1", "x", "y")}
	tc, err := CheckTarget(context.Background(), f.target(t), fxAlias, d.dial)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tc.Close() }()
	if got := d.dbs[0].Stats().MaxOpenConnections; got != 1 {
		t.Errorf("max open %d, want 1", got)
	}
	_ = tc.Conn.Close()
	if got := d.dbs[0].Stats().Idle; got != 0 {
		t.Errorf("%d idle connections after the session was released, want 0", got)
	}
}

func TestCheckTarget_PinnedSession(t *testing.T) {
	ctx := context.Background()
	f := newOraFixture(t)
	f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb,
		"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
	rc := identityDB(nil, "FAKEDB1", "x", "y")
	d := &fakeDialer{rc: rc}
	tc, err := CheckTarget(ctx, f.target(t), fxAlias, d.dial)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{`GRANT CREATE SESSION TO "X"`, `DROP ROLE "Y"`} {
		if _, err := tc.Conn.ExecContext(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if rc.dials() != 1 || len(rc.statements(1)) != 4 {
		t.Fatalf("%d sessions; session 1 saw %q", rc.dials(), rc.statements(1))
	}
	rc.breakSession(1)
	if _, err := tc.Conn.ExecContext(ctx, `CREATE USER "Z" IDENTIFIED BY "x"`); err == nil {
		t.Fatal("a statement on the broken session succeeded")
	}
	if rc.dials() >= 2 && len(rc.statements(2)) != 0 {
		t.Fatalf("session 2 saw %q", rc.statements(2))
	}
	_ = tc.Close()
	tc2, err := CheckTarget(ctx, f.target(t), fxAlias, d.dial)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tc2.Close() }()
	last := rc.statements(rc.dials())
	if len(last) < 2 || !strings.Contains(last[0]+last[1], "SYS_CONTEXT") || !strings.Contains(last[0]+last[1], "v$pdbs") {
		t.Errorf("the new session's first statements are not the identity queries: %q", last)
	}
	if s := f.snaps(t); len(s) != 1 {
		t.Errorf("after one Close and one open check, snapshots %v, want one", s)
	}
}

func TestCheckTarget_Snapshot(t *testing.T) {
	ctx := context.Background()
	f := newOraFixture(t)
	f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb,
		"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
	tg := f.target(t)
	verified, _ := WalletDigest(f.wallet)
	replacement := strings.Replace(fxTNS, "tp.example.test", "evil.example.test", 1)
	d := &fakeDialer{rc: identityDB(nil, "FAKEDB1", "x", "y")}
	d.before = func() {
		// The fake replaces every file of the named wallet as its first act.
		for _, name := range []string{"cwallet.sso", "tnsnames.ora", "sqlnet.ora"} {
			body := "replaced\n"
			if name == "tnsnames.ora" {
				body = replacement
			}
			_ = os.WriteFile(filepath.Join(f.wallet, name), []byte(body), 0o600)
		}
	}
	tc, err := CheckTarget(ctx, tg, fxAlias, d.dial)
	if err != nil {
		t.Fatal(err)
	}
	handed := d.walletDirs[0]
	if handed == f.wallet || filepath.Dir(handed) != filepath.Join(f.keys, ".agentmesh-wallet-snap") {
		t.Errorf("the dialer was handed %s", handed)
	}
	if st, _ := os.Stat(handed); st == nil || st.Mode().Perm() != 0o700 {
		t.Errorf("the handed directory's mode is not 0700")
	}
	if got, _ := WalletDigest(handed); got != verified {
		t.Errorf("the handed directory's digest %s, want the verified %s", got, verified)
	}
	if !strings.Contains(d.descs[0], "tp.example.test") || strings.Contains(d.descs[0], "evil") {
		t.Errorf("the descriptor handed is not the verified wallet's: %q", d.descs[0])
	}
	if tc.WalletDir != handed || tc.Descriptor != d.descs[0] {
		t.Errorf("TargetCheck names %s, %q; want the handed ones", tc.WalletDir, tc.Descriptor)
	}
	if err := tc.Close(); err != nil {
		t.Fatal(err)
	}
	if s := f.snaps(t); len(s) != 0 {
		t.Errorf("after Close: snapshots %v", s)
	}

	// Replaced before the copy: refused before login.
	g := newOraFixture(t)
	g.writeCopy(t, map[string]any{"wallet_dir": g.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb,
		"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
	tg = g.target(t)
	g.writeWallet(t, g.wallet, replacement)
	d = &fakeDialer{rc: identityDB(nil, "FAKEDB1", "x", "y")}
	if _, err := CheckTarget(ctx, tg, fxAlias, d.dial); err == nil || d.calls != 0 {
		t.Errorf("replaced before the copy: %v, %d dials", err, d.calls)
	}
	// Changed between the copy of two files (a hook).
	g = newOraFixture(t)
	g.writeCopy(t, map[string]any{"wallet_dir": g.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb,
		"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
	tg = g.target(t)
	var once sync.Once
	snapshotCopyHook = func(string) {
		once.Do(func() {
			for _, n := range []string{"cwallet.sso", "sqlnet.ora", "tnsnames.ora"} {
				_ = os.WriteFile(filepath.Join(g.wallet, n), []byte("half replaced\n"), 0o600)
			}
		})
	}
	t.Cleanup(func() { snapshotCopyHook = nil })
	d = &fakeDialer{rc: identityDB(nil, "FAKEDB1", "x", "y")}
	if _, err := CheckTarget(ctx, tg, fxAlias, d.dial); err == nil || d.calls != 0 {
		t.Errorf("changed during the copy: %v, %d dials", err, d.calls)
	}
	if s := g.snaps(t); len(s) != 0 {
		t.Errorf("after a refusal: snapshots %v", s)
	}
}

func TestChooseIdentityAttr(t *testing.T) {
	for _, tc := range []struct {
		con, uniq, name, want string
	}{
		{"FAKEDB1", "a", "b", "CON_NAME"},
		{"x", "abc_fakedb1", "FAKEDB1", "DB_UNIQUE_NAME"},
		{"fakedb12", "xfakedb1", "fakedb1", "DB_NAME"},
		{"fakedb12", "xfakedb1", "fakedb1x", ""},
	} {
		attr, val, err := ChooseIdentityAttr([3]string{tc.con, tc.uniq, tc.name}, fxDBName)
		if tc.want == "" {
			if err == nil || !strings.Contains(err.Error(), "CON_NAME") || !strings.Contains(err.Error(), "DB_UNIQUE_NAME") || !strings.Contains(err.Error(), "DB_NAME") {
				t.Errorf("%+v: %s %v; want an error naming the three attributes", tc, attr, err)
			}
			continue
		}
		if attr != tc.want || err != nil || val == "" {
			t.Errorf("%+v: %s=%s %v; want %s", tc, attr, val, err, tc.want)
		}
	}
}

func TestAdminLoginStatus(t *testing.T) {
	for code, want := range map[int]int{1017: 6, 28000: 7, 28001: 7, 28002: 7, 28040: 0, 12514: 0} {
		base := network.NewOracleError(code)
		for _, err := range []error{
			DescribeError("storetest: dial", base),
			fmt.Errorf("x: %w", base),
			&SecondConnectError{First: DescribeError("storetest: dial", base)},
		} {
			if got := AdminLoginStatus(err); got != want {
				t.Errorf("ORA-%05d as %T: %d, want %d", code, err, got, want)
			}
		}
	}
	if AdminLoginStatus(nil) != 0 || AdminLoginStatus(&SecondConnectError{}) != 0 {
		t.Error("nil is not 0")
	}
}

func TestNoLoginAnswered(t *testing.T) {
	yes := []error{driver.ErrBadConn, io.EOF, errors.New("tls: handshake failure"),
		DescribeError("d", network.NewOracleError(12514)), network.NewOracleError(12537), network.NewOracleError(12541),
		&SecondConnectError{First: driver.ErrBadConn}}
	no := []error{nil, network.NewOracleError(1017), network.NewOracleError(28040), network.NewOracleError(3113),
		&SecondConnectError{First: nil}, &SecondConnectError{First: network.NewOracleError(28000)}}
	for _, e := range yes {
		if !NoLoginAnswered(e) {
			t.Errorf("%v: no login answered = false", e)
		}
	}
	for _, e := range no {
		if NoLoginAnswered(e) {
			t.Errorf("%v: no login answered = true", e)
		}
	}
}

// countingConnector counts Connect calls; its first call answers firstErr.
type countingConnector struct {
	n        atomic.Int32
	firstErr error
	closed   atomic.Bool
}

func (c *countingConnector) Connect(context.Context) (driver.Conn, error) {
	if c.n.Add(1) == 1 && c.firstErr != nil {
		return nil, c.firstErr
	}
	return &fakeSession{id: 1, c: newRecordingConnector("x")}, nil
}
func (c *countingConnector) Driver() driver.Driver { return fakeDriver{} }
func (c *countingConnector) Close() error          { c.closed.Store(true); return nil }

func TestOnceConnector(t *testing.T) {
	ctx := context.Background()
	inner := &countingConnector{firstErr: driver.ErrBadConn}
	db := sql.OpenDB(OnceConnector(inner))
	_, err := db.Conn(ctx)
	var sce *SecondConnectError
	if !errors.As(err, &sce) || !errors.Is(sce.First, driver.ErrBadConn) || inner.n.Load() != 1 {
		t.Fatalf("Conn after a bad first connect: %v; inner dialed %d times", err, inner.n.Load())
	}
	if errors.Is(err, driver.ErrBadConn) {
		t.Error("SecondConnectError is ErrBadConn")
	}
	_ = db.Close()
	if !inner.closed.Load() {
		t.Error("Close was not forwarded")
	}
	// Concurrent first callers: one dials, every other waits and sees First.
	slow := &countingConnector{firstErr: network.NewOracleError(28000)}
	oc := OnceConnector(slow)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); _, errs[i] = oc.Connect(ctx) }()
	}
	wg.Wait()
	if slow.n.Load() != 1 {
		t.Errorf("inner dialed %d times", slow.n.Load())
	}
	for _, e := range errs {
		if AdminLoginStatus(e) != 7 {
			t.Errorf("a caller saw %v", e)
		}
	}
}
