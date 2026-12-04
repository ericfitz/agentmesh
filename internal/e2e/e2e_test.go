//go:build !windows

// Package e2e_test is the Milestone 6 exit (spec section 10): the built
// agentmesh binary, a real `agentmesh-server` over TCP and a separate client
// data directory per simulated host. The server listens on 0.0.0.0, so it
// starts in enrollment mode and no client step can register without a token:
// that is the "another host" condition. Hosts A and B are two HOME
// directories; host C is a third with no session state file.
//
// A second fixture (slack_test.go, issue #32, Eric's decision 4) runs the
// server wiring in the test process through cmd.RunWith with the Slack fake in
// Config.Slack, so the bridges journey runs against a live bridge; the binary's
// main calls cmd.Run and nothing but Go code selects the fake.
//
// TestSection24Sequence is declared first and the tests run in file order
// (-shuffle is not used), so its display-name assertions hold: nothing has
// opened a session for pat before it.
package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/testkit"
	"github.com/ericfitz/agentmesh/internal/trusttest"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ericfitz/agentmesh/internal/auth/token"
	"github.com/ericfitz/agentmesh/internal/core"
	"github.com/ericfitz/agentmesh/internal/core/notify"
	"github.com/ericfitz/agentmesh/internal/respcheck"
	"github.com/ericfitz/agentmesh/internal/server"
	"github.com/ericfitz/agentmesh/internal/sessionstate"
	"github.com/ericfitz/agentmesh/internal/store/sqlite"
)

var (
	binPath    string
	serverBin  string // the built agentmesh-server
	deployBin  string // the built agentmesh-deploy
	mcpOnlyBin string
	fx         *fixture
	slackFx    *slackFixture // fixture 2, slack_test.go
)

// fixture is the server of step 0 and the registrations of step 1, started
// once in TestMain and stopped after both tests.
type fixture struct {
	*humanFx
	root, sqlite  string
	homeA, homeB  string
	homeC         string
	port          string
	listening     string // the whole `listening on` line
	tokens        [3]string
	srv           *exec.Cmd
	srvOut        *testkit.LockedBuffer
	srvErr        *testkit.LockedBuffer
	srvDone       chan struct{}
	srvCode       int
	regPat        result
	regSam        result
	regKimNoToken result
	regKimControl result

	// proxy is the validating reverse proxy every client call crosses (issue
	// #33, ruling 9): the issuer the server advertises is the proxy's URL, so
	// the token exchange crosses it too. proxyH is built once, when the
	// server's listening line gives the port.
	proxy      *httptest.Server
	check      *respcheck.Checker
	proxyH     atomic.Pointer[http.Handler] // the validating ReverseProxy to the server
	violations violationLog
}

// violationLog is a mutex-guarded list of response-validation failures.
type violationLog struct {
	mu   sync.Mutex
	list []string
}

func (v *violationLog) add(err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.list = append(v.list, err.Error())
}

func (v *violationLog) all() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.list...)
}

// result is the outcome of one finished command.
type result struct {
	code        int
	stdout, err string
}

func (f *fixture) serverURL() string { return f.proxy.URL }

func environFor(home string) []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}
}

func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -2
}

// runIn runs the agentmesh binary to completion under home with stdin.
func runIn(home, stdin string, args ...string) result {
	return runBin(binPath, home, stdin, args...)
}

// runBin runs bin to completion under home with stdin.
func runBin(bin, home, stdin string, args ...string) result {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = environFor(home)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	return result{code: exitCodeOf(err), stdout: o.String(), err: e.String()}
}

func run(home string, args ...string) result { return runIn(home, "", args...) }

// runServer runs agentmesh-server to completion under home.
func runServer(home string, args ...string) result { return runBin(serverBin, home, "", args...) }

// mustRunServer is runServer, failing the test unless the exit code is 0.
func mustRunServer(t testing.TB, home string, args ...string) result {
	t.Helper()
	r := runServer(home, args...)
	if r.code != 0 {
		t.Fatalf("agentmesh-server %s: exit %d, stdout %q, stderr %q", strings.Join(args, " "), r.code, r.stdout, r.err)
	}
	return r
}

// mustRun is run, failing the test unless the exit code is 0.
func mustRun(t testing.TB, home string, args ...string) result {
	t.Helper()
	r := run(home, args...)
	if r.code != 0 {
		t.Fatalf("agentmesh %s: exit %d, stdout %q, stderr %q", strings.Join(args, " "), r.code, r.stdout, r.err)
	}
	return r
}

func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) == "1" {
		os.Exit(m.Run()) // the child of startHelper: no build, no server
	}
	os.Exit(runMain(m))
}

