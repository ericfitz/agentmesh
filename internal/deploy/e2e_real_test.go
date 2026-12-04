//go:build deploye2e && !windows

package deploy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/client"
	"github.com/ericfitz/agentmesh/internal/profile"
)

// TestDeployEndToEnd runs agentmesh-deploy (in process) against the real
// docker: one deployment, eight phases, each stopping the test on failure.
// A second run starts from a fresh name, config dir and data dir, and the
// cleanup removes the project's containers and volumes whatever happened.
func TestDeployEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatalf("docker not found: %v", err)
	}
	if os.Getenv("AGENTMESH_DOCKER") != "" {
		t.Fatal("AGENTMESH_DOCKER is set; this test needs the real docker")
	}
	if l, err := net.Listen("tcp", "127.0.0.1:8765"); err != nil {
		t.Fatalf("port 8765 (the fixed OIDC callback port) is busy: %v", err)
	} else {
		_ = l.Close()
	}
	e := &e2e{t: t, name: fmt.Sprintf("e2e%d", os.Getpid())}
	// A deadline inside the test's own, so t.Cleanup runs before go test's timeout panics.
	e.ctx = context.Background()
	if dl, ok := t.Deadline(); ok {
		var cancel context.CancelFunc
		e.ctx, cancel = context.WithDeadline(context.Background(), dl.Add(-2*time.Minute))
		t.Cleanup(cancel)
	}
	e.project = "agentmesh-deploy-" + e.name
	e.cfg, e.data = t.TempDir(), t.TempDir()
	e.port, e.dexPort = twoFreeLoopbackPorts(t)
	e.bin = filepath.Join(t.TempDir(), "agentmesh")
	t.Cleanup(func() {
		out, err := exec.Command("docker", "compose", "-p", e.project, "down", "-v", "--remove-orphans").CombinedOutput()
		if err != nil {
			t.Logf("cleanup: docker compose down -v: %v: %s", err, out)
		}
	})

	build := exec.Command("go", "build", "-trimpath", "-o", e.bin, ".")
	build.Dir = moduleRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build agentmesh: %v\n%s", err, out)
	}

	phases := []struct {
		name string
		run  func(*testing.T)
	}{
		{"up", e.phaseUp}, {"agent", e.phaseAgent}, {"human", e.phaseHuman},
		{"second-up", e.phaseSecondUp}, {"commands", e.phaseCommands},
		{"down-up", e.phaseDownUp}, {"purge", e.phasePurge}, {"new-root", e.phaseNewRoot},
	}
	for _, p := range phases {
		if !t.Run(p.name, p.run) {
			t.Fatalf("phase %s failed", p.name)
		}
	}
}

type e2e struct {
	t                *testing.T
	ctx              context.Context
	name, project    string
	cfg, data, bin   string
	port, dexPort    int
	firstConfig      []byte
	serverID, startT string
}

const e2eHuman = "person@example.com"

func (e *e2e) environ() []string {
	return append(os.Environ(), "AGENTMESH_CONFIG_DIR="+e.cfg, "AGENTMESH_DATA_DIR="+e.data,
		"AGENTMESH_PROFILE=", "AGENTMESH_IDENTITY=")
}

// deploy runs the tool in process.
func (e *e2e) deploy(stdin string, args ...string) (code int, stdout, stderr string) {
	var o, er bytes.Buffer
	ctx, cancel := context.WithTimeout(e.ctx, 8*time.Minute)
	defer cancel()
	code = Main(ctx, args, e.environ(), strings.NewReader(stdin), &o, &er)
	e.t.Logf("agentmesh-deploy %s: exit %d\nstdout: %s\nstderr: %s", strings.Join(args, " "), code, o.String(), er.String())
	return code, o.String(), er.String()
}

func (e *e2e) up(extra ...string) (int, string, string) {
	args := []string{"up", "-name", e.name, "-port", strconv.Itoa(e.port), "-dex-port", strconv.Itoa(e.dexPort),
		"-image", "agentmesh-server:local", "-human", e2eHuman}
	return e.deploy("", append(args, extra...)...)
}

// client runs the agentmesh binary in a directory with no repository file.
func (e *e2e) client(args ...string) (int, string, string) {
	cmd := exec.CommandContext(e.ctx, e.bin, args...)
	cmd.Dir = e.t.TempDir()
	cmd.Env = e.environ()
	var o, er bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &er
	code := 0
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			e.t.Fatalf("agentmesh %v: %v", args, err)
		}
		code = ee.ExitCode()
	}
	e.t.Logf("agentmesh %s: exit %d\nstdout: %s\nstderr: %s", strings.Join(args, " "), code, o.String(), er.String())
	return code, o.String(), er.String()
}

