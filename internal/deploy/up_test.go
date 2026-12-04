package deploy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/pki"
	"github.com/ericfitz/agentmesh/internal/pki/rootca"
)

// answering listens on 127.0.0.1:0 and serves 200 on /v1/discover.
func answering(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/discover" {
			w.WriteHeader(200)
			return
		}
		w.WriteHeader(404)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().(*net.TCPAddr).Port
}

// freePort is a port nobody listens on.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return p
}

func upRun(f *fake, port int, args ...string) (int, string, string) {
	a := append([]string{"up", "-image", "test:1", "-port", fmt.Sprint(port)}, args...)
	var o, e bytes.Buffer
	code := Main(context.Background(), a, f.environ(), strings.NewReader(""), &o, &e)
	return code, o.String(), e.String()
}

// upPlain runs up with only the given arguments.
func upPlain(f *fake, args ...string) (int, string, string) {
	var o, e bytes.Buffer
	code := Main(context.Background(), append([]string{"up"}, args...), f.environ(), strings.NewReader(""), &o, &e)
	return code, o.String(), e.String()
}

// callID names a call by its row of the docker table.
func callID(a []string) string {
	j := strings.Join(a, " ")
	switch {
	case j == "version --format {{.Server.Version}}":
		return "D1"
	case j == "compose version --short":
		return "D2"
	case strings.HasPrefix(j, "volume ls"):
		return "D4"
	case strings.HasSuffix(j, " ps -a --format json"):
		return "D3"
	case strings.HasSuffix(j, "up --no-start --remove-orphans"):
		return "D5"
	case strings.HasSuffix(j, "cp - server:/trust"):
		return "D6"
	case strings.HasSuffix(j, "cp - dex:/etc/dex/deploy"):
		return "D7"
	case strings.Contains(j, "exec -T server /agentmesh-server admin create-human "):
		return "D12"
	case strings.Contains(j, "exec -T server /agentmesh-server admin users add -identity "):
		return "D12b"
	case strings.HasSuffix(j, "up -d --wait postgres"):
		return "D8"
	case strings.HasSuffix(j, "admin ca csr"):
		return "D9"
	case strings.HasSuffix(j, "admin ca install /dev/stdin"):
		return "D10"
	case strings.HasSuffix(j, "up -d --remove-orphans"):
		return "D11"
	case strings.HasPrefix(j, "inspect "):
		return "D13"
	case strings.HasPrefix(j, "image inspect"):
		return "D14"
	case strings.Contains(j, " logs "):
		return "D15"
	case strings.HasSuffix(j, "down --remove-orphans"):
		return "D17"
	case strings.HasSuffix(j, "down -v --remove-orphans"):
		return "D18"
	}
	return "?" + j
}

func ids(calls [][]string) string {
	var out []string
	for _, c := range calls {
		out = append(out, callID(c))
	}
	return strings.Join(out, " ")
}

func (f *fake) callIndex(id string) int {
	for i, c := range f.calls() {
		if callID(c) == id {
			return i
		}
	}
	return -1
}

func (f *fake) callIndexFrom(id string, from int) int {
	for i, c := range f.calls() {
		if i >= from && callID(c) == id {
			return i
		}
	}
	return -1
}

func stateDirOf(f *fake, name string) string { return filepath.Join(f.dir, "deploy", name) }

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustUp(t *testing.T, f *fake, port int, args ...string) string {
	t.Helper()
	code, out, errs := upRun(f, port, args...)
	if code != 0 {
		t.Fatalf("up: exit %d\nstdout: %s\nstderr: %s", code, out, errs)
	}
	return out
}