func runMain(m *testing.M) int {
	root, err := os.MkdirTemp("", "agentmesh-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(root) }()
	binPath = filepath.Join(root, "agentmesh")
	build := exec.Command("go", "build", "-trimpath", "-o", binPath, ".")
	build.Dir = filepath.Join("..", "..")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: go build failed: %v\n%s", err, out)
		return 1
	}
	mcpOnlyBin = filepath.Join(root, "agentmesh-mcponly")
	buildOnly := exec.Command("go", "build", "-trimpath", "-o", mcpOnlyBin, "./cmd/agentmesh-mcponly")
	buildOnly.Dir = filepath.Join("..", "..")
	buildOnly.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildOnly.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: go build agentmesh-mcponly failed: %v\n%s", err, out)
		return 1
	}
	serverBin = filepath.Join(root, "agentmesh-server")
	buildServer := exec.Command("go", "build", "-trimpath", "-o", serverBin, "./cmd/agentmesh-server")
	buildServer.Dir = filepath.Join("..", "..")
	buildServer.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildServer.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: go build agentmesh-server failed: %v\n%s", err, out)
		return 1
	}
	deployBin = filepath.Join(root, "agentmesh-deploy")
	buildDeploy := exec.Command("go", "build", "-trimpath", "-o", deployBin, "./cmd/agentmesh-deploy")
	buildDeploy.Dir = filepath.Join("..", "..")
	buildDeploy.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildDeploy.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: go build agentmesh-deploy failed: %v\n%s", err, out)
		return 1
	}
	fx, err = startFixture(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: fixture:", err)
		if fx != nil {
			fx.stopServer()
			fmt.Fprintf(os.Stderr, "server stdout: %s\nserver stderr: %s\n", fx.srvOut.String(), fx.srvErr.String())
		}
		return 1
	}
	slackFx, err = startSlackFixture(root, fx.check, fx.violations.add)
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: Slack fixture:", err)
		if slackFx != nil {
			fmt.Fprintf(os.Stderr, "server stdout: %s\nserver stderr: %s\n", slackFx.out.String(), slackFx.errb.String())
			slackFx.stop()
		}
		fx.stopServer()
		return 1
	}
	code := m.Run()
	if c := slackFx.stop(); c != 0 {
		fmt.Fprintf(os.Stderr, "e2e: the in-process Slack server exited %d after cancel, want 0\nstderr: %s\n", c, slackFx.errb.String())
		code = 1
	}
	if c := fx.stopServer(); c != 0 {
		fmt.Fprintf(os.Stderr, "e2e: the server exited %d after SIGTERM, want 0\nstderr: %s\n", c, fx.srvErr.String())
		code = 1
	}
	// The proxy is closed (stopServer): every response was validated.
	if v := fx.violations.all(); len(v) != 0 {
		fmt.Fprintf(os.Stderr, "e2e: %d response validation failures:\n", len(v))
		for _, e := range v {
			fmt.Fprintln(os.Stderr, "  "+e)
		}
		code = 1
	}
	// No e2e step sends a request outside the document, so an unrouted one is
	// a mistyped path that the checker counted and never reported.
	if n := fx.check.Skipped(); n != 0 {
		fmt.Fprintf(os.Stderr, "e2e: %d responses matched no operation of the document, want 0\n", n)
		code = 1
	}
	return code
}

var (
	listeningRE = regexp.MustCompile(`agentmesh server listening on (\S+) \((sqlite|postgres), registration (\S+), issuer (\S+), leaf (\S+) until (\S+)\)`)
	tokenRE     = regexp.MustCompile(`(?m)^token: (abe_\S+)$`)
)

// bootstrapCA gives the server that will run over the SQLite file sqlite a CA,
// through the built binaries (ADR 0019 section 7): `agentmesh-deploy ca init`
// and `ca sign` in dir, `agentmesh-server admin ca csr` and `ca install` against the
// file. It returns the server's three trust settings as arguments. home is any
// directory the binaries may use as their own home. The commands are not
// idempotent: a second call for one dir fails at `ca init`.
func bootstrapCA(home, dir, sqlite string) ([]string, error) {
	rootDir := filepath.Join(dir, "ca")
	sets := []string{
		"-set", "root_certificate_file=" + filepath.Join(rootDir, "root.pem"),
		"-set", "intermediate_key_file=" + filepath.Join(dir, "intermediate.key"),
		"-set", "installation_name=e2e-installation",
	}
	csr := filepath.Join(dir, "intermediate.csr")
	cert := filepath.Join(dir, "intermediate.pem")
	type step struct {
		bin  string
		args []string
	}
	admin := func(args ...string) step {
		return step{serverBin, append(append([]string{"admin", "-sqlite", sqlite}, sets...), append([]string{"ca"}, args...)...)}
	}
	steps := []step{
		{deployBin, []string{"ca", "init", "-dir", rootDir}},
		admin("csr", "-out", csr),
		{deployBin, []string{"ca", "sign", "-dir", rootDir, csr}},
		admin("install", cert),
	}
	for i, st := range steps {
		r := runBin(st.bin, home, "", st.args...)
		if r.code != 0 {
			return nil, fmt.Errorf("%s %s: exit %d, stdout %q, stderr %q", filepath.Base(st.bin), strings.Join(st.args, " "), r.code, r.stdout, r.err)
		}
		if i == 2 {
			if err := os.WriteFile(cert, []byte(r.stdout), 0o600); err != nil {
				return nil, err
			}
		}
	}
	return sets, nil
}

func startFixture(root string) (*fixture, error) {
	f := &fixture{humanFx: newHumanFx(), root: root, sqlite: filepath.Join(root, "server.sqlite"),
		homeA: filepath.Join(root, "home-a"), homeB: filepath.Join(root, "home-b"), homeC: filepath.Join(root, "home-c"),
		srvOut: &testkit.LockedBuffer{}, srvErr: &testkit.LockedBuffer{}, srvDone: make(chan struct{})}
	for _, h := range []string{f.homeA, f.homeB, f.homeC, filepath.Join(root, "home-server")} {
		if err := os.MkdirAll(h, 0o700); err != nil {
			return nil, err
		}
	}
	check, err := respcheck.New(server.Spec())
	if err != nil {
		return nil, err
	}
	f.check = check
	f.proxy = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := f.proxyH.Load()
		if h == nil {
			http.Error(w, "the server is not listening yet", http.StatusServiceUnavailable)
			return
		}
		(*h).ServeHTTP(w, r)
	}))
	f.proxy.Start()
	f.url = f.serverURL
	// maintenance_interval_seconds=3600 (the maximum): no maintenance tick runs during the
	// package, so TestRequestExamples' health row sees an empty /maintenance/jobs on every machine.
	trust, err := bootstrapCA(filepath.Join(root, "home-server"), filepath.Join(root, "trust"), f.sqlite)
	if err != nil {
		return f, err
	}
	srvArgs := append([]string{"-listen", "0.0.0.0:0", "-sqlite", f.sqlite, "-set", "session_retention_hours=1", "-set", "maintenance_interval_seconds=3600", "-set", "issuer=" + f.proxy.URL, "-set", f.issuers}, trust...)
	f.srv = exec.Command(serverBin, srvArgs...)
	f.srv.Env = environFor(filepath.Join(root, "home-server"))
	f.srv.Stdout, f.srv.Stderr = f.srvOut, f.srvErr
	if err := f.srv.Start(); err != nil {
		return nil, err
	}
	go func() {
		err := f.srv.Wait()
		f.srvCode = exitCodeOf(err)
		close(f.srvDone)
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if m := listeningRE.FindStringSubmatch(f.srvOut.String()); m != nil {
			f.listening = m[0]
			_, port, err := net.SplitHostPort(m[1])
			if err != nil {
				return f, fmt.Errorf("listening address %q: %w", m[1], err)
			}
			f.port = port
			tu := &url.URL{Scheme: "http", Host: "127.0.0.1:" + port}
			ph := f.check.Proxy(tu, f.violations.add)
			f.proxyH.Store(&ph)
			break
		}
		select {
		case <-f.srvDone:
			return f, fmt.Errorf("the server exited %d before listening", f.srvCode)
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return f, errors.New("no listening line within 30 s")
		}
	}
	if !strings.Contains(f.listening, "registration enrollment") {
		return f, fmt.Errorf("the server is not in enrollment mode: %s", f.listening)
	}
	for i := range f.tokens {
		r := runServer(f.homeA, "admin", "-sqlite", f.sqlite, "enrollment", "create")
		m := tokenRE.FindStringSubmatch(r.stdout)
		if r.code != 0 || m == nil {
			return f, fmt.Errorf("enrollment create: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.err)
		}
		f.tokens[i] = m[1]
	}
	reg := func(home, identity, tok string, withServer bool) result {
		args := []string{"register", "-profile", "lab", "-identity", identity}
		if withServer {
			args = append(args, "-server", f.serverURL())
		}
		if tok != "" {
			args = append(args, "-enrollment-token", tok)
		}
		return run(home, args...)
	}
	f.regPat = reg(f.homeA, "pat", f.tokens[0], true)
	f.regSam = reg(f.homeB, "sam", f.tokens[1], true)
	f.regKimNoToken = reg(f.homeA, "kim", "", false)
	// The control: the same identity registers with a valid token, so the
	// refusal above is the missing token and nothing else.
	f.regKimControl = reg(f.homeC, "kim", f.tokens[2], true)
	if err := f.seed(f.homeA, f.sqlite); err != nil {
		return f, err
	}
	return f, nil
}

