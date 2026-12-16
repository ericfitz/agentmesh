package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestParse(t *testing.T) {
	dir := t.TempDir()
	good := []string{"create", "--dir", dir, "--listen", "127.0.0.1:8431", "--bootstrap-file", filepath.Join(dir, "b.yaml")}
	if _, err := parse(good); err != nil {
		t.Fatalf("a good command line: %v", err)
	}
	bad := map[string][]string{
		"no subcommand":      {},
		"unknown subcommand": {"drop", "--dir", dir},
		"unknown flag":       {"create", "--dir", dir, "--listen", "127.0.0.1:1", "--bootstrap-file", "/x", "--bogus", "1"},
		"a flag twice":       append(append([]string{}, good...), "--dir", dir),
		"missing value":      {"create", "--dir"},
		"relative dir":       {"create", "--dir", "rel", "--listen", "127.0.0.1:8431", "--bootstrap-file", "/x"},
		"quote in a path":    {"create", "--dir", "/tmp/a'b", "--listen", "127.0.0.1:8431", "--bootstrap-file", "/x"},
		"host name listen":   {"create", "--dir", dir, "--listen", "localhost:8431", "--bootstrap-file", "/x"},
		"non-loopback":       {"create", "--dir", dir, "--listen", "10.0.0.1:8431", "--bootstrap-file", "/x"},
		"port 0":             {"create", "--dir", dir, "--listen", "127.0.0.1:0", "--bootstrap-file", "/x"},
		"port out of range":  {"create", "--dir", dir, "--listen", "127.0.0.1:70000", "--bootstrap-file", "/x"},
		"no bootstrap":       {"create", "--dir", dir, "--listen", "127.0.0.1:8431"},
	}
	for name, args := range bad {
		if _, err := parse(args); err == nil {
			t.Errorf("%s: want an error, got none", name)
		}
	}
}

func TestRun_UsageExit(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"create"}, func(string) string { return "" }, &out, &errb); code != exitUsage {
		t.Fatalf("exit %d, want %d (usage)", code, exitUsage)
	}
}