func TestUpFirstRun(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	out := mustUp(t, f, port)
	if got, want := ids(f.calls()), "D1 D2 D3 D4 D5 D6 D8 D9 D10 D11"; got != want {
		t.Fatalf("calls %s, want %s", got, want)
	}
	dir := stateDirOf(f, "default")
	root, err := rootca.Root(filepath.Join(dir, "root"))
	if err != nil {
		t.Fatal(err)
	}
	th := pki.Thumbprint(root.Raw)
	entries := f.tarEntries("server")
	sum := sha256.Sum256(pki.EncodePEM("CERTIFICATE", root.Raw))
	if len(entries) != 1 || entries[0].Name != "root.pem" || entries[0].Mode != 0o444 || entries[0].SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("D6 tar: %+v", entries)
	}
	cert, err := pki.ParseCertificatePEM(f.stdin(f.callIndex("D10")))
	if err != nil {
		t.Fatal(err)
	}
	if cert.Subject.CommonName != "deploy-default" || cert.CheckSignatureFrom(root) != nil {
		t.Fatalf("D10 certificate: %s %v", cert.Subject.CommonName, cert.CheckSignatureFrom(root))
	}
	for _, want := range []string{fmt.Sprintf("deployment default is up at http://localhost:%d", port), "root thumbprint " + th} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q: %s", want, out)
		}
	}
	for _, n := range []string{"deployment.json", "root/root.pem", "intermediate.pem", "compose.yml", "server.env", "postgres.env"} {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Errorf("missing %s: %v", n, err)
		}
	}
}

type snap struct {
	size int64
	mod  time.Time
}

func snapshot(t *testing.T, dir string) map[string]snap {
	t.Helper()
	m := map[string]snap{}
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			m[p] = snap{fi.Size(), fi.ModTime()}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestUpSecondRunChangesNothing(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	mustUp(t, f, port)
	before := snapshot(t, stateDirOf(f, "default"))
	n := len(f.calls())
	for i, args := range [][]string{{"-image", "test:1", "-port", fmt.Sprint(port)}, {}, {"-name", "default"}} {
		code, out, errs := upPlain(f, args...)
		if code != 0 || !strings.Contains(out, "is already running") || !strings.Contains(out, "nothing changed") {
			t.Fatalf("run %d: %d %q %q", i, code, out, errs)
		}
		if got := ids(f.calls()[n:]); got != "D1 D2 D3 D13 D14" {
			t.Fatalf("run %d calls: %s", i, got)
		}
		n = len(f.calls())
		after := snapshot(t, stateDirOf(f, "default"))
		if fmt.Sprint(before) != fmt.Sprint(after) {
			t.Fatalf("run %d changed files:\n%v\n%v", i, before, after)
		}
	}
}

func TestUpOverlapIsSerialized(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	env := f.environ()
	s, err := openState(env, "default")
	if err != nil {
		t.Fatal(err)
	}
	release, err := acquire(context.Background(), s, &lockedBuffer{})
	if err != nil {
		t.Fatal(err)
	}
	var o bytes.Buffer
	e := &lockedBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- Main(context.Background(), []string{"up", "-image", "test:1", "-port", fmt.Sprint(port)}, env, strings.NewReader(""), &o, e)
	}()
	// Under -race every fake docker call takes a while: wait for the notice (it
	// comes after D1 and D2), then give the run time to wrongly go further.
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(e.String(), "waiting for another") && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(600 * time.Millisecond)
	if got := ids(f.calls()); got != "D1 D2" {
		t.Fatalf("while locked: %s", got)
	}
	if !strings.Contains(e.String(), "waiting for another") {
		t.Fatalf("no waiting notice: %q", e.String())
	}
	release()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d: %s", code, e.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("up did not finish after the lock was released")
	}
}

func TestUpAfterFailedUp(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	f.set("fail", map[string]int{"up -d --remove-orphans": 1})
	code, _, errs := upRun(f, port)
	if code != 1 || !strings.Contains(errs, "docker up -d --remove-orphans failed (exit") {
		t.Fatalf("%d %q", code, errs)
	}
	dir := stateDirOf(f, "default")
	root1 := readFile(t, filepath.Join(dir, "root", "root.pem"))
	cert1 := f.stdin(f.callIndex("D10"))
	f.set("fail", map[string]int{})
	mustUp(t, f, port)
	if got := readFile(t, filepath.Join(dir, "root", "root.pem")); !bytes.Equal(got, root1) {
		t.Fatal("root changed")
	}
	idx := -1
	for i, c := range f.calls() {
		if callID(c) == "D10" {
			idx = i
		}
	}
	if cert2 := f.stdin(idx); !bytes.Equal(cert1, cert2) {
		t.Fatal("the intermediate was signed again")
	}
}

