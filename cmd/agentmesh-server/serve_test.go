package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"go/build/constraint"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sijms/go-ora/v3/network"

	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
	"github.com/ericfitz/agentmesh/internal/store/pg"
	"github.com/ericfitz/agentmesh/internal/wire"
)

func runCLI(args ...string) (code int, out string) {
	var stdout, stderr bytes.Buffer
	code = run(context.Background(), args, nil, &stdout, &stderr)
	return code, stdout.String() + stderr.String()
}

const argSentinel = "SENTINEL-arg-91"

func TestCLI_Usage(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "none.yaml")
	cases := []struct {
		args []string
		name string
	}{
		{nil, "missing command"},
		{[]string{"launch"}, "unknown command: launch"},
		{[]string{argSentinel}, "unknown command (argument 1)"},
		{[]string{"admin", "shema", "apply"}, "shema"},
		{[]string{"admin", argSentinel, "apply"}, "(argument 2)"},
		{[]string{"admin", "schema", "drop"}, "drop"},
		{[]string{"admin", "schema", argSentinel}, "(argument 3)"},
		{[]string{"admin"}, "admin"},
		{[]string{"serve", "--confg", cfg}, "--confg"},
		{[]string{"serve", "--confg=" + argSentinel}, "unknown flag --confg"},
		{[]string{"serve", "--" + argSentinel + "=x"}, "unknown flag (argument 2)"},
		{[]string{"serve", "-" + argSentinel}, "unknown flag (argument 2)"},
		{[]string{"serve"}, "--config"},
		{[]string{"serve", "--config"}, "--config"},
		{[]string{"serve", "--config", cfg, "--config", cfg}, "--config"},
		{[]string{"serve", "--config", cfg, argSentinel}, "unexpected argument 4"},
		{[]string{"admin", "schema", "apply"}, "--config"},
		{[]string{"admin", "schema", "apply", "--config", cfg, "--force"}, "--force"},
		{[]string{"serve", "--config", cfg, "--take-over", "x"}, "--take-over"},
		{[]string{"admin", "schema", "apply", "--config", cfg, "--take-over="}, "--take-over needs a non-empty holder"},
		{[]string{"admin", "schema", "apply", "--config", cfg, "--take-over", ""}, "--take-over needs a non-empty holder"},
		{[]string{"admin", "schema", "apply", "--config", cfg, "--lease="}, "--lease needs a non-empty value"},
		{[]string{"admin", "schema", "apply", "--config", cfg, "--lease", argSentinel}, "--lease needs a duration"},
		{[]string{"admin", "schema", "apply", "--config", cfg, "--lease", "59s"}, "--lease needs a duration"},
		{[]string{"admin", "schema", "apply", "--config", cfg, "--lease", "24h1s"}, "--lease needs a duration"},
		{[]string{"version", argSentinel}, "unexpected argument 2"},
	}
	for _, c := range cases {
		code, out := runCLI(c.args...)
		if code != 2 || !strings.Contains(out, c.name) || strings.Contains(out, argSentinel) {
			t.Errorf("%d args: exit %d, output %q; want 2 naming %s, without the sentinel", len(c.args), code, out, c.name)
		}
	}
	if code, out := runCLI("version"); code != 0 || !strings.Contains(out, "agentmesh-server") {
		t.Errorf("version: exit %d, %q", code, out)
	}
	// A configuration that cannot be read is a failure (1), not usage.
	if code, out := runCLI("serve", "--config", cfg); code != 1 || !strings.Contains(out, "configuration") {
		t.Errorf("serve with a missing file: exit %d, %q", code, out)
	}
	if code, _ := runCLI("serve", "--config="+cfg); code != 1 {
		t.Errorf("--config=<file>: exit %d, want 1 (a missing file)", code)
	}
}