// stopServer sends SIGTERM and returns the server's exit code (-1: it had to
// be killed). It is safe to call twice.
func (f *fixture) stopServer() int {
	defer f.close()
	defer f.proxy.Close() // after the server is down; Close waits for in-flight proxy calls
	select {
	case <-f.srvDone:
		return f.srvCode
	default:
	}
	_ = f.srv.Process.Signal(syscall.SIGTERM)
	select {
	case <-f.srvDone:
		return f.srvCode
	case <-time.After(30 * time.Second):
		_ = f.srv.Process.Kill()
		<-f.srvDone
		return -1
	}
}

// --- background processes ------------------------------------------------

// proc is an agentmesh command that is still running.
type proc struct {
	cmd  *exec.Cmd
	out  *testkit.LockedBuffer
	errb *testkit.LockedBuffer
	done chan struct{}
	code int
}

// startProc starts the agentmesh binary under home. It is killed when t ends, so a long
// running process belongs to the t of the test that outlives its steps.
func startProc(t *testing.T, home string, args ...string) *proc {
	t.Helper()
	return startProcBin(t, binPath, home, args...)
}

// startProcBin is startProc for the binary bin.
func startProcBin(t *testing.T, bin, home string, args ...string) *proc {
	t.Helper()
	p := &proc{out: &testkit.LockedBuffer{}, errb: &testkit.LockedBuffer{}, done: make(chan struct{})}
	p.cmd = exec.Command(bin, args...)
	p.cmd.Env = environFor(home)
	p.cmd.Stdout, p.cmd.Stderr = p.out, p.errb
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		err := p.cmd.Wait()
		p.code = exitCodeOf(err)
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = p.cmd.Process.Kill()
			<-p.done
		}
	})
	return p
}

// exited waits up to d for the process to end and returns its exit code.
func (p *proc) exited(d time.Duration) (int, bool) {
	select {
	case <-p.done:
		return p.code, true
	case <-time.After(d):
		return 0, false
	}
}

func (p *proc) running() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *proc) signal(s os.Signal) {
	_ = p.cmd.Process.Signal(s)
}

// waitLines waits up to d until p.out holds n complete lines.
func (p *proc) waitLines(n int, d time.Duration) []string {
	deadline := time.Now().Add(d)
	for {
		lines := completeLines(p.out.String())
		if len(lines) >= n || time.Now().After(deadline) {
			return lines
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func completeLines(s string) []string {
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return strings.Split(s[:i], "\n")
	}
	return nil
}

// --- helpers over the commands -------------------------------------------

type sessionInfo struct {
	Session     string `json:"session"`
	DisplayName string `json:"display_name"`
	ResumeToken string `json:"resume_token"`
}

func decode(t testing.TB, s string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(s), v); err != nil {
		t.Fatalf("not JSON (%v): %q", err, s)
	}
}

func openSession(t testing.TB, home, identity string) sessionInfo {
	t.Helper()
	r := mustRun(t, home, "session", "open", "-profile", "lab", "-identity", identity)
	var s sessionInfo
	decode(t, r.stdout, &s)
	if s.Session == "" || s.DisplayName == "" {
		t.Fatalf("session open printed %q", r.stdout)
	}
	return s
}

// sendAs sends from identity on general and returns the seq. Flags precede the
// positional channel and content.
func sendAs(t testing.TB, home, identity, content string, flags ...string) int64 {
	t.Helper()
	args := append([]string{"send", "-profile", "lab", "-identity", identity}, flags...)
	r := mustRun(t, home, append(args, "general", content)...)
	var res struct {
		Seq int64 `json:"seq"`
	}
	decode(t, r.stdout, &res)
	if res.Seq == 0 {
		t.Fatalf("send printed %q", r.stdout)
	}
	return res.Seq
}

type receipt struct {
	Messages []struct {
		Seq     int64  `json:"seq"`
		Subject string `json:"subject"`
		Sender  string `json:"sender"`
	} `json:"messages"`
	Batch      string `json:"batch"`
	AckIgnored bool   `json:"ack_ignored"`
}

func receiveOn(t testing.TB, home, session, ack string) receipt {
	t.Helper()
	args := []string{"receive", "-profile", "lab", "-identity", "pat", "-session", session}
	if ack != "" {
		args = append(args, "-ack", ack)
	}
	r := mustRun(t, home, args...)
	var rc receipt
	decode(t, r.stdout, &rc)
	return rc
}

// drain receives and acknowledges everything pending on session, so a message
// sent by a cell cannot wake a later cell's session.
func drain(t testing.TB, home, session string) {
	t.Helper()
	ack := ""
	for range 10 {
		r := receiveOn(t, home, session, ack)
		if r.Batch == "" {
			return
		}
		ack = r.Batch
	}
	t.Fatalf("session %s: still receiving after 10 batches", session)
}

func dataDir(home string) string { return filepath.Join(home, ".local", "share", "agentmesh") }
func configDir(home string) string {
	return filepath.Join(home, ".config", "agentmesh")
}

// --- TestSection24Sequence -----------------------------------------------

type mcpProc struct {
	cs     *mcp.ClientSession
	cmd    *exec.Cmd
	stderr *testkit.LockedBuffer
}

func spawnMCP(t *testing.T, home string) *mcpProc {
	t.Helper()
	cmd := exec.Command(binPath, "mcp", "-profile", "lab", "-identity", "pat")
	cmd.Env = environFor(home)
	p := &mcpProc{cmd: cmd, stderr: &testkit.LockedBuffer{}}
	cmd.Stderr = p.stderr
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "e2e"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("connect to agentmesh mcp: %v (stderr %q)", err, p.stderr.String())
	}
	p.cs = cs
	return p
}