func TestUpServerNeverAnswers(t *testing.T) {
	f := newFake(t)
	port := freePort(t)
	start := time.Now()
	code, _, errs := upRun(f, port, "-wait", "1s")
	if code != 1 || time.Since(start) > 30*time.Second {
		t.Fatalf("%d after %v: %s", code, time.Since(start), errs)
	}
	if !strings.Contains(errs, "did not answer") || !strings.Contains(errs, "fake log line") {
		t.Fatalf("stderr: %q", errs)
	}
	found := false
	for _, c := range f.calls() {
		if callID(c) == "D15" && strings.HasSuffix(strings.Join(c, " "), "logs --tail 20 server") {
			found = true
		}
	}
	if !found {
		t.Fatal("no D15 with --tail 20 server")
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Skipf("port taken: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	if code, _, errs := upRun(f, port, "-wait", "10s"); code != 0 {
		t.Fatalf("with a listener: %d %s", code, errs)
	}
}

func TestUpRefusesForeignDeployment(t *testing.T) {
	for _, withContainer := range []bool{true, false} {
		f := newFake(t)
		port := answering(t)
		proj := "agentmesh-deploy-default"
		cs := fakeStateDir(t, twoServiceCompose)
		fakeRun(t, f, "", "compose", "-p", proj, "-f", cs.path("compose.yml"), "--project-directory", cs.Dir, "up", "--no-start", "--remove-orphans")
		if !withContainer {
			fakeRun(t, f, "", "compose", "-p", proj, "down", "--remove-orphans")
		}
		n := len(f.calls())
		code, _, errs := upRun(f, port)
		if code != 1 || !strings.Contains(errs, "did not create") || !strings.Contains(errs, "docker compose -p agentmesh-deploy-default down -v --remove-orphans") {
			t.Fatalf("container=%v: %d %q", withContainer, code, errs)
		}
		if got := ids(f.calls()[n:]); got != "D1 D2 D3 D4" {
			t.Fatalf("calls: %s", got)
		}
		dir := stateDirOf(f, "default")
		for _, n := range []string{"deployment.json", "root"} {
			if _, err := os.Stat(filepath.Join(dir, n)); err == nil {
				t.Errorf("%s exists", n)
			}
		}
	}
}

func TestUpAfterDownRestoresDeployment(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	mustUp(t, f, port, "-postgres", "postgres://u:pw@db.example/x", "-set", "a=1")
	fakeRun(t, f, "", "compose", "-p", "agentmesh-deploy-default", "down", "--remove-orphans")
	mustUp(t, f, port)
	dir := stateDirOf(f, "default")
	env := string(readFile(t, filepath.Join(dir, "server.env")))
	if !strings.Contains(env, "postgres://u:pw@db.example/x") || !strings.Contains(env, "AGENTMESH_SERVER_A='1'") {
		t.Fatalf("server.env: %s", env)
	}
	if strings.Contains(string(readFile(t, filepath.Join(dir, "compose.yml"))), "  postgres:") {
		t.Fatal("compose.yml has a postgres service")
	}
}

func TestUpDeploysRebuiltImage(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	mustUp(t, f, port)
	f.set("image_id", "sha256:2")
	n := len(f.calls())
	out := mustUp(t, f, port)
	if strings.Contains(out, "nothing changed") {
		t.Fatalf("stdout: %s", out)
	}
	if !strings.Contains(ids(f.calls()[n:]), "D11") {
		t.Fatalf("calls: %s", ids(f.calls()[n:]))
	}
	code, out, errs := upPlain(f)
	if code != 0 || !strings.Contains(out, "nothing changed") {
		t.Fatalf("third up: %d %q %q", code, out, errs)
	}
}

func TestUpLostTrustVolume(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	mustUp(t, f, port)
	dir := stateDirOf(f, "default")
	root1 := readFile(t, filepath.Join(dir, "root", "root.pem"))
	cert1 := f.stdin(f.callIndex("D10"))
	fakeRun(t, f, "", "compose", "-p", "agentmesh-deploy-default", "down", "-v", "--remove-orphans")
	mustUp(t, f, port)
	last := -1
	for i, c := range f.calls() {
		if callID(c) == "D10" {
			last = i
		}
	}
	cert2 := f.stdin(last)
	if bytes.Equal(cert1, cert2) {
		t.Fatal("the old intermediate was reinstalled for a new key")
	}
	if got := readFile(t, filepath.Join(dir, "root", "root.pem")); !bytes.Equal(got, root1) {
		t.Fatal("root changed")
	}
}

func passwordOf(t *testing.T, dir string) string {
	t.Helper()
	for _, l := range strings.Split(string(readFile(t, filepath.Join(dir, "postgres.env"))), "\n") {
		if v, ok := strings.CutPrefix(l, "POSTGRES_PASSWORD="); ok {
			return v
		}
	}
	t.Fatal("no POSTGRES_PASSWORD")
	return ""
}

func TestUpAfterDownKeepsThePassword(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	mustUp(t, f, port)
	dir := stateDirOf(f, "default")
	a := passwordOf(t, dir)
	fakeRun(t, f, "", "compose", "-p", "agentmesh-deploy-default", "down", "--remove-orphans")
	mustUp(t, f, port)
	if b := passwordOf(t, dir); a != b || len(strings.Trim(a, "'")) != 48 {
		t.Fatalf("%q then %q", a, b)
	}
}

func TestUpRenewsNearExpiry(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	mustUp(t, f, port)
	dir := stateDirOf(f, "default")
	s, err := openState(f.environ(), "default")
	if err != nil {
		t.Fatal(err)
	}
	d := newDocker(f.environ())
	csr, err := d.output(context.Background(), nil, s.compose("run", "--rm", "--no-deps", "-T", "server", "admin", "ca", "csr")...)
	if err != nil {
		t.Fatal(err)
	}
	req, err := pki.ParseRequestPEM(csr)
	if err != nil {
		t.Fatal(err)
	}
	short, err := rootca.Sign(filepath.Join(dir, "root"), req, 10, true, time.Now(), caReadKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "intermediate.pem"), pki.EncodePEM("CERTIFICATE", short.Raw), 0o600); err != nil {
		t.Fatal(err)
	}
	out := mustUp(t, f, port)
	if strings.Contains(out, "nothing changed") {
		t.Fatalf("stdout: %s", out)
	}
	last := -1
	for i, c := range f.calls() {
		if callID(c) == "D10" {
			last = i
		}
	}
	cert, err := pki.ParseCertificatePEM(f.stdin(last))
	if err != nil {
		t.Fatal(err)
	}
	if time.Until(cert.NotAfter) < 300*24*time.Hour {
		t.Fatalf("renewed certificate ends %v", cert.NotAfter)
	}
}