// The printed recovery command survives POSIX sh word splitting and quoting.
func TestTakeOverCommand(t *testing.T) {
	path := "/tmp/my dir/it's.yaml"
	got := takeOverCommand(path, "apply-0123", 0)
	want := `agentmesh-server admin schema apply --config '/tmp/my dir/it'\''s.yaml' --take-over 'apply-0123'`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if long := takeOverCommand(path, "apply-0123", 45*time.Minute); long != want+" --lease 45m0s" {
		t.Errorf("with a lease: %s", long)
	}
	out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", "printf '%s\\n' "+strings.TrimPrefix(got, "agentmesh-server ")).Output() //nolint:gosec // the test's own quoted command
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n"); len(lines) != 7 || lines[4] != path || lines[6] != "apply-0123" {
		t.Errorf("sh splits it into %q", lines)
	}
}

// Without getLiveness the start fails before the store is reached.
func TestServe_LivenessRemoved(t *testing.T) {
	orig := implemented
	implemented = func() (map[string]bool, error) {
		m, err := orig()
		delete(m, "getLiveness")
		return m, err
	}
	t.Cleanup(func() { implemented = orig })
	code, out := runCLI("serve", "--config", writeConfig(t, ""))
	if code != 1 || !strings.Contains(out, "getLiveness") || strings.Contains(out, "store") {
		t.Errorf("exit %d, %q; want 1 naming getLiveness before the store", code, out)
	}
}

// writeConfig writes a configuration with a password file; extra adds lines.
func writeConfig(t *testing.T, extra string) string {
	t.Helper()
	hermeticPG(t)
	dir := t.TempDir()
	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "c.yaml")
	body := "db_engine: postgres\ndb_connect: \"host=127.0.0.1 port=1 dbname=x sslmode=verify-full\"\ndb_user: app\ndb_password_file: " + pw +
		"\ndb_owner: owner1\n" + extra
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// The listener rule is checked before the store is reached.
func TestServe_ListenRuleFirst(t *testing.T) {
	code, out := runCLI("serve", "--config", writeConfig(t, "listen: 0.0.0.0:8420\n"))
	if code != 1 || !strings.Contains(out, "listen") || strings.Contains(out, "store") {
		t.Errorf("exit %d, %q; want 1 naming listen", code, out)
	}
}

// admin schema apply requires db_runtime_role.
func TestAdmin_RuntimeRoleRequired(t *testing.T) {
	code, out := runCLI("admin", "schema", "apply", "--config", writeConfig(t, ""))
	if code != 1 || !strings.Contains(out, "db_runtime_role") {
		t.Errorf("exit %d, %q", code, out)
	}
}

// Ruling 4: production must implement getLiveness.
func TestServe_LivenessImplemented(t *testing.T) {
	impl, err := handlers.Implemented()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkImplemented(impl); err != nil {
		t.Errorf("handlers.Implemented(): %v", err)
	}
	if err := checkImplemented(map[string]bool{"whoami": true}); err == nil || !strings.Contains(err.Error(), "getLiveness") {
		t.Errorf("err = %v, want one naming getLiveness", err)
	}
}

// Ruling 1: half the pool, rounded down, and the named constants.
func TestServe_Deps(t *testing.T) {
	cfg := config.Config{DBMaxOpenConns: 2, MaxRequestBytes: 4096, RateRequestsPerMinute: 7, RateWriteBytesPerMinute: 8192, RateAuthPerMinute: 3}
	impl, err := handlers.Implemented()
	if err != nil {
		t.Fatal(err)
	}
	app := wire.App{Server: handlers.Server{}, Implemented: impl, Unsupported: handlers.Unsupported(), Auth: fakeAuth{}}
	d := deps(cfg, slog.New(slog.DiscardHandler), app, pg.Dialect{}.Classify)
	if d.AuthLookups != 1 || d.AuthLookupWait != 500*time.Millisecond || d.AuthLookupTimeout != 5*time.Second ||
		d.MaxRequestBytes != 4096 || d.Limits.RequestsPerMinute != 7 || d.Limits.WriteBytesPerMinute != 8192 || d.Limits.AuthPerMinute != 3 ||
		d.Implemented["getLiveness"] != true || d.Now == nil || d.BodyReadTimeout != middleware.DefaultBodyReadTimeout {
		t.Errorf("deps = %+v", d)
	}
}

