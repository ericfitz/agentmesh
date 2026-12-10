package storetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sijms/go-ora/v2/network"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

func mustNames(t *testing.T) RunNames {
	t.Helper()
	n, err := NewRunNames(NewRunID(time.Now()), 1)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

type callRecorder struct {
	calls    []string
	checkErr error
}

func (r *callRecorder) CreateRun(context.Context, RunNames) error {
	r.calls = append(r.calls, "CreateRun")
	return nil
}
func (r *callRecorder) DropRun(context.Context, RunNames) error {
	r.calls = append(r.calls, "DropRun")
	return nil
}
func (r *callRecorder) KillSessions(context.Context, string) error {
	r.calls = append(r.calls, "KillSessions")
	return nil
}
func (r *callRecorder) ListRunNames(context.Context) ([]string, []string, error) {
	r.calls = append(r.calls, "ListRunNames")
	return nil, nil, nil
}
func (r *callRecorder) Engine() dialect.Engine { return dialect.Postgres }
func (r *callRecorder) CheckIdentity(context.Context) error {
	r.calls = append(r.calls, "CheckIdentity")
	return r.checkErr
}

func TestRun_ChecksIdentityBeforeCreate(t *testing.T) {
	failing := &callRecorder{checkErr: errors.New("not the test database")}
	if _, err := setupRun(context.Background(), failing, mustNames(t)); !errors.Is(err, failing.checkErr) {
		t.Errorf("setup returned %v, want the check's error", err)
	}
	if slices.Contains(failing.calls, "CreateRun") {
		t.Errorf("CreateRun was called after a failed check: %v", failing.calls)
	}
	passing := &callRecorder{}
	if _, err := setupRun(context.Background(), passing, mustNames(t)); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(passing.calls, []string{"CheckIdentity", "CreateRun"}) {
		t.Errorf("calls = %v, want CheckIdentity then CreateRun", passing.calls)
	}
}

func TestMain_RefusesTooManyExtraOwners(t *testing.T) {
	if err := (Options{ExtraOwners: 100}).validate(); err == nil {
		t.Error("ExtraOwners 100 accepted")
	}
	if err := (Options{ExtraOwners: 99}).validate(); err != nil {
		t.Error(err)
	}
	if err := (Options{ExtraOwners: -1}).validate(); err == nil {
		t.Error("ExtraOwners -1 accepted")
	}
}

func TestOraAdmin_CheckIdentity(t *testing.T) {
	ctx := context.Background()
	bound := func(f *oraFixture) {
		f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb,
			"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
	}
	for name, setup := range map[string]func(f *oraFixture){
		// No machine-wide binding: CheckTarget's refusal.
		"no binding": func(f *oraFixture) { bound(f); _ = os.Remove(f.binding) },
		// The binding holds and identity_attr is empty, as before the
		// account phase: the harness never takes the first-run path.
		"no identity": func(*oraFixture) {},
		// An identity recorded for another database.
		"identity of another database": func(f *oraFixture) {
			f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": "fake_adb_98",
				"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
		},
	} {
		f := newOraFixture(t)
		setup(f)
		d := &fakeDialer{rc: identityDB(nil, "FAKEDB1", "x", "y")}
		a := newOraAdminFor(f.keys, f.local, d.dial, nil)
		err := a.CheckIdentity(ctx)
		if err == nil || d.calls != 0 {
			t.Errorf("%s: %v, %d dials; want a refusal before dialing", name, err, d.calls)
		}
		if err := a.CreateRun(ctx, mustNames(t)); !errors.Is(err, ErrNotChecked) {
			t.Errorf("%s: CreateRun: %v, want ErrNotChecked", name, err)
		}
		_ = a.close()
	}
	// The account's login answers ORA-28002 or ORA-28001.
	for _, code := range []int{28002, 28001} {
		f := newOraFixture(t)
		bound(f)
		d := &fakeDialer{rc: identityDB(nil, "FAKEDB1", "x", "y"), err: network.NewOracleError(code)}
		a := newOraAdminFor(f.keys, f.local, d.dial, nil)
		err := a.CheckIdentity(ctx)
		_ = a.close()
		if err == nil {
			t.Fatalf("ORA-%d: passed", code)
		}
		msg := err.Error()
		if !strings.Contains(msg, fmt.Sprintf("ORA-%05d", code)) || !strings.Contains(msg, "run the provisioning script while no suite is running") ||
			strings.Contains(strings.ToLower(msg), "drop") {
			t.Errorf("ORA-%d: %q", code, msg)
		}
		if s := f.snaps(t); len(s) != 0 {
			t.Errorf("ORA-%d: snapshots left %v", code, s)
		}
	}
}

func TestOraAdmin_OnlyCheckTargetDials(t *testing.T) {
	ctx := context.Background()
	f := newOraFixture(t)
	f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb,
		"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
	rc := identityDB(nil, "FAKEDB1", "x", "y")
	d := &fakeDialer{rc: rc}
	a := newOraAdminFor(f.keys, f.local, d.dial, nil)
	defer func() { _ = a.close() }()
	names := mustNames(t)
	if err := a.CheckIdentity(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.CreateRun(ctx, names); err != nil {
		t.Fatal(err)
	}
	if err := a.KillSessions(ctx, names.Runtime.Name); err != nil {
		t.Fatal(err)
	}
	if err := a.DropRun(ctx, names); err != nil {
		t.Fatal(err)
	}
	if d.calls != 1 || rc.dials() != 1 {
		t.Fatalf("dialer called %d times, %d sessions; want one", d.calls, rc.dials())
	}
	s := rc.statements(1)
	if len(s) < 6 || !strings.Contains(s[0], "v$pdbs") || !strings.Contains(s[1], "SYS_CONTEXT") {
		t.Errorf("session 1 saw %q; want the identity queries first and every statement", s)
	}
}

// A run pins the bound database of its first check: a later check against a
// replacement binding (another id with a matching wallet, or another wallet)
// is refused before any statement, and no drop or kill follows.
func TestOraAdmin_PinsBoundTarget(t *testing.T) {
	ctx := context.Background()
	for name, swap := range map[string]func(f *oraFixture){
		"another database": func(f *oraFixture) {
			f.rewriteBinding(t, func(m map[string]any) { m["adb_ocid"], m["wallet_adb_ocid"] = "fake_adb_62", "fake_adb_62" })
			f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": "fake_adb_62",
				"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
		},
		"another wallet": func(f *oraFixture) {
			if err := os.WriteFile(filepath.Join(f.wallet, "sqlnet.ora"), []byte("other\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			sum, err := WalletDigest(f.wallet)
			if err != nil {
				t.Fatal(err)
			}
			f.rewriteBinding(t, func(m map[string]any) { m["wallet_sha256"] = sum })
		},
	} {
		f := newOraFixture(t)
		f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb,
			"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
		rc := identityDB(nil, "FAKEDB1", "x", "y")
		d := &fakeDialer{rc: rc}
		a := newOraAdminFor(f.keys, f.local, d.dial, nil)
		if err := a.CheckIdentity(ctx); err != nil {
			t.Fatal(err)
		}
		swap(f)
		if err := a.CheckIdentity(ctx); err == nil || !strings.Contains(err.Error(), "first check") {
			t.Errorf("%s: re-check %v, want a refusal naming the run's first check", name, err)
		}
		names := mustNames(t)
		if err := a.DropRun(ctx, names); err == nil {
			t.Errorf("%s: DropRun passed after the refusal", name)
		}
		if err := a.KillSessions(ctx, names.Runtime.Name); err == nil {
			t.Errorf("%s: KillSessions passed after the refusal", name)
		}
		for _, q := range rc.all() {
			if strings.Contains(q, "DROP ") || strings.Contains(q, "KILL SESSION") || strings.Contains(q, "gv$session") {
				t.Errorf("%s: %q was sent", name, q)
			}
		}
		if d.calls != 1 {
			t.Errorf("%s: dialed %d times, want 1", name, d.calls)
		}
		_ = a.close()
	}
}

// Every admin of one Env shares the pin of the run's first check: a second
// admin made by Env.NewAdmin after the binding and wallet were swapped to
// another database is refused without dialing.
func TestOraAdmin_PinSharedByEnv(t *testing.T) {
	ctx := context.Background()
	f := newOraFixture(t)
	f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb,
		"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
	d := &fakeDialer{rc: identityDB(nil, "FAKEDB1", "x", "y")}
	newAdm := oraAdminFactory(f.keys, f.local, d.dial)
	first, err := newAdm()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.close() }()
	if err := first.CheckIdentity(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.wallet, "sqlnet.ora"), []byte("database b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum, err := WalletDigest(f.wallet)
	if err != nil {
		t.Fatal(err)
	}
	f.rewriteBinding(t, func(m map[string]any) {
		m["adb_ocid"], m["wallet_adb_ocid"], m["wallet_sha256"] = "fake_adb_62", "fake_adb_62", sum
	})
	f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": "fake_adb_62",
		"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
	env := &Env{newAdm: newAdm}
	second := env.NewAdmin(t)
	if err := second.CheckIdentity(ctx); err == nil || !IsTargetRefused(err) {
		t.Errorf("the second admin's check against database B: %v, want a refusal", err)
	}
	if d.calls != 1 {
		t.Errorf("dialed %d times, want 1 (none to database B)", d.calls)
	}
}

func TestRedactingConnector_Close(t *testing.T) {
	inner := &countingConnector{}
	c := &redactingConnector{inner: inner}
	cl, ok := any(c).(io.Closer)
	if !ok {
		t.Fatal("redactingConnector does not forward io.Closer")
	}
	if err := cl.Close(); err != nil || !inner.closed.Load() {
		t.Errorf("Close: %v, inner closed %v", err, inner.closed.Load())
	}
}

func TestOraAdmin_ConfigFromSnapshot(t *testing.T) {
	ctx := context.Background()
	f := newOraFixture(t)
	f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb,
		"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
	rc := identityDB(nil, "FAKEDB1", "x", "y")
	d := &fakeDialer{rc: rc}
	a := newOraAdminFor(f.keys, f.local, d.dial, nil)
	if err := a.CheckIdentity(ctx); err != nil {
		t.Fatal(err)
	}
	run, err := a.runConfig()
	if err != nil {
		t.Fatal(err)
	}
	names := mustNames(t)
	cfg := storeConfig(targets{}, run, dialect.Oracle, names.Runtime, names.Owner.Name, runtimePoolCap)
	root := filepath.Join(f.keys, SnapRootName)
	if cfg.WalletDir != d.walletDirs[0] || filepath.Dir(cfg.WalletDir) != root || cfg.WalletDir == f.wallet {
		t.Errorf("config wallet dir %s; the dialer was handed %s", cfg.WalletDir, d.walletDirs[0])
	}
	if cfg.Connect != d.descs[0] || cfg.Connect == fxAlias {
		t.Errorf("config connect %q; the dialer was handed %q", cfg.Connect, d.descs[0])
	}
	rc.breakSession(1)
	if err := a.CreateRun(ctx, names); err == nil {
		t.Fatal("CreateRun on the broken session passed")
	}
	if err := a.CheckIdentity(ctx); err != nil {
		t.Fatal(err)
	}
	run2, _ := a.runConfig()
	if run2 != run {
		t.Errorf("the run config changed after a second check: %+v", run2)
	}
	if _, err := os.Stat(run.WalletDir); err != nil {
		t.Errorf("the first check's snapshot is gone before Close: %v", err)
	}
	if d.calls != 2 {
		t.Errorf("dialer called %d times, want 2", d.calls)
	}
	if err := a.close(); err != nil {
		t.Fatal(err)
	}
	if s := f.snaps(t); len(s) != 0 {
		t.Errorf("after the admin's close the snapshot root holds %v", s)
	}
}

func TestAdmin_PinnedConnection(t *testing.T) {
	ctx := context.Background()
	rc := newRecordingConnector("agentmesh_test")
	a := newPgAdmin(testTarget("127.0.0.1"), rc)
	defer func() { _ = a.close() }()
	names := mustNames(t)

	if err := a.CreateRun(ctx, names); !errors.Is(err, ErrNotChecked) {
		t.Errorf("CreateRun before the check: %v", err)
	}
	if err := a.DropRun(ctx, names); !errors.Is(err, ErrNotChecked) {
		t.Errorf("DropRun before the check: %v", err)
	}
	if err := a.KillSessions(ctx, names.Runtime.Name); !errors.Is(err, ErrNotChecked) {
		t.Errorf("KillSessions before the check: %v", err)
	}
	for i := 1; i <= rc.dials(); i++ {
		if s := rc.statements(i); len(s) != 0 {
			t.Fatalf("session %d saw statements before the check: %d", i, len(s))
		}
	}

	if err := a.CheckIdentity(ctx); err != nil {
		t.Fatal(err)
	}
	before := len(rc.statements(1))
	if err := a.CreateRun(ctx, names); err != nil {
		t.Fatal(err)
	}
	if rc.dials() != 1 {
		t.Fatalf("CreateRun dialed %d sessions, want 1", rc.dials())
	}
	if got := len(rc.statements(1)) - before; got < 4 {
		t.Errorf("session 1 saw %d CreateRun statements, want them all", got)
	}

	rc.breakSession(1)
	fresh := mustNames(t)
	if err := a.CreateRun(ctx, fresh); err == nil {
		t.Fatal("CreateRun on a lost session succeeded")
	}
	if rc.dials() >= 2 && len(rc.statements(2)) != 0 {
		t.Fatal("a statement reached session 2 without a check")
	}
	for _, call := range []func() error{
		func() error { return a.CreateRun(ctx, fresh) },
		func() error { return a.DropRun(ctx, fresh) },
		func() error { return a.KillSessions(ctx, fresh.Runtime.Name) },
	} {
		if err := call(); !errors.Is(err, ErrNotChecked) {
			t.Errorf("after the loss: %v, want ErrNotChecked", err)
		}
	}
	if rc.dials() >= 2 && len(rc.statements(2)) != 0 {
		t.Fatal("a statement reached session 2 without a check")
	}
	if err := a.CheckIdentity(ctx); err != nil {
		t.Fatal(err)
	}
	s2 := rc.statements(2)
	if len(s2) < 1 || !strings.Contains(s2[0], "current_database()") {
		t.Errorf("session 2's first statements are not the identity queries: %q", s2)
	}
}

func TestDropRun_DoneCodes(t *testing.T) {
	done := []error{
		&network.OracleError{ErrCode: 1918},
		&network.OracleError{ErrCode: 1919},
		&network.OracleError{ErrCode: 30},
		&pgconn.PgError{Code: "3F000"},
		&pgconn.PgError{Code: "42704"},
		fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "42704"}),
	}
	notDone := []error{
		&network.OracleError{ErrCode: 1940},
		&network.OracleError{ErrCode: 942},
		&network.OracleError{ErrCode: 1031},
		&pgconn.PgError{Code: "42P01"},
		&pgconn.PgError{Code: "2BP01"},
		&pgconn.PgError{Code: "42501"},
		errors.New("ORA-01918: plain text is not a code"),
		nil,
	}
	for _, err := range done {
		if !alreadyGone(err) {
			t.Errorf("%v does not count as done", err)
		}
	}
	for _, err := range notDone {
		if alreadyGone(err) {
			t.Errorf("%v counts as done", err)
		}
	}
}

func TestDescribeError_NoText(t *testing.T) {
	host := errors.New("dial tcp 192.0.2.7:1522: adb.example.test: no route")
	for _, tc := range []struct {
		err  error
		want string
	}{
		{host, "op: no database code (*errors.errorString)"},
		{&net.OpError{Op: "dial", Err: host}, "op: network error"},
		{fmt.Errorf("w: %w", context.DeadlineExceeded), "op: deadline exceeded"},
		{DescribeError("inner", host), "op: inner: no database code (*errors.errorString)"},
	} {
		got := DescribeError("op", tc.err)
		if got.Error() != tc.want || !errors.Is(got, tc.err) {
			t.Errorf("%v: %q", tc.err, got)
		}
	}
}

func TestTargetPin_SetRefusesOther(t *testing.T) {
	var p targetPin
	a := OracleTarget{AdbOCID: "a", WalletSHA256: "x", WalletAdbOCID: "a"}
	b := OracleTarget{AdbOCID: "b", WalletSHA256: "y", WalletAdbOCID: "b"}
	if err := p.set(a); err != nil {
		t.Fatal(err)
	}
	if err := p.set(a); err != nil {
		t.Errorf("same target: %v", err)
	}
	var tr *TargetRefusedError
	if err := p.set(b); !errors.As(err, &tr) {
		t.Errorf("other target: %v", err)
	}
	if p.t.AdbOCID != "a" {
		t.Error("the pin moved")
	}
}

func TestErrorClass_Cases(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{io.EOF, "op: connection lost"},
		{fmt.Errorf("read 192.0.2.7: %w", io.ErrUnexpectedEOF), "op: connection lost"},
		{fmt.Errorf("adb.example.test: %w", network.ErrConnReset), "op: interrupted (break after a cancel)"},
		{fmt.Errorf("MARKER-host.example: %w", ErrNotChecked), "op: " + ErrNotChecked.Error()},
		{&TargetRefusedError{Err: fmt.Errorf("MARKER-host.example: %w", errPinRefused)}, "op: " + errPinRefused.Error()},
		{fmt.Errorf("x: %w", sql.ErrNoRows), "op: no row"},
		{ErrNotChecked, "op: " + ErrNotChecked.Error()},
		{&TargetRefusedError{Err: errPinRefused}, "op: " + errPinRefused.Error()},
	} {
		if got := DescribeError("op", tc.err); got.Error() != tc.want {
			t.Errorf("%T: %q, want %q", tc.err, got, tc.want)
		}
	}
}

// An Oracle check whose context ends while it runs never marks the admin checked.
func TestOraAdmin_CheckEndedCtxNotChecked(t *testing.T) {
	f := newOraFixture(t)
	f.writeCopy(t, map[string]any{"wallet_dir": f.wallet, "connect": fxAlias, "account_adb_ocid": fxAdb,
		"identity_attr": "CON_NAME", "identity_value": "FAKEDB1"})
	rc := identityDB(nil, "FAKEDB1", "x", "y")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rc.onRecord = func(q string) {
		if strings.Contains(q, "SYS_CONTEXT") {
			cancel()
		}
	}
	d := &fakeDialer{rc: rc}
	a := newOraAdminFor(f.keys, f.local, d.dial, nil)
	defer func() { _ = a.close() }()
	if err := a.CheckIdentity(ctx); err == nil {
		t.Fatal("CheckIdentity under an ended ctx passed")
	}
	if err := a.CreateRun(context.Background(), mustNames(t)); !errors.Is(err, ErrNotChecked) {
		t.Errorf("CreateRun: %v, want ErrNotChecked", err)
	}
}