// call invokes a tool and decodes the text content into v.
func (p *mcpProc) call(t testing.TB, name string, args map[string]any, v any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := p.cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if len(res.Content) == 0 {
		t.Fatalf("%s: no content", name)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("%s: content is %T", name, res.Content[0])
	}
	if res.IsError {
		t.Fatalf("%s: tool error %s", name, tc.Text)
	}
	if err := json.Unmarshal([]byte(tc.Text), v); err != nil {
		t.Fatalf("%s: not JSON (%v): %q", name, err, tc.Text)
	}
}

type registered struct {
	Session     string `json:"session"`
	DisplayName string `json:"display_name"`
	Resumed     bool   `json:"resumed"`
}

func TestSection24Sequence(t *testing.T) {
	parent := t // long-lived processes belong to the test, not to a step
	homeA, homeB := fx.homeA, fx.homeB
	var (
		s1, s2     sessionInfo
		waiter     *proc
		watcher    *proc
		seq1       int64
		hookLogErr string
	)
	var (
		batch1   string // the batch of step 7, acknowledged in step 8
		mcp2     *mcpProc
		mcpSess  string
		mcpBatch string
		mcpName  string

		humanSeq1 int64  // the human message of step 13
		humanSeq2 int64  // the tampered one of step 14
		stepBatch string // the batch step 13 and 14 hand on
	)
	steps := []struct {
		name string
		fn   func(t *testing.T)
	}{
		{"0-server", func(t *testing.T) {
			if !strings.Contains(fx.listening, "registration enrollment") {
				t.Fatalf("listening line %q lacks 'registration enrollment'", fx.listening)
			}
			if fx.port == "" || fx.port == "0" {
				t.Fatalf("no port in %q", fx.listening)
			}
			for i, tk := range fx.tokens {
				if !strings.HasPrefix(tk, "abe_") {
					t.Fatalf("token %d is %q", i, tk)
				}
			}
		}},
		{"1-register", func(t *testing.T) {
			for name, r := range map[string]result{"pat": fx.regPat, "sam": fx.regSam, "kim with a token": fx.regKimControl} {
				if r.code != 0 {
					t.Fatalf("register %s: exit %d, stdout %q, stderr %q", name, r.code, r.stdout, r.err)
				}
			}
			cfg, err := os.ReadFile(filepath.Join(configDir(homeA), "config.json"))
			if err != nil || !strings.Contains(string(cfg), `"lab"`) {
				t.Fatalf("config.json under host A: %v, %q", err, cfg)
			}
			cred := filepath.Join(configDir(homeA), "credentials", "lab", "pat")
			fi, err := os.Stat(cred)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != 0o600 {
				t.Fatalf("credential file %s has mode %v, want 0600", cred, fi.Mode().Perm())
			}
			if r := fx.regKimNoToken; r.code != 1 || !strings.Contains(r.err, "forbidden") {
				t.Fatalf("register without a token: exit %d, stderr %q, want 1 and forbidden", r.code, r.err)
			}
			if _, err := os.Stat(filepath.Join(configDir(homeA), "credentials", "lab", "kim")); err == nil {
				t.Fatal("a refused registration left a credential file")
			}
		}},
		{"2-token", func(t *testing.T) {
			r := mustRun(t, homeA, "login", "-profile", "lab", "-identity", "pat")
			if !strings.Contains(r.stdout, "logged in as pat") {
				t.Fatalf("login printed %q", r.stdout)
			}
			if _, err := os.Stat(filepath.Join(dataDir(homeA), "tokens", "lab", "pat.json")); err != nil {
				t.Fatalf("no token cache under host A's data dir: %v", err)
			}
		}},
		{"3-open-session", func(t *testing.T) {
			s1 = openSession(t, homeA, "pat")
			s2 = openSession(t, homeA, "pat")
			if s1.ResumeToken == "" || s2.ResumeToken == "" {
				t.Fatal("no resume token")
			}
			// sessions.DisplayName: <identity>, <identity>-2, ... for hintless
			// sessions, counting the identity's open ones; nothing has opened a
			// pat session before this test.
			if s1.DisplayName != "pat" || s2.DisplayName != "pat-2" {
				t.Fatalf("display names %q and %q, want pat and pat-2", s1.DisplayName, s2.DisplayName)
			}
		}},
		{"4-watch", func(t *testing.T) {
			waiter = startProc(parent, homeA, "wait", "-profile", "lab", "-identity", "pat", "-session", s1.Session, "-timeout", "30s")
			watcher = startProc(parent, homeA, "watch", "-profile", "lab", "-identity", "pat", "-session", s2.Session)
		}},
		{"5-send-from-another-identity", func(t *testing.T) {
			time.Sleep(300 * time.Millisecond)
			seq1 = sendAs(t, homeB, "sam", "hello from sam", "-subject", "e2e", "-key", "e2e-1")
		}},
		{"6-wake", func(t *testing.T) {
			code, ok := waiter.exited(5 * time.Second)
			if !ok || code != 0 {
				t.Fatalf("wait: exited %v with code %d, stdout %q, stderr %q", ok, code, waiter.out.String(), waiter.errb.String())
			}
			want := fmt.Sprintf("{\"seq\":%d,\"count\":1,\"channels\":[\"general\"]}\n", seq1)
			if waiter.out.String() != want {
				t.Fatalf("wait printed %q, want %q", waiter.out.String(), want)
			}
			lines := watcher.waitLines(1, 5*time.Second)
			wantLine := "agentmesh: 1 new message(s) for " + s2.DisplayName + " on general; call receive"
			if len(lines) != 1 || lines[0] != wantLine {
				t.Fatalf("watch printed %q, want exactly %q", watcher.out.String(), wantLine)
			}
			time.Sleep(time.Second)
			if !watcher.running() {
				t.Fatalf("watch exited %d after its wake line: stderr %q", watcher.code, watcher.errb.String())
			}
		}},
		{"7-receive", func(t *testing.T) {
			r := receiveOn(t, homeA, s1.Session, "")
			if len(r.Messages) != 1 || r.Messages[0].Subject != "e2e" || r.Messages[0].Seq != seq1 || r.Messages[0].Sender != "sam" || r.Batch == "" {
				t.Fatalf("receive: %+v", r)
			}
			batch1 = r.Batch
		}},
		{"8-ack", func(t *testing.T) {
			batch := batch1
			if batch == "" {
				t.Fatal("no batch from step 7")
			}
			r := receiveOn(t, homeA, s1.Session, batch)
			if len(r.Messages) != 0 || r.AckIgnored {
				t.Fatalf("receive -ack: %+v, want no messages and ack_ignored false", r)
			}
			// -no-ack here is accepted and has no effect with -session.
			again := mustRun(t, homeA, "receive", "-profile", "lab", "-identity", "pat", "-session", s1.Session, "-no-ack")
			var rc receipt
			decode(t, again.stdout, &rc)
			if len(rc.Messages) != 0 {
				t.Fatalf("a further receive returned %+v: the batch is not consumed", rc)
			}
		}},
		{"9-stale-bearer-refreshes", func(t *testing.T) {
			path := filepath.Join(dataDir(homeA), "tokens", "lab", "pat.json")
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var entry map[string]any
			decode(t, string(b), &entry)
			disc, _ := entry["discovery"].(map[string]any)
			issuerURL, _ := disc["issuer"].(string)
			old, _ := entry["access_token"].(string)
			iss := foreignIssuer(t, issuerURL)
			forged, _, err := iss.Mint(context.Background(), token.MintInput{Identity: "pat", Kind: token.KindAgent})
			if err != nil {
				t.Fatal(err)
			}
			entry["access_token"] = forged
			nb, err := json.Marshal(entry)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, nb, 0o600); err != nil {
				t.Fatal(err)
			}
			mustRun(t, homeA, "channels", "list", "-profile", "lab", "-identity", "pat")
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var e2 map[string]any
			decode(t, string(after), &e2)
			if got, _ := e2["access_token"].(string); got == forged || got == "" {
				t.Fatalf("the cache still holds the forged bearer (old token %q)", old)
			}
		}},
		{"10-mcp-over-stdio", func(t *testing.T) {
			p := spawnMCP(parent, homeA)
			parent.Cleanup(func() { _ = p.cs.Close() })
			var reg registered
			p.call(t, "register", map[string]any{}, &reg)
			if reg.DisplayName != "pat-3" || reg.Resumed {
				t.Fatalf("register: %+v, want pat-3 and not resumed (S and S2 are still open)", reg)
			}
			st, err := sessionstate.Read(dataDir(homeA), reg.Session)
			if err != nil {
				t.Fatal(err)
			}
			if st.HarnessPID != os.Getpid() || st.HarnessClient != "claude-code" {
				t.Fatalf("state file: harness_pid %d (test %d), harness_client %q", st.HarnessPID, os.Getpid(), st.HarnessClient)
			}
			sendAs(t, homeB, "sam", "second from sam", "-subject", "e2e-2", "-key", "e2e-2")
			var rc receipt
			p.call(t, "receive", map[string]any{"session": reg.Session}, &rc)
			if len(rc.Messages) != 1 || rc.Messages[0].Subject != "e2e-2" || rc.Batch == "" {
				t.Fatalf("mcp receive: %+v", rc)
			}
			if err := p.cs.Close(); err != nil {
				t.Logf("closing the first mcp client: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dataDir(homeA), "sessions", reg.Session+".json")); err != nil {
				t.Fatalf("the state file is gone after a clean exit: %v", err)
			}
			// Restart: the same primary session resumes (Decision 79).
			p2 := spawnMCP(parent, homeA)
			parent.Cleanup(func() { _ = p2.cs.Close() })
			var again registered
			p2.call(t, "register", map[string]any{}, &again)
			if !again.Resumed || again.Session != reg.Session {
				t.Fatalf("restart register: %+v, want resumed session %s", again, reg.Session)
			}
			st2, err := sessionstate.Read(dataDir(homeA), reg.Session)
			if err != nil {
				t.Fatal(err)
			}
			if st2.MCPPID != p2.cmd.Process.Pid || st2.MCPPID == st.MCPPID {
				t.Fatalf("state file mcp_pid %d, want the new process %d (old %d)", st2.MCPPID, p2.cmd.Process.Pid, st.MCPPID)
			}
			// Hand the open MCP process and the batch to step 11.
			mcp2, mcpSess, mcpBatch, mcpName = p2, reg.Session, rc.Batch, reg.DisplayName
		}},
		{"11-stop-hook", func(t *testing.T) {
			if mcp2 == nil {
				t.Fatal("no mcp process from step 10")
			}
			sendAs(t, homeB, "sam", "third from sam", "-subject", "e2e-3", "-key", "e2e-3")
			readHookLogs := func() []byte { // hook-<pid>.log of every hook process
				var all []byte
				m, _ := filepath.Glob(filepath.Join(dataDir(homeA), "logs", "hook-*.log"))
				for _, f := range m {
					b, _ := os.ReadFile(f)
					all = append(all, b...)
				}
				return all
			}
			var r result
			for attempt := range 2 {
				if attempt > 0 {
					time.Sleep(200 * time.Millisecond)
				}
				r = runIn(homeA, `{"stop_hook_active":false}`, "stop-hook")
				if strings.TrimSpace(r.stdout) != "" {
					break
				}
			}
			hookLogErr = string(readHookLogs())
			var out struct {
				Decision string `json:"decision"`
				Reason   string `json:"reason"`
			}
			if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
				t.Fatalf("stop-hook: exit %d, stdout %q, stderr %q, hook log %q", r.code, r.stdout, r.err, hookLogErr)
			}
			if r.code != 0 || out.Decision != "block" ||
				!strings.Contains(out.Reason, "1 new message(s) for "+mcpName) || !strings.Contains(out.Reason, "background `agentmesh wait`") {
				t.Fatalf("stop-hook: exit %d, %+v, hook log %q", r.code, out, hookLogErr)
			}
			if !strings.HasPrefix(out.Reason, "Agentmesh: you have no status; call set_status. ") {
				t.Fatalf("stop-hook with no status: reason %q lacks the nudge prefix", out.Reason)
			}
			logBefore := hookLogErr
			// Receive and ack through the MCP client; the hook then stays silent.
			var rc receipt
			mcp2.call(t, "receive", map[string]any{"session": mcpSess, "ack": mcpBatch}, &rc)
			if len(rc.Messages) != 1 || rc.Messages[0].Subject != "e2e-3" || rc.Batch == "" {
				t.Fatalf("mcp receive with ack: %+v", rc)
			}
			var last receipt
			mcp2.call(t, "receive", map[string]any{"session": mcpSess, "ack": rc.Batch}, &last)
			if len(last.Messages) != 0 || last.AckIgnored {
				t.Fatalf("mcp ack: %+v", last)
			}
			// With a fresh status the hook has nothing to nudge about.
			mcp2.call(t, "set_status", map[string]any{"session": mcpSess, "tag": "idle", "text": "e2e stop-hook check"}, new(json.RawMessage))
			silent := runIn(homeA, `{"stop_hook_active":false}`, "stop-hook")
			if silent.code != 0 || silent.stdout != "" {
				t.Fatalf("stop-hook after the ack: exit %d, stdout %q", silent.code, silent.stdout)
			}
			lg := readHookLogs()
			if string(lg) != logBefore {
				t.Fatalf("the silent hook fell open: hook log grew from %q to %q", logBefore, lg)
			}
		}},
		{"12-watch-ends-only-by-signal", func(t *testing.T) {
			if !watcher.running() {
				t.Fatalf("watch exited %d before the signal: stderr %q", watcher.code, watcher.errb.String())
			}
			before := watcher.out.String()
			watcher.signal(syscall.SIGTERM)
			code, ok := watcher.exited(5 * time.Second)
			if !ok || code != 3 {
				t.Fatalf("watch after SIGTERM: exited %v with code %d, stderr %q", ok, code, watcher.errb.String())
			}
			if watcher.out.String() != before {
				t.Fatalf("watch printed after the signal: %q, was %q", watcher.out.String(), before)
			}
		}},
		{"13-human-message-verified", func(t *testing.T) {
			if mcp2 == nil {
				t.Fatal("no mcp process from step 10")
			}
			humanSeq1 = humanSend(t, fx.humanFx, "general", "human one, signed by the server")
			var rc humanReceipt
			mcp2.call(t, "receive", map[string]any{"session": mcpSess}, &rc)
			if len(rc.Messages) != 1 || len(rc.Dropped) != 0 {
				t.Fatalf("receive after a human message: %+v", rc)
			}
			m := rc.Messages[0]
			if m.Seq != humanSeq1 || m.SenderKind != "human" || m.Origin.Email != fx.humanAdmin || m.InContext == nil || !*m.InContext {
				t.Fatalf("human message as the agent sees it: %+v, want seq %d, human, email %s, in_context true", m, humanSeq1, fx.humanAdmin)
			}
			stepBatch = rc.Batch
		}},
		{"14-tampered-human-row-dropped", func(t *testing.T) {
			secret := "human two, content that must not appear"
			humanSeq2 = humanSend(t, fx.humanFx, "general", secret)
			tamperSigned(t, fx.sqlite, humanSeq2)
			var rc humanReceipt
			mcp2.call(t, "receive", map[string]any{"session": mcpSess, "ack": stepBatch}, &rc)
			if len(rc.Messages) != 0 || len(rc.Dropped) != 1 || rc.Dropped[0].Seq != humanSeq2 || rc.Dropped[0].Reason != "bad_signature" || rc.Batch == "" {
				t.Fatalf("receive after a tampered row: %+v, want one dropped entry for seq %d with bad_signature and a batch", rc, humanSeq2)
			}
			if strings.Contains(rc.raw, secret) || strings.Contains(rc.raw, `"signed":`) || strings.Contains(rc.raw, `"certificate":`) {
				t.Fatalf("the dropped message leaked into the result: %s", rc.raw)
			}
			stepBatch = rc.Batch
		}},
		{"15-rewound-human-message-silent", func(t *testing.T) {
			var drained humanReceipt
			mcp2.call(t, "receive", map[string]any{"session": mcpSess, "ack": stepBatch}, &drained)
			if len(drained.Messages) != 0 || len(drained.Dropped) != 0 || drained.AckIgnored {
				t.Fatalf("acknowledging the tampered batch: %+v", drained)
			}
			mcp2.call(t, "unsubscribe", map[string]any{"session": mcpSess, "channel": "general"}, new(json.RawMessage))
			// The unsubscribe dropped the session's cursor on the channel (issue
			// #68); the new subscription starts the session at its own mark.
			mcp2.call(t, "subscribe", map[string]any{"session": mcpSess, "channel": "general", "from": "oldest"}, new(json.RawMessage))
			var rc humanReceipt
			mcp2.call(t, "receive", map[string]any{"session": mcpSess}, &rc)
			agents := 0
			for _, m := range rc.Messages {
				if m.SenderKind == "human" || m.Seq == humanSeq1 {
					t.Fatalf("the rewound receive shows the human message again: %s", rc.raw)
				}
				if m.Subject == "e2e-2" || m.Subject == "e2e-3" {
					agents++
				}
			}
			if agents != 2 {
				t.Fatalf("the rewound receive shows %d of the agent messages e2e-2 and e2e-3: %s", agents, rc.raw)
			}
			// A drop is reported each time it is delivered and never enters the seen
			// set (spec 4.11, 4.12): the tampered row comes back as one entry.
			tampered := 0
			for _, d := range rc.Dropped {
				if d.Seq == humanSeq1 {
					t.Fatalf("an entry for the delivered human message: %s", rc.raw)
				}
				if d.Seq == humanSeq2 && d.Reason == "bad_signature" {
					tampered++
				}
			}
			if tampered != 1 || len(rc.Dropped) != 1 {
				t.Fatalf("the rewound receive's dropped list: %s, want exactly one bad_signature entry for seq %d", rc.raw, humanSeq2)
			}
			// Acknowledge everything the rewind brought back, so the identity's mark
			// is where the later tests expect it (they open sessions at it).
			for ack, n := rc.Batch, 0; ack != ""; n++ {
				if n > 20 {
					t.Fatal("still receiving after 20 batches")
				}
				var more humanReceipt
				mcp2.call(t, "receive", map[string]any{"session": mcpSess, "ack": ack}, &more)
				ack = more.Batch
			}
			// The in-process rotation workflow (api/arazzo.yaml) wants a leaf that
			// has signed no human message, so the administrator renews the leaf now.
			status, body := authedCall(t, fx.url(), fx.humanBearer(t, fx.humanAdmin), http.MethodPost, "/v1/admin/signing-keys/rotate", "")
			if status != http.StatusOK {
				t.Fatalf("rotate after the human steps: %d %v", status, body)
			}
		}},
	}
	// The steps are subtests in this order. A step that fails ends the test:
	// the later ones depend on its state.
	for _, st := range steps {
		if !t.Run(st.name, st.fn) {
			t.FailNow()
		}
	}
}