// Ruling 5: the binary links no test-only package and no file built only
// under the store or apitest tags.
func TestBinary_NoTestCode(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-f", "{{.ImportPath}}{{range .GoFiles}} {{.}}{{end}}", "./cmd/agentmesh-server")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0", "GOFLAGS=")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	tagOnly := tagOnlyFiles(t, root)
	if len(tagOnly) == 0 {
		t.Fatal("found no tag-only files: the scan is broken")
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		pkg := f[0]
		const mod = "github.com/ericfitz/agentmesh/"
		for _, bad := range []string{"/storetest", "/fixture", "/portstest", "/apitest", "/handlerstest"} {
			if strings.Contains(pkg, bad) {
				t.Errorf("the binary links %s", pkg)
			}
		}
		if pkg == "testing" || pkg == "net/http/httptest" ||
			(strings.HasPrefix(pkg, mod) && (strings.HasSuffix(pkg, "test") || strings.HasSuffix(pkg, "testutil"))) {
			t.Errorf("the binary links the test package %s", pkg)
		}
		if !strings.HasPrefix(pkg, mod) {
			continue
		}
		for _, file := range f[1:] {
			if rel := filepath.Join(strings.TrimPrefix(pkg, mod), file); tagOnly[rel] {
				t.Errorf("the binary compiles %s, built only under a test tag", rel)
			}
		}
	}
}

// requiresTestTag reports whether a //go:build line holds only when the store
// or apitest tag is set: it is false without them and true with either. A
// line that only negates the tags (hook.go's !store && !apitest) is not one.
func requiresTestTag(line string) bool {
	if !strings.HasPrefix(line, "//go:build ") {
		return false
	}
	expr, err := constraint.Parse(strings.TrimSpace(line))
	if err != nil {
		return false
	}
	eval := func(tags ...string) bool {
		return expr.Eval(func(tag string) bool {
			for _, x := range tags {
				if tag == x {
					return true
				}
			}
			return tag == "linux" || tag == "unix"
		})
	}
	return !eval() && (eval("store") || eval("apitest"))
}

func TestRequiresTestTag(t *testing.T) {
	for line, want := range map[string]bool{
		"//go:build store":                     true,
		"//go:build apitest":                   true,
		"//go:build store || apitest":          true,
		"//go:build !store && !apitest":        false,
		"//go:build !store":                    false,
		"//go:build linux":                     false,
		"//go:build linux && !apitest":         false,
		"//go:build store && linux":            true,
		"// not a build line mentioning store": false,
	} {
		if got := requiresTestTag(line); got != want {
			t.Errorf("requiresTestTag(%q) = %v, want %v", line, got, want)
		}
	}
}