// The files the tool writes are ones the server accepts: config.Load refuses
// an unknown key, a repeated key and a value out of range.
func TestConfig_ServerAcceptsBoth(t *testing.T) {
	dir := t.TempDir()
	boot := filepath.Join(dir, "bootstrap.yaml")
	o := options{dir: dir, listen: "127.0.0.1:8431", bootstrap: boot}
	connect := "host='127.0.0.1' port=55433 dbname='agentmesh_test' sslmode=disable"
	owner, runtime, role := "amtest_r0123456789a_o", "amtest_r0123456789a_u", "amtest_r0123456789a_g"
	for _, f := range []string{"owner.pw", "runtime.pw"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("pw-for-the-test\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(boot, []byte("version: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	apply := renderConfig(o, connect, owner, filepath.Join(dir, "owner.pw"), owner, role, false)
	serve := renderConfig(o, connect, runtime, filepath.Join(dir, "runtime.pw"), owner, role, true)
	for _, c := range []struct{ name, text string }{{"apply", apply}, {"serve", serve}} {
		seen := map[string]bool{}
		for _, line := range strings.Split(strings.TrimSpace(c.text), "\n") {
			key, _, _ := strings.Cut(line, ":")
			if seen[key] {
				t.Errorf("%s.yaml repeats the key %s", c.name, key)
			}
			seen[key] = true
		}
		p := filepath.Join(dir, c.name+".yaml")
		if err := os.WriteFile(p, []byte(c.text), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(p, nil)
		if err != nil {
			t.Fatalf("config.Load %s.yaml: %v", c.name, err)
		}
		if cfg.DBOwner != owner || !cfg.DBAllowPlaintext {
			t.Errorf("%s.yaml: owner %q plaintext %v", c.name, cfg.DBOwner, cfg.DBAllowPlaintext)
		}
		if c.name == "apply" && (cfg.DBRuntimeRole != role || cfg.DBUser != owner) {
			t.Errorf("apply.yaml: role %q user %q, want the owner's login and the runtime role", cfg.DBRuntimeRole, cfg.DBUser)
		}
		if c.name == "serve" {
			if cfg.DBUser != runtime || cfg.BootstrapFile != boot || cfg.Listen != o.listen {
				t.Errorf("serve.yaml: user %q bootstrap %q listen %q", cfg.DBUser, cfg.BootstrapFile, cfg.Listen)
			}
			if cfg.WatchMax.Seconds() != 5 || cfg.RateAuthPerMinute < 100000 || cfg.RateRequestsPerMinute < 100000 {
				t.Errorf("serve.yaml: limits %v %d %d are not the fuzzer's", cfg.WatchMax, cfg.RateAuthPerMinute, cfg.RateRequestsPerMinute)
			}
		}
	}
}

func TestWriteFile_Mode600AndNeverReplaces(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := writeFile(p, "one\n"); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", st.Mode().Perm())
	}
	if err := writeFile(p, "two\n"); err == nil {
		t.Error("a second write replaced the file")
	}
	b, err := os.ReadFile(p) //nolint:gosec // the test's own temporary file
	if err != nil || string(b) != "one\n" {
		t.Errorf("content %q (%v), want the first write", b, err)
	}
}

func TestReadTarget(t *testing.T) {
	write := func(body string) string {
		d := t.TempDir()
		if err := os.WriteFile(filepath.Join(d, "test-db.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return d
	}
	got, err := readTarget(write(`{"postgres":{"host":"127.0.0.1","port":55433,"database":"agentmesh_test","admin_user":"am_test_admin"},"oracle":{}}`))
	if err != nil || got.Port != 55433 || got.Database != "agentmesh_test" {
		t.Fatalf("a good file: %+v, %v", got, err)
	}
	for name, body := range map[string]string{
		"no postgres key": `{"oracle":{}}`,
		"remote host":     `{"postgres":{"host":"10.1.2.3","port":5432,"database":"d"}}`,
		"host name":       `{"postgres":{"host":"localhost","port":5432,"database":"d"}}`,
		"bad port":        `{"postgres":{"host":"127.0.0.1","port":0,"database":"d"}}`,
		"quote in the db": `{"postgres":{"host":"127.0.0.1","port":5432,"database":"d'x"}}`,
		"not an object":   `{"postgres":5}`,
		"not json":        `nope`,
	} {
		if _, err := readTarget(write(body)); err == nil {
			t.Errorf("%s: want an error, got none", name)
		}
	}
}

// fakeAdmin is a storetest.Admin that records its calls and answers CreateRun
// and DropRun with the errors it was given.
type fakeAdmin struct {
	calls     []string
	createErr error
	dropErr   error
	checkErrs []error // one answer per CheckIdentity call, nil when exhausted
	dropped   storetest.RunNames
}

func (f *fakeAdmin) CreateRun(_ context.Context, _ storetest.RunNames) error {
	f.calls = append(f.calls, "create")
	return f.createErr
}

func (f *fakeAdmin) DropRun(ctx context.Context, n storetest.RunNames) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.calls = append(f.calls, "drop")
	f.dropped = n
	return f.dropErr
}

func (f *fakeAdmin) KillSessions(context.Context, string) error { return nil }

func (f *fakeAdmin) CheckIdentity(context.Context) error {
	f.calls = append(f.calls, "check")
	if len(f.checkErrs) == 0 {
		return nil
	}
	err := f.checkErrs[0]
	f.checkErrs = f.checkErrs[1:]
	return err
}

func (f *fakeAdmin) ListRunNames(context.Context) (users, roles []string, err error) {
	return nil, nil, nil
}
func (f *fakeAdmin) Engine() dialect.Engine { return dialect.Postgres }

func testOptions(t *testing.T) options {
	t.Helper()
	return options{dir: t.TempDir(), listen: "127.0.0.1:1", bootstrap: "/nonexistent/bootstrap.yaml"}
}

func TestCreateRun_PartialFailureChecksIdentityAndDropsWhatWasMade(t *testing.T) {
	made, err := storetest.NewRunNames("rpartial0001", 0)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeAdmin{createErr: &storetest.CreateRunError{Created: made, Err: errors.New("create schema failed")}}
	o := testOptions(t)
	err = createRun(o, f, target{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "create schema failed") {
		t.Fatalf("err = %v, want the create error", err)
	}
	// check (before the run), create, then check again and drop on a fresh context.
	if got := strings.Join(f.calls, ","); got != "check,create,check,drop" {
		t.Errorf("calls = %s, want check,create,check,drop", got)
	}
	if f.dropped.RunID != made.RunID {
		t.Errorf("dropped run %q, want %q", f.dropped.RunID, made.RunID)
	}
	if _, err := os.Stat(filepath.Join(o.dir, "run-id")); err != nil {
		t.Errorf("run-id must stay so the caller can drop the run: %v", err)
	}
}

func TestCreateRun_PartialFailureWithFailedIdentityCheckDropsNothing(t *testing.T) {
	made, _ := storetest.NewRunNames("rpartial0002", 0)
	f := &fakeAdmin{
		createErr: &storetest.CreateRunError{Created: made, Err: errors.New("create schema failed")},
		checkErrs: []error{nil, errors.New("wrong admin")},
	}
	err := createRun(testOptions(t), f, target{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "create schema failed") || !strings.Contains(err.Error(), "wrong admin") {
		t.Fatalf("err = %v, want both the create and the identity errors", err)
	}
	if strings.Contains(strings.Join(f.calls, ","), "drop") {
		t.Errorf("calls = %v: a failed identity check must not be followed by a drop", f.calls)
	}
}

func TestCreateRun_FailedDropIsReportedWithTheCreateError(t *testing.T) {
	made, _ := storetest.NewRunNames("rpartial0003", 0)
	f := &fakeAdmin{
		createErr: &storetest.CreateRunError{Created: made, Err: errors.New("create schema failed")},
		dropErr:   errors.New("drop role failed"),
	}
	err := createRun(testOptions(t), f, target{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "create schema failed") || !strings.Contains(err.Error(), "drop role failed") {
		t.Fatalf("err = %v, want both errors", err)
	}
}

func TestCreateRun_UnclassifiedCreateErrorDropsNothing(t *testing.T) {
	f := &fakeAdmin{createErr: errors.New("connection refused")}
	if err := createRun(testOptions(t), f, target{}, &bytes.Buffer{}); err == nil {
		t.Fatal("want the create error")
	}
	if strings.Contains(strings.Join(f.calls, ","), "drop") {
		t.Errorf("calls = %v: only a CreateRunError names what to drop", f.calls)
	}
}

func TestCreateRun_RefusesADirThatHoldsARun(t *testing.T) {
	o := testOptions(t)
	if err := os.WriteFile(filepath.Join(o.dir, "run-id"), []byte("rexisting001\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &fakeAdmin{}
	err := createRun(o, f, target{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "already holds a run") {
		t.Fatalf("err = %v, want a refusal naming the run", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v: nothing may reach the database", f.calls)
	}
	if got, _ := os.ReadFile(filepath.Join(o.dir, "run-id")); string(got) != "rexisting001\n" {
		t.Errorf("the existing run-id was changed to %q", got)
	}
}
