package deploy

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/pki"
)

// The harness has its own tests (Definition of Done C).

func fakeRun(t *testing.T, f *fake, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	exit, err := newDocker(f.environ()).run(context.Background(), strings.NewReader(stdin), &out, &errb, args...)
	if err != nil {
		t.Fatal(err)
	}
	return exit, out.String(), errb.String()
}

const twoServiceCompose = `services:
  server:
    image: x
  postgres:
    image: y
volumes:
  trust:
  pgdata:
`

// fakeStateDir writes a compose file and server.env and returns the compose prefix.
func fakeStateDir(t *testing.T, compose string) state {
	t.Helper()
	dir := t.TempDir()
	s := state{Name: "x", Project: "agentmesh-deploy-x", Base: dir, Dir: dir}
	if err := os.WriteFile(s.path("compose.yml"), []byte(compose), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path("server.env"), []byte("AGENTMESH_SERVER_INSTALLATION_NAME=deploy-x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFakeRecordsCalls(t *testing.T) {
	f := newFake(t)
	fakeRun(t, f, "", "version", "--format", "{{.Server.Version}}")
	fakeRun(t, f, "piped", "compose", "version", "--short")
	calls := f.calls()
	if len(calls) != 2 || strings.Join(calls[0], " ") != "version --format {{.Server.Version}}" || strings.Join(calls[1], " ") != "compose version --short" {
		t.Fatalf("calls = %q", calls)
	}
	if got := string(f.stdin(1)); got != "piped" {
		t.Fatalf("stdin(1) = %q", got)
	}
}

func TestFakeFailControl(t *testing.T) {
	f := newFake(t)
	s := fakeStateDir(t, twoServiceCompose)
	f.set("fail", map[string]int{"up --no-start": 7})
	exit, _, errs := fakeRun(t, f, "", s.compose("up", "--no-start", "--remove-orphans")...)
	if exit != 7 || !strings.Contains(errs, "fake failure") {
		t.Fatalf("D5: %d %q", exit, errs)
	}
	if len(f.services()) != 0 {
		t.Fatal("a failed call changed state")
	}
	if exit, out, _ := fakeRun(t, f, "", "version", "--format", "{{.Server.Version}}"); exit != 0 || out != "29.0.0\n" {
		t.Fatalf("D1: %d %q", exit, out)
	}
}

func TestFakeUnexpectedCall(t *testing.T) {
	f := newFake(t)
	exit, _, errs := fakeRun(t, f, "", "frobnicate", "now")
	if exit != 64 || !strings.Contains(errs, "unexpected call: frobnicate now") {
		t.Fatalf("%d %q", exit, errs)
	}
	// A near miss of a real call is unexpected too.
	if exit, _, _ := fakeRun(t, f, "", "compose", "version"); exit != 64 {
		t.Fatalf("compose version: %d", exit)
	}
}

func TestFakeLifecycle(t *testing.T) {
	f := newFake(t)
	s := fakeStateDir(t, twoServiceCompose)
	d := newDocker(f.environ())
	ctx := context.Background()

	if exit, _, errs := fakeRun(t, f, "", s.compose("up", "--no-start", "--remove-orphans")...); exit != 0 {
		t.Fatalf("D5: %d %q", exit, errs)
	}
	got := f.services()
	if len(got) != 2 || got["server"] != "created" || got["postgres"] != "created" {
		t.Fatalf("after D5: %v", got)
	}
	if v := f.volumes(); len(v) != 2 || v[0] != "agentmesh-deploy-x_pgdata" || v[1] != "agentmesh-deploy-x_trust" {
		t.Fatalf("volumes after D5: %v", v)
	}
	svcs, err := s.services(ctx, d)
	if err != nil || len(svcs) != 2 {
		t.Fatalf("D3: %v %v", svcs, err)
	}
	if exit, _, _ := fakeRun(t, f, "", s.compose("up", "-d", "--remove-orphans")...); exit != 0 {
		t.Fatal("D11")
	}
	got = f.services()
	if got["server"] != "running" || got["postgres"] != "running" {
		t.Fatalf("after D11: %v", got)
	}
	id := f.load().Containers["server"].ID
	// A second D11 keeps the id; a changed image recreates the server only.
	fakeRun(t, f, "", s.compose("up", "-d", "--remove-orphans")...)
	if f.load().Containers["server"].ID != id {
		t.Fatal("a second D11 changed the id")
	}
	pg := f.load().Containers["postgres"].ID
	f.set("image_id", "sha256:2")
	fakeRun(t, f, "", s.compose("up", "-d", "--remove-orphans")...)
	if f.load().Containers["server"].ID == id || f.load().Containers["postgres"].ID != pg {
		t.Fatal("a new image must recreate the server and only the server")
	}
	cid := f.load().Containers["server"].ID
	if exit, out, _ := fakeRun(t, f, "", "inspect", "--format", "{{.Image}}", cid); exit != 0 || out != "sha256:2\n" {
		t.Fatalf("D13: %d %q", exit, out)
	}
	if exit, out, _ := fakeRun(t, f, "", "image", "inspect", "--format", "{{.Id}}", "ref"); exit != 0 || out != "sha256:2\n" {
		t.Fatalf("D14: %d %q", exit, out)
	}
	// D17 removes containers, keeps volumes.
	fakeRun(t, f, "", "compose", "-p", s.Project, "down", "--remove-orphans")
	if len(f.services()) != 0 || len(f.volumes()) != 2 {
		t.Fatalf("after D17: %v %v", f.services(), f.volumes())
	}
	// D4 lists them.
	if _, out, _ := fakeRun(t, f, "", "volume", "ls", "-q", "--filter", "label=com.docker.compose.project="+s.Project); !strings.Contains(out, "agentmesh-deploy-x_trust") {
		t.Fatalf("D4: %q", out)
	}
	// D18 removes both.
	fakeRun(t, f, "", s.compose("up", "--no-start", "--remove-orphans")...)
	fakeRun(t, f, "", "compose", "-p", s.Project, "down", "-v", "--remove-orphans")
	if len(f.services()) != 0 || len(f.volumes()) != 0 {
		t.Fatalf("after D18: %v %v", f.services(), f.volumes())
	}
}

func TestFakeOrphansAndAdmin(t *testing.T) {
	f := newFake(t)
	s := fakeStateDir(t, twoServiceCompose)
	fakeRun(t, f, "", s.compose("up", "--no-start", "--remove-orphans")...)
	// D6 needs a container; admin needs a running server.
	if exit, _, _ := fakeRun(t, f, "", s.compose("exec", "-T", "server", "/agentmesh-server", "admin", "users", "list")...); exit != 1 {
		t.Fatalf("admin on a stopped server: %d", exit)
	}
	fakeRun(t, f, "", s.compose("up", "-d", "--remove-orphans")...)
	exit, out, _ := fakeRun(t, f, "", s.compose("exec", "-T", "server", "/agentmesh-server", "admin", "users", "list")...)
	if exit != 0 || out != "users list\n" {
		t.Fatalf("D16: %d %q", exit, out)
	}
	f.set("admin_exit", 3)
	if exit, _, _ := fakeRun(t, f, "", s.compose("exec", "-T", "server", "/agentmesh-server", "admin", "users", "list")...); exit != 3 {
		t.Fatalf("admin_exit: %d", exit)
	}
	for i, want := range []string{"a@example.org created\n", "a@example.org already exists\n"} {
		_, out, _ := fakeRun(t, f, "", s.compose("exec", "-T", "server", "/agentmesh-server", "admin", "create-human", "a@example.org")...)
		if out != want {
			t.Fatalf("create-human %d: %q", i, out)
		}
	}
	for i, want := range []string{"added\n", "already present\n"} {
		_, out, _ := fakeRun(t, f, "", s.compose("exec", "-T", "server", "/agentmesh-server", "admin", "users", "add", "-identity", "a@example.org")...)
		if out != want {
			t.Fatalf("users add %d: %q", i, out)
		}
	}
	// A service dropped from the file is an orphan.
	if err := os.WriteFile(s.path("compose.yml"), []byte("services:\n  server:\n    image: x\nvolumes:\n  trust:\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeRun(t, f, "", s.compose("up", "--no-start", "--remove-orphans")...)
	if got := f.services(); len(got) != 1 || got["server"] == "" {
		t.Fatalf("orphan kept: %v", got)
	}
	if _, out, _ := fakeRun(t, f, "", s.compose("logs", "--tail", "5", "server")...); out != "fake log line\n" {
		t.Fatalf("D15: %q", out)
	}
}

func TestFakeCopyRecordsTar(t *testing.T) {
	f := newFake(t)
	s := fakeStateDir(t, twoServiceCompose)
	if exit, _, _ := fakeRun(t, f, "x", s.compose("cp", "-", "server:/trust")...); exit != 1 {
		t.Fatalf("cp with no container: %d", exit)
	}
	fakeRun(t, f, "", s.compose("up", "--no-start", "--remove-orphans")...)
	tarBytes := fakeTar(t, "root.pem", 0o444, "data")
	if exit, _, errs := fakeRun(t, f, string(tarBytes), s.compose("cp", "-", "server:/trust")...); exit != 0 {
		t.Fatalf("cp: %d %q", exit, errs)
	}
	e := f.tarEntries("server")
	if len(e) != 1 || e[0].Name != "root.pem" || e[0].Mode != 0o444 || len(e[0].SHA256) != 64 {
		t.Fatalf("entries: %+v", e)
	}
}

func TestFakeRequestAndInstall(t *testing.T) {
	f := newFake(t)
	s := fakeStateDir(t, twoServiceCompose)
	csrArgs := s.compose("run", "--rm", "--no-deps", "-T", "server", "admin", "ca", "csr")
	exit, out, errs := fakeRun(t, f, "", csrArgs...)
	if exit != 0 {
		t.Fatalf("D9: %d %q", exit, errs)
	}
	csr, err := pki.ParseRequestPEM([]byte(out))
	if err != nil || csr.Subject.CommonName != "deploy-x" {
		t.Fatalf("request: %v %v", csr, err)
	}
	// The same key answers again.
	_, out2, _ := fakeRun(t, f, "", csrArgs...)
	csr2, err := pki.ParseRequestPEM([]byte(out2))
	if err != nil || !csr2.PublicKey.(*ecdsa.PublicKey).Equal(csr.PublicKey) {
		t.Fatalf("second request: %v", err)
	}

	now := time.Now()
	rootKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	root, err := pki.NewRoot(rootKey, "root", now.Add(-time.Hour), now.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	inter, err := pki.IssueIntermediate(root, rootKey, csr, now.Add(-time.Minute), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	pemOf := func(der []byte) string {
		return "-----BEGIN CERTIFICATE-----\n" + wrap64(der) + "-----END CERTIFICATE-----\n"
	}
	installArgs := s.compose("run", "--rm", "--no-deps", "-T", "server", "admin", "ca", "install", "/dev/stdin")
	tp := pki.Thumbprint(inter.Raw)
	_, out, _ = fakeRun(t, f, pemOf(inter.Raw), installArgs...)
	if out != "installed "+tp+"\n" {
		t.Fatalf("first install: %q", out)
	}
	_, out, _ = fakeRun(t, f, pemOf(inter.Raw), installArgs...)
	if out != "unchanged "+tp+"\n" {
		t.Fatalf("second install: %q", out)
	}

	// A certificate for another key exits 2.
	otherKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, err := pki.NewRequest(otherKey, "deploy-x")
	if err != nil {
		t.Fatal(err)
	}
	otherCSR, err := pki.ParseRequest(der)
	if err != nil {
		t.Fatal(err)
	}
	other, err := pki.IssueIntermediate(root, rootKey, otherCSR, now.Add(-time.Minute), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if exit, _, _ := fakeRun(t, f, pemOf(other.Raw), installArgs...); exit != 2 {
		t.Fatalf("foreign key: %d", exit)
	}
	// D17 keeps the key and the installed certificate (the volume stays).
	fakeRun(t, f, "", "compose", "-p", s.Project, "down", "--remove-orphans")
	_, outKept, _ := fakeRun(t, f, "", csrArgs...)
	cskept, err := pki.ParseRequestPEM([]byte(outKept))
	if err != nil || !cskept.PublicKey.(*ecdsa.PublicKey).Equal(csr.PublicKey) {
		t.Fatalf("key lost by D17: %v", err)
	}
	if _, out, _ := fakeRun(t, f, pemOf(inter.Raw), installArgs...); out != "unchanged "+tp+"\n" {
		t.Fatalf("install after D17: %q", out)
	}
	// The key goes with the trust volume (D18): a new request has a new key.
	fakeRun(t, f, "", "compose", "-p", s.Project, "down", "-v", "--remove-orphans")
	_, out3, _ := fakeRun(t, f, "", csrArgs...)
	csr3, err := pki.ParseRequestPEM([]byte(out3))
	if err != nil || csr3.PublicKey.(*ecdsa.PublicKey).Equal(csr.PublicKey) {
		t.Fatalf("key survived D18: %v", err)
	}
}

func fakeTar(t *testing.T, name string, mode int64, body string) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func wrap64(der []byte) string {
	s := base64.StdEncoding.EncodeToString(der)
	var b strings.Builder
	for len(s) > 64 {
		b.WriteString(s[:64] + "\n")
		s = s[64:]
	}
	return b.String() + s + "\n"
}

func TestFakeExactTargets(t *testing.T) {
	f := newFake(t)
	s := fakeStateDir(t, "services:\n  server:\n  postgres:\n  dex:\nvolumes:\n  trust:\n")
	fakeRun(t, f, "", s.compose("up", "--no-start", "--remove-orphans")...)
	tarBytes := string(fakeTar(t, "config.yaml", 0o444, "x"))
	for _, bad := range []string{"server:/other", "server:/trust/", "server:", "dex:/trust", "postgres:/trust"} {
		exit, _, errs := fakeRun(t, f, tarBytes, s.compose("cp", "-", bad)...)
		if exit != 64 || !strings.Contains(errs, "unexpected call") {
			t.Errorf("%s: %d %q", bad, exit, errs)
		}
	}
	for _, good := range []string{"server:/trust", "dex:/etc/dex/deploy"} {
		if exit, _, errs := fakeRun(t, f, tarBytes, s.compose("cp", "-", good)...); exit != 0 {
			t.Errorf("%s: %d %q", good, exit, errs)
		}
	}
}

func TestFakeLogsForm(t *testing.T) {
	f := newFake(t)
	s := fakeStateDir(t, twoServiceCompose)
	for _, good := range [][]string{{"logs", "--tail", "5", "server"}, {"logs", "--follow", "--tail", "100", "postgres"}} {
		if exit, out, _ := fakeRun(t, f, "", s.compose(good...)...); exit != 0 || out != "fake log line\n" {
			t.Errorf("%q: %d %q", good, exit, out)
		}
	}
	for _, bad := range [][]string{{"logs", "server"}, {"logs", "--tail", "x", "server"}, {"logs", "--tail", "5", "dex"}, {"logs", "--tail", "5"}, {"logs", "--tail", "5", "server", "extra"}, {"logs", "-f", "--tail", "5", "server"}} {
		if exit, _, _ := fakeRun(t, f, "", s.compose(bad...)...); exit != 64 {
			t.Errorf("%q: %d", bad, exit)
		}
	}
}

func TestFakeInstallationNameForms(t *testing.T) {
	for name, env := range map[string]string{
		"quoted":   "AGENTMESH_SERVER_INSTALLATION_NAME='deploy-x'\n",
		"dquoted":  "AGENTMESH_SERVER_INSTALLATION_NAME=\"deploy-x\"\n",
		"crlf":     "OTHER=1\r\nAGENTMESH_SERVER_INSTALLATION_NAME=deploy-x\r\n",
		"crlf+qte": "AGENTMESH_SERVER_INSTALLATION_NAME='deploy-x'\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			s := fakeStateDir(t, twoServiceCompose)
			if err := os.WriteFile(s.path("server.env"), []byte(env), 0o600); err != nil {
				t.Fatal(err)
			}
			exit, out, errs := fakeRun(t, f, "", s.compose("run", "--rm", "--no-deps", "-T", "server", "admin", "ca", "csr")...)
			if exit != 0 {
				t.Fatalf("%d %q", exit, errs)
			}
			csr, err := pki.ParseRequestPEM([]byte(out))
			if err != nil || csr.Subject.CommonName != "deploy-x" {
				t.Fatalf("%v %v", csr, err)
			}
		})
	}
}

func TestFakeProjectsAreSeparate(t *testing.T) {
	f := newFake(t)
	a := fakeStateDir(t, twoServiceCompose)
	b := fakeStateDir(t, twoServiceCompose)
	a.Project, b.Project = "agentmesh-deploy-a", "agentmesh-deploy-b"
	d := newDocker(f.environ())
	ctx := context.Background()
	for _, s := range []state{a, b} {
		fakeRun(t, f, "", s.compose("up", "--no-start", "--remove-orphans")...)
		fakeRun(t, f, "", s.compose("up", "-d", "--remove-orphans")...)
	}
	idB := f.project(b.Project).load().Containers["server"].ID
	if idA := f.project(a.Project).load().Containers["server"].ID; idA == idB {
		t.Fatal("two projects share a container id")
	}
	fakeRun(t, f, "", "compose", "-p", a.Project, "down", "-v", "--remove-orphans")
	if got, err := a.services(ctx, d); err != nil || len(got) != 0 {
		t.Fatalf("a after down: %v %v", got, err)
	}
	got, err := b.services(ctx, d)
	if err != nil || len(got) != 2 {
		t.Fatalf("b after a's down: %v %v", got, err)
	}
	if v := f.project(b.Project).volumes(); len(v) != 2 {
		t.Fatalf("b's volumes: %v", v)
	}
	if v := f.project(a.Project).volumes(); len(v) != 0 {
		t.Fatalf("a's volumes: %v", v)
	}
	// D4 filters by project.
	if _, out, _ := fakeRun(t, f, "", "volume", "ls", "-q", "--filter", "label=com.docker.compose.project="+b.Project); strings.Contains(out, "-a_") || !strings.Contains(out, "-b_trust") {
		t.Fatalf("D4: %q", out)
	}
	// D13 finds a container of any project by id.
	if exit, out, _ := fakeRun(t, f, "", "inspect", "--format", "{{.Image}}", idB); exit != 0 || out != "sha256:1\n" {
		t.Fatalf("D13: %d %q", exit, out)
	}
}

func TestFakePostgresRequiresService(t *testing.T) {
	f := newFake(t)
	s := fakeStateDir(t, "services:\n  server:\n    image: x\n")
	exit, _, errs := fakeRun(t, f, "", s.compose("up", "-d", "--wait", "postgres")...)
	if exit != 1 || !strings.Contains(errs, "no such service: postgres") {
		t.Fatalf("%d %q", exit, errs)
	}
}

func TestFakeCreatedContainerHasImage(t *testing.T) {
	f := newFake(t)
	s := fakeStateDir(t, twoServiceCompose)
	f.set("image_id", "sha256:7")
	fakeRun(t, f, "", s.compose("up", "--no-start", "--remove-orphans")...)
	id := f.load().Containers["server"].ID
	if exit, out, _ := fakeRun(t, f, "", "inspect", "--format", "{{.Image}}", id); exit != 0 || out != "sha256:7\n" {
		t.Fatalf("D13 on a created container: %d %q", exit, out)
	}
	// D11 starting it keeps the id and the image; the image id of a running
	// server is the control value when it started.
	fakeRun(t, f, "", s.compose("up", "-d", "--remove-orphans")...)
	if c := f.load().Containers["server"]; c.ID != id || c.Image != "sha256:7" {
		t.Fatalf("%+v", c)
	}
}

// A volume written as "  name: {}" (the form render makes) is recorded.
func TestFakeRecordsBraceVolumes(t *testing.T) {
	f := newFake(t)
	s := fakeStateDir(t, "services:\n  server:\n    image: x\nvolumes:\n  trust: {}\n  dexdata: {}\n")
	if exit, _, errs := fakeRun(t, f, "", s.compose("up", "--no-start", "--remove-orphans")...); exit != 0 {
		t.Fatalf("D5: %d %q", exit, errs)
	}
	if v := f.volumes(); len(v) != 2 || v[0] != "agentmesh-deploy-x_dexdata" || v[1] != "agentmesh-deploy-x_trust" {
		t.Fatalf("volumes: %v", v)
	}
}