// --- TestExitCodeTable ---------------------------------------------------

// cell opens a fresh hintless session for pat, drained and closed when the
// subtest ends (after the processes it started are killed): a fresh session's
// cursor starts at the identity's acked mark, so an unacked message would wake
// every later cell's session.
func cell(t *testing.T) sessionInfo {
	t.Helper()
	s := openSession(t, fx.homeA, "pat")
	t.Cleanup(func() {
		drain(t, fx.homeA, s.Session)
		if r := run(fx.homeA, "session", "close", "-profile", "lab", "-identity", "pat", s.Session); r.code != 0 {
			t.Errorf("closing cell session %s: exit %d, stderr %q", s.Session, r.code, r.err)
		}
	})
	return s
}

var (
	wakeLineRE = regexp.MustCompile(`^agentmesh: 1 new message\(s\) for pat(-\d+)? on general; call receive$`)
	wakeJSONRE = regexp.MustCompile(`^\{"seq":\d+,"count":1,"channels":\["general"\]\}\n$`)
)

func waitArgs(session string, extra ...string) []string {
	return append([]string{"wait", "-profile", "lab", "-identity", "pat", "-session", session}, extra...)
}

func watchArgs(session string) []string {
	return []string{"watch", "-profile", "lab", "-identity", "pat", "-session", session}
}