func TestSecretsNeverOnArgv(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	code, out, errs := upRun(f, port, "-name", "ext", "-postgres", "postgres://u:s3cretpw@db.example/x", "-set", "inspection_token=tok3n")
	if code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	code, out2, errs2 := upRun(f, port, "-name", "sib")
	if code != 0 {
		t.Fatalf("%d %s", code, errs2)
	}
	pw := passwordOf(t, stateDirOf(f, "sib"))
	pw = strings.Trim(pw, "'")
	if len(pw) != 48 {
		t.Fatalf("password %q", pw)
	}
	all := out + errs + out2 + errs2
	for _, c := range f.calls() {
		all += strings.Join(c, "\x00") + "\n"
	}
	for _, secret := range []string{"s3cretpw", "tok3n", pw} {
		if strings.Contains(all, secret) {
			t.Errorf("%q leaked", secret)
		}
	}
}

func TestUpPreflightFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		prep func(f *fake) []string
		want string
	}{
		{"daemon down", func(f *fake) []string { f.set("fail", map[string]int{"version --format": 1}); return f.environ() }, "not running"},
		{"no compose", func(f *fake) []string { f.set("fail", map[string]int{"compose version": 1}); return f.environ() }, "compose plugin"},
		{"no binary", func(f *fake) []string {
			return []string{"AGENTMESH_DOCKER=" + filepath.Join(f.dir, "nowhere"), "AGENTMESH_CONFIG_DIR=" + f.dir}
		}, "cannot run"},
	} {
		f := newFake(t)
		env := tc.prep(f)
		var o, e bytes.Buffer
		code := Main(context.Background(), []string{"up", "-image", "test:1"}, env, strings.NewReader(""), &o, &e)
		if code != 1 || !strings.Contains(e.String(), tc.want) {
			t.Errorf("%s: %d %q", tc.name, code, e.String())
		}
		if _, err := os.Stat(filepath.Join(f.dir, "deploy")); err == nil {
			t.Errorf("%s: the state directory was created", tc.name)
		}
	}
}

