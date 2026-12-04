package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

const m = module + "/"

// fake answers from literal strings: server deps, client deps, and the -test listing per goos.
type fake struct {
	server  string
	clients string
	links   map[string]string // goos -> `go list -test` output
	clDeps  map[string]string // goos -> client deps override (default: clients)
	failOn  string            // a goos whose every call fails
}

func (f fake) ls(goos string, args ...string) ([]byte, error) {
	if goos == f.failOn {
		return nil, errors.New("go list failed for " + goos)
	}
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, serverBinary):
		return []byte(f.server), nil
	case slices.Contains(args, "-test"):
		return []byte(f.links[goos]), nil
	default:
		if s, ok := f.clDeps[goos]; ok {
			return []byte(s), nil
		}
		return []byte(f.clients), nil
	}
}

func lines(s ...string) string { return strings.Join(s, "\n") + "\n" }

func withDespite(t *testing.T, v map[string][]string) {
	old := nativeDespite
	nativeDespite = v
	t.Cleanup(func() { nativeDespite = old })
}

func TestServerOnlyIsServerMinusClients(t *testing.T) {
	f := fake{
		server:  lines(m+"a", m+"b", m+"c", "fmt", "github.com/other/x"),
		clients: lines(m+"a", "fmt"),
	}
	got, err := serverOnly(f.ls)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{m + "b", m + "c"}; !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestServerOnlyEmptyIsAnError(t *testing.T) {
	f := fake{server: lines(m + "a"), clients: lines(m + "a")}
	_, err := serverOnly(f.ls)
	if err == nil || !strings.Contains(err.Error(), "no server-only package") {
		t.Fatalf("err = %v", err)
	}
}

// links: p links b only through its test binary; q has no tests; b is server-only.
func sample() fake {
	l := lines(
		m+"p\t"+m+"a;fmt",
		m+"p [p.test]\t"+m+"a",
		m+"p.test\t"+m+"a;"+m+"p [p.test];"+m+"b;"+m+"p_test [p.test]",
		m+"p_test [p.test]\t"+m+"b",
		m+"q\t"+m+"a",
		m+"a\tfmt",
		m+"b\t"+m+"a",
	)
	return fake{
		server:  lines(m+"a", m+"b", m+"cmd/agentmesh-server"),
		clients: lines(m+"a", m+"p", m+"q"),
		links:   map[string]string{"linux": l, "windows": l, "darwin": l},
	}
}

func TestNativeLinuxIsEverything(t *testing.T) {
	withDespite(t, nil)
	f := sample()
	f.server = lines(m+"b", m+"cmd/agentmesh-server")
	f.clients = lines(m+"a", m+"p", m+"q")
	got, err := native(f.ls, "linux")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{m + "a", m + "b", m + "p", m + "q"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestNativeDropsTestLinkers(t *testing.T) {
	withDespite(t, nil)
	f := sample()
	f.server = lines(m+"b", m+"cmd/agentmesh-server")
	got, err := native(f.ls, "windows")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(got, m+"p") || slices.Contains(got, m+"b") {
		t.Fatalf("p and b must not be native: %v", got)
	}
}

func TestNativeKeepsPackagesWithoutTests(t *testing.T) {
	withDespite(t, nil)
	f := sample()
	f.server = lines(m+"b", m+"cmd/agentmesh-server")
	got, _ := native(f.ls, "darwin")
	if !slices.Contains(got, m+"q") || !slices.Contains(got, m+"a") {
		t.Fatalf("got %v", got)
	}
}

func TestNativeDespite(t *testing.T) {
	f := sample()
	f.server = lines(m+"b", m+"cmd/agentmesh-server")
	withDespite(t, map[string][]string{"p": {"b"}})
	got, err := native(f.ls, "windows")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, m+"p") {
		t.Fatalf("p must stay native: %v", got)
	}
	// p is client-linked, but the entry excuses it, so check reports no violation and the entry is used.
	v, err := check(f.ls)
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != 0 {
		t.Fatalf("violations %v", v)
	}
	// stale: q links none of b
	withDespite(t, map[string][]string{"p": {"b"}, "q": {"b"}})
	v, err = check(f.ls)
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != 1 || !strings.Contains(v[0], "stale nativeDespite entry q: b") {
		t.Fatalf("violations %v", v)
	}
	// stale: the named package is no longer server-only
	withDespite(t, map[string][]string{"p": {"b", "a"}})
	v, _ = check(f.ls)
	if len(v) == 0 || !strings.Contains(strings.Join(v, "\n"), "stale nativeDespite entry p: a") {
		t.Fatalf("violations %v", v)
	}
}

func TestNativeDespiteForPackageNoClientLinks(t *testing.T) {
	f := sample()
	f.server = lines(m+"b", m+"cmd/agentmesh-server")
	f.clients = lines(m+"a", m+"q") // p is not client-linked
	withDespite(t, map[string][]string{"p": {"b"}})
	v, err := check(f.ls)
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != 0 {
		t.Fatalf("entry is applied by native, so it is not stale: %v", v)
	}
}

func TestExternalTestPackageDepsCount(t *testing.T) {
	withDespite(t, nil)
	f := sample()
	f.server = lines(m+"b", m+"cmd/agentmesh-server")
	// p.test lists only the external test package; b is reached through p_test's own deps.
	l := lines(
		m+"p\t"+m+"a",
		m+"p.test\t"+m+"a;"+m+"p_test [p.test]",
		m+"p_test [p.test]\t"+m+"b",
		m+"q\t"+m+"a",
		m+"a\t",
		m+"b\t",
	)
	f.links = map[string]string{"linux": l, "windows": l, "darwin": l}
	got, err := native(f.ls, "windows")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(got, m+"p") {
		t.Fatalf("p links b through its external test package: %v", got)
	}
}

func TestCheckNamesPackageAndSystem(t *testing.T) {
	withDespite(t, nil)
	f := sample()
	f.server = lines(m+"b", m+"cmd/agentmesh-server")
	f.links["darwin"] = lines(m+"p\t"+m+"a", m+"p.test\t"+m+"a", m+"a\tfmt", m+"b\t", m+"q\t"+m+"a")
	v, err := check(f.ls)
	if err != nil {
		t.Fatal(err)
	}
	want := "platform_violation=" + m + "p [windows] is linked by a client and its tests link " + m + "b"
	if len(v) != 1 || v[0] != want {
		t.Fatalf("got %v want %q", v, want)
	}
}

func withPrePush(t *testing.T, text string) {
	old := readPrePush
	readPrePush = func() (string, error) { return text, nil }
	t.Cleanup(func() { readPrePush = old })
}

func TestPrePushDirsDrift(t *testing.T) {
	only := []string{m + "internal/store/postgres", m + "internal/slackbridge"}
	got := checkPrePush("x\nSERVER_ONLY_DIRS=(internal/cli internal/store/postgres)\n", only)
	want := []string{
		"platform_violation=scripts/pre-push.sh SERVER_ONLY_DIRS lacks internal/slackbridge",
		"platform_violation=scripts/pre-push.sh SERVER_ONLY_DIRS names internal/cli, which is not server-only",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if v := checkPrePush("SERVER_ONLY_DIRS=(internal/slackbridge internal/store/postgres)\n", only); len(v) != 0 {
		t.Fatalf("matching list: %v", v)
	}
	for _, text := range []string{"", "SERVER_ONLY_DIRS=(a)\nSERVER_ONLY_DIRS=(b)\n"} {
		if v := checkPrePush(text, only); len(v) != 1 || !strings.Contains(v[0], "exactly one SERVER_ONLY_DIRS line") {
			t.Fatalf("%q: %v", text, v)
		}
	}
}

// The third rule is wired into `check`: a drifted pre-push text alone makes run exit 1.
func TestRunCheckReportsPrePushDrift(t *testing.T) {
	withDespite(t, nil)
	f := sample()
	f.server = lines(m+"b", m+"cmd/agentmesh-server")
	f.links["darwin"] = lines(m+"p\t"+m+"a", m+"a\t", m+"q\t"+m+"a", m+"b\t")
	f.links["windows"] = f.links["darwin"]
	withPrePush(t, "SERVER_ONLY_DIRS=(cmd/agentmesh-server internal/cli)\n")
	var out, errb bytes.Buffer
	code := run([]string{"check"}, &out, &errb, f.ls)
	if code != 1 || !strings.Contains(out.String(), "SERVER_ONLY_DIRS lacks b") || !strings.Contains(out.String(), "names internal/cli, which is not server-only") {
		t.Fatalf("exit %d out %q err %q", code, out.String(), errb.String())
	}
}

func TestPrePushDirsMatch(t *testing.T) {
	text, err := readPrePush()
	if err != nil {
		t.Fatal(err)
	}
	only, err := serverOnly(realLS)
	if err != nil {
		t.Fatal(err)
	}
	if v := checkPrePush(text, only); len(v) != 0 {
		t.Fatalf("violations: %v", v)
	}
}

func TestListFailureIsAnError(t *testing.T) {
	withDespite(t, nil)
	f := sample()
	f.server = lines(m+"b", m+"cmd/agentmesh-server")
	f.failOn = "windows"
	if _, err := native(f.ls, "windows"); err == nil {
		t.Fatal("native: want error")
	}
	if _, err := check(f.ls); err == nil {
		t.Fatal("check: want error")
	}
	var out, errb bytes.Buffer
	if code := run([]string{"native", "-goos", "windows"}, &out, &errb, f.ls); code != 2 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	if code := run([]string{"check"}, &out, &errb, f.ls); code != 2 {
		t.Fatalf("check exit %d", code)
	}
}

func TestRunRejectsBadInput(t *testing.T) {
	f := sample()
	for _, args := range [][]string{nil, {"bogus"}, {"native", "-goos", "plan9"}, {"server-only", "extra"}, {"check", "-dirs"}, {"server-only", "-x"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb, f.ls); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

func TestRunExitCodes(t *testing.T) {
	withDespite(t, nil)
	f := sample()
	f.server = lines(m+"b", m+"cmd/agentmesh-server")
	withPrePush(t, "SERVER_ONLY_DIRS=(b cmd/agentmesh-server)\n")
	var out, errb bytes.Buffer
	if code := run([]string{"check"}, &out, &errb, f.ls); code != 1 || !strings.Contains(out.String(), "platform_violation=") {
		t.Fatalf("violating tree: exit %d out %q", code, out.String())
	}
	f.links["darwin"] = lines(m+"p\t"+m+"a", m+"a\t", m+"q\t"+m+"a", m+"b\t")
	f.links["windows"] = f.links["darwin"]
	out.Reset()
	if code := run([]string{"check"}, &out, &errb, f.ls); code != 0 || !strings.HasPrefix(out.String(), "platform_ok=1 server_only=2 native_darwin=") {
		t.Fatalf("clean tree: exit %d out %q", code, out.String())
	}
}

func TestDirsOutput(t *testing.T) {
	got := format([]string{module, m + "internal/x"}, true)
	if !slices.Equal(got, []string{".", "./internal/x"}) {
		t.Fatal(got)
	}
	if got := format([]string{m + "internal/x"}, false); got[0] != m+"internal/x" {
		t.Fatal(got)
	}
}

// ---- against the real module ----

var (
	cacheMu sync.Mutex
	cache   = map[string]cached{}
)

type cached struct {
	out []byte
	err error
}

// realLS runs the real go list once per distinct call.
func realLS(goos string, args ...string) ([]byte, error) {
	k := goos + "|" + strings.Join(args, "\x00")
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if c, ok := cache[k]; ok {
		return c.out, c.err
	}
	out, err := goList(goos, args...)
	cache[k] = cached{out, err}
	return out, err
}

func TestClientsMatchM11(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(rootDir, "scripts", "m11-exit-checks.sh"))
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?m)^(FULL|INTERIM)=\(([^)]*)\)`)
	var script []string
	groups := 0
	for _, g := range re.FindAllStringSubmatch(string(data), -1) {
		groups++
		script = append(script, strings.Fields(g[2])...)
	}
	if groups != 2 {
		t.Fatalf("found %d of the FULL and INTERIM lines", groups)
	}
	a, b := slices.Clone(script), slices.Clone(clients)
	slices.Sort(a)
	slices.Sort(b)
	if !slices.Equal(a, b) {
		t.Fatalf("m11 script clients %v, pkgsets clients %v", a, b)
	}
}

func hasAll(t *testing.T, got []string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !slices.Contains(got, module+"/"+w) && (w != "." || !slices.Contains(got, module)) {
			t.Errorf("missing %s", w)
		}
	}
}

func hasNone(t *testing.T, got []string, bad ...string) {
	t.Helper()
	for _, w := range bad {
		if slices.Contains(got, module+"/"+w) {
			t.Errorf("unexpected %s", w)
		}
	}
}

func TestRealServerOnly(t *testing.T) {
	got, err := serverOnly(realLS)
	if err != nil {
		t.Fatal(err)
	}
	hasAll(t, got, "internal/server/cmd", "internal/store/postgres", "internal/slackbridge", "internal/keyprovider/awskms", "cmd/agentmesh-server")
	hasNone(t, got, "internal/core", "internal/server", "internal/store/sqlite", "internal/pki")
}

func TestRealNative(t *testing.T) {
	for _, goos := range []string{"windows", "darwin"} {
		got, err := native(realLS, goos)
		if err != nil {
			t.Fatal(err)
		}
		hasAll(t, got, "internal/fileacl", "internal/credential", "internal/server", "internal/core", ".")
		hasNone(t, got, "internal/e2e", "internal/conformance/bus", "internal/server/cmd", "internal/store/postgres")
	}
}

func TestRealCheckPasses(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go")
	}
	v, err := check(realLS)
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != 0 {
		t.Fatalf("violations: %v", v)
	}
	for _, goos := range []string{"windows", "darwin"} {
		got, err := native(realLS, goos)
		if err != nil {
			t.Fatal(err)
		}
		hasAll(t, got, "internal/cli", "internal/client", "internal/mcpcli")
	}
}