// expectExit fails unless p ends with code within d.
func expectExit(t *testing.T, what string, p *proc, want int, d time.Duration) {
	t.Helper()
	code, ok := p.exited(d)
	if !ok || code != want {
		t.Fatalf("%s: exited %v with code %d, want %d within %v; stdout %q, stderr %q", what, ok, code, want, d, p.out.String(), p.errb.String())
	}
}

// settle gives a started command time to arm its watch before the test acts on
// it (a signal before the handler is installed would kill it outright).
func settle() { time.Sleep(1500 * time.Millisecond) }

// harnessGone runs `agentmesh args` under a helper harness and, once ready
// returns (the command is running), closes the helper. It returns the helper
// after the command recorded its exit code.
func harnessGone(t *testing.T, args []string, ready func(h *helper)) *helper {
	t.Helper()
	h := startHelper(t, fx.homeA, args...)
	ready(h)
	if code, ok := h.exitCode(); ok {
		t.Fatalf("the command ended (%s) before its harness did; output %q", code, h.out())
	}
	h.closeStdin()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := h.exitCode(); ok {
			return h
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the command did not end within 8 s of its harness: output %q", h.out())
	return nil
}

func TestExitCodeTable(t *testing.T) {
	home := fx.homeA

	t.Run("wait-0-woke", func(t *testing.T) {
		s := cell(t)
		p := startProc(t, home, waitArgs(s.Session, "-timeout", "30s")...)
		time.Sleep(300 * time.Millisecond)
		sendAs(t, fx.homeB, "sam", "wake", "-subject", "cell")
		expectExit(t, "wait", p, 0, 5*time.Second)
		if !wakeJSONRE.MatchString(p.out.String()) {
			t.Fatalf("wait printed %q", p.out.String())
		}
	})

	t.Run("wait-1-timeout", func(t *testing.T) {
		s := cell(t)
		p := startProc(t, home, waitArgs(s.Session, "-timeout", "1s")...)
		expectExit(t, "wait -timeout 1s", p, 1, 10*time.Second)
		if p.out.String() != "" {
			t.Fatalf("stdout %q, want empty", p.out.String())
		}
	})

	t.Run("wait-2-error", func(t *testing.T) {
		s := cell(t)
		p := startProc(t, home, waitArgs(s.Session, "-timeout", "5s", "-profile", "nosuch")...)
		expectExit(t, "wait -profile nosuch", p, 2, 10*time.Second)
		if !strings.Contains(p.errb.String(), "agentmesh:") || p.out.String() != "" {
			t.Fatalf("stdout %q, stderr %q", p.out.String(), p.errb.String())
		}
		// No -session and no state file for this harness (host C has none).
		r := run(fx.homeC, "wait", "-profile", "lab", "-identity", "kim", "-timeout", "5s")
		if r.code != 2 || !strings.Contains(r.err, "-session") || r.stdout != "" {
			t.Fatalf("wait without -session: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.err)
		}
	})

	t.Run("wait-3-replaced", func(t *testing.T) {
		s := cell(t)
		first := startProc(t, home, waitArgs(s.Session, "-timeout", "30s")...)
		settle()
		second := startProc(t, home, waitArgs(s.Session, "-timeout", "30s")...)
		expectExit(t, "the replaced wait", first, 3, 2*time.Second)
		if first.out.String() != "" || first.errb.String() != "" {
			t.Fatalf("the replaced wait wrote stdout %q, stderr %q", first.out.String(), first.errb.String())
		}
		if !second.running() {
			t.Fatalf("the replacing wait ended: %d, %q", second.code, second.errb.String())
		}
	})

	t.Run("wait-3-signal", func(t *testing.T) {
		s := cell(t)
		p := startProc(t, home, waitArgs(s.Session, "-timeout", "30s")...)
		settle()
		p.signal(syscall.SIGINT)
		expectExit(t, "wait after SIGINT", p, 3, 5*time.Second)
		if p.out.String() != "" {
			t.Fatalf("stdout %q, want empty", p.out.String())
		}
	})

	t.Run("wait-4-harness-gone", func(t *testing.T) {
		s := cell(t)
		// The pre-watcher is replaced once the helper's wait has registered its
		// watch: its exit 3 proves the helper's command is running under the
		// helper before the helper is closed.
		pre := startProc(t, home, waitArgs(s.Session, "-timeout", "30s")...)
		settle()
		h := harnessGone(t, waitArgs(s.Session, "-timeout", "60s"), func(h *helper) {
			expectExit(t, "the pre-watcher", pre, 3, 10*time.Second)
		})
		if code, _ := h.exitCode(); code != "4" || h.out() != "" {
			t.Fatalf("wait after its harness: exit %q, stdout %q, want 4 and empty", code, h.out())
		}
	})

	t.Run("watch-2-error", func(t *testing.T) {
		s := cell(t)
		p := startProc(t, home, append(watchArgs(s.Session), "-profile", "nosuch")...)
		expectExit(t, "watch -profile nosuch", p, 2, 10*time.Second)
		if !strings.Contains(p.errb.String(), "agentmesh:") || p.out.String() != "" {
			t.Fatalf("stdout %q, stderr %q", p.out.String(), p.errb.String())
		}
	})

	t.Run("watch-3-replaced", func(t *testing.T) {
		s := cell(t)
		first := startProc(t, home, watchArgs(s.Session)...)
		settle()
		second := startProc(t, home, watchArgs(s.Session)...)
		expectExit(t, "the replaced watch", first, 3, 2*time.Second)
		if first.out.String() != "" || first.errb.String() != "" {
			t.Fatalf("the replaced watch wrote stdout %q, stderr %q", first.out.String(), first.errb.String())
		}
		if !second.running() {
			t.Fatalf("the replacing watch ended: %d, %q", second.code, second.errb.String())
		}
	})

	t.Run("watch-3-signal", func(t *testing.T) {
		s := cell(t)
		p := startProc(t, home, watchArgs(s.Session)...)
		settle()
		p.signal(syscall.SIGHUP)
		expectExit(t, "watch after SIGHUP", p, 3, 5*time.Second)
		if p.out.String() != "" {
			t.Fatalf("stdout %q, want empty", p.out.String())
		}
	})

	t.Run("watch-4-harness-gone", func(t *testing.T) {
		s := cell(t)
		// Readiness: a message waits before the watch is armed, so its first
		// wake line proves the command found its harness and is looping.
		sendAs(t, fx.homeB, "sam", "ready", "-subject", "cell")
		h := harnessGone(t, watchArgs(s.Session), func(h *helper) {
			deadline := time.Now().Add(10 * time.Second)
			for !strings.HasSuffix(h.out(), "\n") {
				if time.Now().After(deadline) {
					t.Fatal("the watch printed no wake line within 10 s")
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
		code, _ := h.exitCode()
		lines := completeLines(h.out())
		if code != "4" || len(lines) != 1 || !wakeLineRE.MatchString(lines[0]) {
			t.Fatalf("watch after its harness: exit %q, stdout %q, want 4 and the one wake line", code, h.out())
		}
	})

	t.Run("watch-never-0-or-1", func(t *testing.T) {
		s := cell(t)
		sendAs(t, fx.homeB, "sam", "wake", "-subject", "cell")
		p := startProc(t, home, watchArgs(s.Session)...)
		lines := p.waitLines(1, 10*time.Second)
		if len(lines) != 1 || !wakeLineRE.MatchString(lines[0]) {
			t.Fatalf("watch printed %q, want one wake line", p.out.String())
		}
		time.Sleep(6 * time.Second) // watchMinGap (5 s) plus 1 s
		if !p.running() {
			t.Fatalf("watch ended on its own with %d: stderr %q", p.code, p.errb.String())
		}
		p.signal(syscall.SIGTERM)
		expectExit(t, "watch after SIGTERM", p, 3, 5*time.Second)
	})
}

// foreignIssuer is an issuer at url over a leaf of its own root and its own
// throwaway database, on the real clock: it mints bearers the server under
// test does not know.
func foreignIssuer(t *testing.T, url string) *token.Issuer {
	t.Helper()
	st, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "foreign.sqlite"), sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c, err := core.New(st, core.Defaults(), core.Options{Notifier: notify.NewMemory()})
	if err != nil {
		t.Fatal(err)
	}
	iss, err := token.NewIssuer(context.Background(), url, trusttest.New(t, time.Time{}).Manager(t, c), time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	return iss
}

// TestClientHasNoCACommand: the root CA tool is agentmesh-deploy's, not the
// client's (ADR 0030 Decision 7).
func TestClientHasNoCACommand(t *testing.T) {
	r := run(fx.homeA, "ca", "init", "-dir", t.TempDir())
	if r.code != 2 || !strings.Contains(r.err, `unknown command "ca"`) {
		t.Fatalf("ca init: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.err)
	}
}