func TestUpUsage(t *testing.T) {
	for _, args := range [][]string{{"-name", "BAD"}, {"-set", "registration"}, {"-set", "listen=x"}, {"-postgres", "x"}} {
		f := newFake(t)
		code, _, errs := upPlain(f, append([]string{"-image", "test:1"}, args...)...)
		if code != 2 || errs == "" {
			t.Errorf("%v: %d %q", args, code, errs)
		}
		if n := len(f.calls()); n != 0 {
			t.Errorf("%v: %d docker calls", args, n)
		}
	}
}

func TestUpRefusesMissingRoot(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	mustUp(t, f, port)
	dir := stateDirOf(f, "default")
	if err := os.RemoveAll(filepath.Join(dir, "root")); err != nil {
		t.Fatal(err)
	}
	n := len(f.calls())
	code, _, errs := upRun(f, port)
	want := "recorded in " + dir + " but its root CA (" + filepath.Join(dir, "root") + ") is missing"
	if code != 1 || !strings.Contains(errs, want) || !strings.Contains(errs, "agentmesh-deploy down -purge -name default") {
		t.Fatalf("%d %q", code, errs)
	}
	if _, err := os.Stat(filepath.Join(dir, "root")); err == nil {
		t.Fatal("a new root was created")
	}
	if got := ids(f.calls()[n:]); got != "D1 D2" {
		t.Fatalf("calls: %s", got)
	}
}

func TestUpReplacedRootGetsNewIntermediate(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	mustUp(t, f, port)
	dir := stateDirOf(f, "default")
	if err := os.RemoveAll(filepath.Join(dir, "root")); err != nil {
		t.Fatal(err)
	}
	if _, err := rootca.Init(filepath.Join(dir, "root"), "other root", 0, time.Now(), caRestrict); err != nil {
		t.Fatal(err)
	}
	out := mustUp(t, f, port)
	if strings.Contains(out, "nothing changed") {
		t.Fatalf("stdout: %s", out)
	}
	root, err := rootca.Root(filepath.Join(dir, "root"))
	if err != nil {
		t.Fatal(err)
	}
	last := -1
	for i, c := range f.calls() {
		if callID(c) == "D10" {
			last = i
		}
	}
	cert, err := pki.ParseCertificatePEM(f.stdin(last))
	if err != nil || cert.CheckSignatureFrom(root) != nil {
		t.Fatalf("the installed intermediate does not chain to the new root: %v", err)
	}
}

func TestWaitForServer(t *testing.T) {
	// Times out within the window.
	url := fmt.Sprintf("http://127.0.0.1:%d/v1/discover", freePort(t))
	start := time.Now()
	if err := waitForServer(context.Background(), url, time.Second); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("timeout: %v after %v", err, time.Since(start))
	}
	// Returns on cancel.
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	start = time.Now()
	if err := waitForServer(ctx, url, time.Minute); err != context.Canceled || time.Since(start) > 10*time.Second {
		t.Fatalf("cancel: %v after %v", err, time.Since(start))
	}
	// Succeeds when a listener comes up late.
	port := freePort(t)
	late := fmt.Sprintf("http://127.0.0.1:%d/v1/discover", port)
	go func() {
		time.Sleep(1200 * time.Millisecond)
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })}
		t.Cleanup(func() { _ = srv.Close() })
		_ = srv.Serve(ln)
	}()
	if err := waitForServer(context.Background(), late, 30*time.Second); err != nil {
		t.Fatalf("late listener: %v", err)
	}
}

func TestProbeIgnoresRedirects(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/discover" {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
			return
		}
		w.WriteHeader(200)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	if probe(context.Background(), "http://"+ln.Addr().String()+"/v1/discover", 2*time.Second) {
		t.Fatal("a redirect to a 200 counted as an answer")
	}
}

func TestUpInterruptedDuringWait(t *testing.T) {
	f := newFake(t)
	port := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	var o, e bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- Main(ctx, []string{"up", "-image", "test:1", "-port", fmt.Sprint(port), "-wait", "5m"}, f.environ(), strings.NewReader(""), &o, &e)
	}()
	for deadline := time.Now().Add(60 * time.Second); f.callIndex("D11") < 0 && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case code := <-done:
		if code != 1 || strings.Contains(e.String(), "did not answer") || f.callIndex("D15") >= 0 {
			t.Fatalf("%d %q", code, e.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("up did not return after cancel")
	}
}