func (e *e2e) docker(args ...string) string {
	e.t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		e.t.Fatalf("docker %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (e *e2e) discover() (int, error) {
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/v1/discover", e.port))
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func (e *e2e) loadProfile() profile.Profile {
	e.t.Helper()
	cfg, err := profile.Load(filepath.Join(e.cfg, "config.json"))
	if err != nil {
		e.t.Fatal(err)
	}
	p, ok := cfg.Profiles["default"]
	if !ok {
		e.t.Fatal("no default profile in config.json")
	}
	return p
}

func (e *e2e) serverContainer() (id, started string) {
	e.t.Helper()
	id = e.docker("ps", "-q", "--filter", "label=com.docker.compose.project="+e.project, "--filter", "label=com.docker.compose.service=server")
	if id == "" {
		e.t.Fatal("no server container")
	}
	return id, e.docker("inspect", "-f", "{{.State.StartedAt}}", id)
}

func (e *e2e) volumes() string {
	return e.docker("volume", "ls", "--filter", "label=com.docker.compose.project="+e.project, "--format", "{{.Name}}")
}

func (e *e2e) phaseUp(t *testing.T) {
	code, _, _ := e.up()
	if code != 0 {
		t.Fatalf("up exit %d", code)
	}
	if st, err := e.discover(); err != nil || st != 200 {
		t.Fatalf("discover = %d, %v", st, err)
	}
	p := e.loadProfile()
	if want := fmt.Sprintf("http://localhost:%d", e.port); p.Server != want {
		t.Errorf("server %q, want %q (the tool's url for a loopback listener)", p.Server, want)
	}
	if p.RootThumbprint == "" || p.Installation != "deploy-"+e.name || p.OIDC == nil {
		t.Errorf("profile %+v", p)
	}
	e.serverID, e.startT = e.serverContainer()
	if u := e.docker("inspect", "-f", "{{.Config.User}}", e.serverID); u != "nonroot" {
		t.Errorf("server user %q, want nonroot", u)
	}
	b, err := os.ReadFile(filepath.Join(e.cfg, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	e.firstConfig = b
}

func (e *e2e) phaseAgent(t *testing.T) {
	if code, _, _ := e.client("register", "-identity", "e2e-agent"); code != 0 {
		t.Fatalf("register exit %d", code)
	}
	if code, _, _ := e.client("status", "-identity", "e2e-agent"); code != 0 {
		t.Fatalf("status exit %d", code)
	}
}

func (e *e2e) phaseHuman(t *testing.T) {
	pw, err := os.ReadFile(filepath.Join(e.cfg, "deploy", e.name, "dex-password"))
	if err != nil {
		t.Fatal(err)
	}
	password := strings.TrimSpace(string(pw))
	var browserErr = make(chan error, 1)
	ctx, cancel := context.WithTimeout(e.ctx, 2*time.Minute)
	defer cancel()
	open := func(raw string) error {
		go func() {
			err := walkDex(raw, e2eHuman, password)
			browserErr <- err
			if err != nil {
				cancel() // the sign-in cannot finish: fail now, not after the timeout
			}
		}()
		return nil
	}
	c, err := client.Open(ctx, client.Options{
		Environ: e.environ(), Cwd: t.TempDir(), HumanSignIn: true, HumanOpenBrowser: open,
	})
	if err != nil {
		select {
		case berr := <-browserErr:
			t.Fatalf("Open: %v (browser: %v)", err, berr)
		default:
		}
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close() }()
	// Bus.Status needs an administrator, so the proof is the identity the sign-in
	// produced and a session opened with it.
	if _, err := c.Bus.Open(ctx, bus.OpenSessionInput{Hint: "e2e-human"}); err != nil {
		t.Fatalf("open session as the human: %v", err)
	}
	if c.Resolved.Identity != e2eHuman {
		t.Errorf("identity %q", c.Resolved.Identity)
	}
	// up -human admits the human but does not make them an administrator.
	if code, out, _ := e.deploy("", "admin", "-name", e.name, "admins", "list"); code != 0 || strings.Contains(out, e2eHuman) {
		t.Errorf("admins list exit %d, names the human: %q", code, out)
	}
}

// walkDex is the browser: GET the authorization URL, follow to the login form,
// POST the credentials to the form's action and follow redirects to the callback.
func walkDex(raw, login, password string) error {
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar, Timeout: 30 * time.Second}
	resp, err := hc.Get(raw)
	if err != nil {
		if strings.Contains(err.Error(), "/callback") {
			return nil
		}
		return err
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if strings.Contains(resp.Request.URL.Path, "/callback") {
		return nil
	}
	m := regexp.MustCompile(`<form[^>]*action="([^"]*)"`).FindSubmatch(body)
	if m == nil {
		return fmt.Errorf("no login form at %s (status %d): %.300s", resp.Request.URL, resp.StatusCode, body)
	}
	action := strings.ReplaceAll(string(m[1]), "&amp;", "&")
	au, err := resp.Request.URL.Parse(action)
	if err != nil {
		return err
	}
	resp, err = hc.PostForm(au.String(), url.Values{"login": {login}, "password": {password}})
	if err != nil {
		return err
	}
	b2, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(resp.Request.URL.Path, "/callback") {
		return fmt.Errorf("after login at %s (status %d): %.300s", resp.Request.URL, resp.StatusCode, b2)
	}
	return nil
}

func (e *e2e) phaseSecondUp(t *testing.T) {
	code, out, _ := e.up()
	if code != 0 || !strings.Contains(out, "nothing changed") {
		t.Fatalf("second up exit %d, stdout %q", code, out)
	}
	id, started := e.serverContainer()
	if id != e.serverID || started != e.startT {
		t.Errorf("server container %s %s, was %s %s", id, started, e.serverID, e.startT)
	}
}

func (e *e2e) phaseCommands(t *testing.T) {
	code, out, _ := e.deploy("", "status", "-name", e.name)
	if code != 0 || !strings.Contains(out, "answering yes") {
		t.Errorf("status exit %d: %s", code, out)
	}
	code, out, _ = e.deploy("", "logs", "-name", e.name, "-n", "50")
	if code != 0 || !strings.Contains(out, "agentmesh server listening on") {
		t.Errorf("logs exit %d: %s", code, out)
	}
	if code, _, _ = e.deploy("", "admin", "-name", e.name, "admins", "list"); code != 0 {
		t.Errorf("admin admins list exit %d", code)
	}
}

func (e *e2e) phaseDownUp(t *testing.T) {
	if code, _, _ := e.deploy("", "down", "-name", e.name); code != 0 {
		t.Fatalf("down exit %d", code)
	}
	if _, err := e.discover(); err == nil {
		t.Error("the probe still answers after down")
	}
	vols := e.volumes()
	if !strings.Contains(vols, "_trust") || !strings.Contains(vols, "_pgdata") {
		t.Errorf("volumes after down: %q", vols)
	}
	if code, _, _ := e.deploy("", "up", "-name", e.name); code != 0 {
		t.Fatalf("up exit %d", code)
	}
	if code, _, _ := e.client("status", "-identity", "e2e-agent"); code != 0 {
		t.Fatalf("status for e2e-agent after down and up exit %d (database or trust material lost)", code)
	}
}

func (e *e2e) phasePurge(t *testing.T) {
	code, _, _ := e.deploy("no\n", "down", "-name", e.name, "-purge")
	if code != 1 {
		t.Errorf("purge answered no: exit %d, want 1", code)
	}
	if e.volumes() == "" {
		t.Fatal("volumes removed after a no")
	}
	if code, _, _ = e.deploy("yes\n", "down", "-name", e.name, "-purge"); code != 0 {
		t.Fatalf("purge answered yes: exit %d", code)
	}
	if v := e.volumes(); v != "" {
		t.Errorf("volumes remain: %q", v)
	}
	if _, err := os.Stat(filepath.Join(e.cfg, "deploy", e.name)); !os.IsNotExist(err) {
		t.Errorf("state directory remains: %v", err)
	}
}

func (e *e2e) phaseNewRoot(t *testing.T) {
	code, _, stderr := e.up()
	if code != 0 {
		t.Fatalf("up exit %d", code)
	}
	if !strings.Contains(stderr, "pins root") || !strings.Contains(stderr, "agentmesh register -accept-new-root") {
		t.Errorf("notice A missing on stderr: %q", stderr)
	}
	after, err := os.ReadFile(filepath.Join(e.cfg, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, e.firstConfig) {
		t.Errorf("config.json changed by up:\nbefore %s\nafter %s", e.firstConfig, after)
	}
	m := regexp.MustCompile(`set "root_thumbprint" to (\S+) in`).FindStringSubmatch(stderr)
	if m == nil {
		t.Fatalf("notice A names no new thumbprint: %q", stderr)
	}
	cfgFile := filepath.Join(e.cfg, "config.json")
	cfg, err := profile.Load(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Profiles["default"]
	p.RootThumbprint = m[1]
	cfg.Profiles["default"] = p
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := e.client("register", "-identity", "e2e-agent", "-accept-new-root"); code != 0 {
		t.Fatalf("register -accept-new-root exit %d", code)
	}
	if code, _, _ := e.client("status", "-identity", "e2e-agent"); code != 0 {
		t.Fatalf("status after the new root exit %d", code)
	}
}

// twoFreeLoopbackPorts holds both listeners until both ports are chosen, so
// the two cannot be equal.
func twoFreeLoopbackPorts(t *testing.T) (int, int) {
	t.Helper()
	var ports [2]int
	for i := range ports {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		ports[i] = l.Addr().(*net.TCPAddr).Port
	}
	return ports[0], ports[1]
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(strings.TrimSpace(string(out)))
}