// tagOnlyFiles lists the non-test Go files built only under the store or apitest tag.
func tagOnlyFiles(t *testing.T, root string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		f, err := os.Open(p) //nolint:gosec // a file of the repository
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		head, _ := io.ReadAll(io.LimitReader(f, 512))
		for _, l := range strings.Split(string(head), "\n") {
			if requiresTestTag(l) {
				rel, _ := filepath.Rel(root, p)
				out[rel] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A start that fails because the Oracle transport is not TLS prints the
// sentinel's text alone, with nothing wrapped around it (no host).
func TestFail_NotTLSPrintsSentinel(t *testing.T) {
	for _, sentinel := range []error{store.ErrSessionNotTLS, store.ErrConnNotTLS} {
		var out bytes.Buffer
		wrapped := fmt.Errorf("dial db.example.test:1522: %w", sentinel)
		if code := fail(&out, "serve", "store", wrapped); code != exitFailure {
			t.Fatalf("code = %d", code)
		}
		want := "agentmesh-server: serve: store: " + sentinel.Error() + "\n"
		if out.String() != want {
			t.Errorf("output %q, want %q", out.String(), want)
		}
		if unreachable(dialect.Oracle, sentinel) {
			t.Errorf("%v counted as unreachable", sentinel)
		}
	}
}

// An unreachable Oracle store names its error code and nothing else.
func TestOraCode(t *testing.T) {
	err := fmt.Errorf("dial db.example.test:1522: %w", &network.OracleError{ErrCode: 12514, ErrMsg: "db.example.test"})
	if got := oraCode(err); got != " (ORA-12514)" {
		t.Errorf("oraCode = %q", got)
	}
	if got := oraCode(errors.New("dial db.example.test:1522")); got != "" {
		t.Errorf("oraCode of a plain error = %q, want none", got)
	}
}

type fakePollerStopper struct {
	block chan struct{}
}

func (f fakePollerStopper) StopContext(ctx context.Context) error {
	if f.block == nil {
		return nil
	}
	select {
	case <-f.block:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Regression test for #45: stopPoller returns within its timeout and logs at
// error level (visible even at log_level error) instead of blocking shutdown
// for up to wake.ConnectTimeout (10 s).
func TestStopPoller_Bounded(t *testing.T) {
	t.Run("fast", func(t *testing.T) {
		var logs lockedBuf
		stopPoller(fakePollerStopper{}, time.Second, middleware.NewLogger(&logs, slog.LevelError))
		if strings.Contains(logs.String(), "timed out") {
			t.Errorf("unexpected timeout log: %s", logs.String())
		}
	})
	t.Run("stuck", func(t *testing.T) {
		block := make(chan struct{})
		defer close(block)
		var logs lockedBuf
		begun := time.Now()
		stopPoller(fakePollerStopper{block: block}, 80*time.Millisecond, middleware.NewLogger(&logs, slog.LevelError))
		if elapsed := time.Since(begun); elapsed > time.Second {
			t.Errorf("stopPoller took %v with 80 ms bound", elapsed)
		}
		if !strings.Contains(logs.String(), "wake poller stop timed out") {
			t.Errorf("error-level logs lack wake poller timeout message: %s", logs.String())
		}
	})
}

// A failed apply says whether the schema may be partly applied and keeps the
// described error, without the driver's text.
func TestApplyFailed(t *testing.T) {
	lost := fmt.Errorf("dial db.example.test:1522: %w", &network.OracleError{ErrCode: 3113, ErrMsg: "db.example.test"})
	for _, c := range []struct {
		started bool
		err     error
		want    []string
	}{
		{true, lost, []string{"store unreachable", "may be partly applied", "apply: ORA-03113"}},
		{true, errors.New("applier: x"), []string{"may be partly applied", "applier: x"}},
		{false, errors.New("applier: x"), []string{"no statement of a schema file ran", "applier: x"}},
	} {
		var out bytes.Buffer
		if code := applyFailed(&out, ora.Dialect{}, c.started, c.err); code != exitFailure {
			t.Fatalf("code = %d", code)
		}
		for _, w := range c.want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("output %q lacks %q", out.String(), w)
			}
		}
		if strings.Contains(out.String(), "example.test") {
			t.Errorf("output names the host: %q", out.String())
		}
	}
}

// Wallet and TLS failures are named, without the host, the path or the text.
func TestConnectCause(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{&fs.PathError{Op: "open", Path: "/secret/wallet/cwallet.sso", Err: fs.ErrNotExist}, "wallet: cannot read a wallet file: file does not exist"},
		{errors.New("TCPS: Invalid SSL Wallet (Magic)"), "wallet: the wallet file is not valid"},
		{&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, "TLS: the server certificate is signed by an unknown authority"},
		{&tls.CertificateVerificationError{Err: x509.HostnameError{Host: "db.example.test", Certificate: &x509.Certificate{}}}, "TLS: the server certificate does not match the host name"},
		{x509.CertificateInvalidError{}, "TLS: the server certificate is expired or otherwise invalid"},
		{tls.RecordHeaderError{Msg: "x"}, "TLS: the server did not answer with TLS"},
		{errors.New("dial db.example.test:1522"), ""},
	} {
		if got := connectCause(dialect.Oracle, fmt.Errorf("dial db.example.test:1522: %w", c.err)); got != c.want {
			t.Errorf("%T: %q, want %q", c.err, got, c.want)
		}
	}
	// Postgres has no wallet to blame for a file error.
	if got := connectCause(dialect.Postgres, &fs.PathError{Op: "open", Path: "/x/ca.pem", Err: fs.ErrNotExist}); got != "" {
		t.Errorf("Postgres file error: %q, want none", got)
	}
}
