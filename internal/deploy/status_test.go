package deploy

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStatusRunning(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	mustUp(t, f, port)
	code, out, errs := cmdRun(f, "", "status")
	if code != 0 {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	for _, want := range []string{
		"deployment default (" + proj + ")", "url http://localhost:" + fmt.Sprint(port), "image test:1", "postgres sibling container",
		"root ", "intermediate until 20", "server running", "postgres running", "answering yes",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
}

func TestStatusWithHuman(t *testing.T) {
	f := newFake(t)
	mustUp(t, f, answering(t), "-human", "a@example.com", "-dex-port", "5599")
	_, out, _ := cmdRun(f, "", "status")
	for _, want := range []string{"human a@example.com (Dex http://localhost:5599/dex)", "dex running"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "dex-password") && strings.Contains(out, "$2") {
		t.Errorf("status shows the Dex hash:\n%s", out)
	}
}

func TestStatusDegraded(t *testing.T) {
	f := newFake(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })}
	go func() { _ = srv.Serve(ln) }()
	mustUp(t, f, ln.Addr().(*net.TCPAddr).Port)
	_ = srv.Close()
	fakeRun(t, f, "", "compose", "-p", proj, "down", "--remove-orphans")
	code, out, _ := cmdRun(f, "", "status")
	if code != 1 || !strings.Contains(out, "server missing") || !strings.Contains(out, "answering no") {
		t.Fatalf("%d %q", code, out)
	}
}

func TestStatusNone(t *testing.T) {
	f := newFake(t)
	code, _, errs := cmdRun(f, "", "status")
	if code != 1 || !strings.Contains(errs, `no deployment named "default"`) {
		t.Fatalf("%d %q", code, errs)
	}
}

func TestStatusRedactsDSN(t *testing.T) {
	f := newFake(t)
	mustUp(t, f, answering(t), "-postgres", "postgres://u:s3cretpw@db.example:5432/x")
	_, out, _ := cmdRun(f, "", "status")
	if !strings.Contains(out, "postgres external (db.example:5432/x)") {
		t.Errorf("no external line:\n%s", out)
	}
	for _, s := range []string{"s3cretpw", "u:s3cretpw"} {
		if strings.Contains(out, s) {
			t.Errorf("output holds %q:\n%s", s, out)
		}
	}
}

func TestLogs(t *testing.T) {
	f := newFake(t)
	mustUp(t, f, answering(t))
	n := len(f.calls())
	code, out, _ := cmdRun(f, "", "logs")
	if code != 0 || !strings.Contains(out, "fake log line") {
		t.Fatalf("%d %q", code, out)
	}
	if code, _, _ := cmdRun(f, "", "logs", "-follow", "-n", "5", "postgres"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var logs []string
	for _, c := range f.calls()[n:] {
		if callID(c) == "D15" {
			logs = append(logs, strings.Join(c[len(c)-4:], " "))
		}
	}
	if len(logs) != 2 || logs[0] != "logs --tail 100 server" || logs[1] != "--follow --tail 5 postgres" {
		t.Fatalf("D15 calls: %q", logs)
	}
	m := len(f.calls())
	if code, _, errs := cmdRun(f, "", "logs", "bogus"); code != 2 || !strings.Contains(errs, "unknown service") {
		t.Fatalf("%d %q", code, errs)
	}
	if code, _, _ := cmdRun(f, "", "logs", "-n", "-1"); code != 2 {
		t.Fatalf("negative -n: %d", code)
	}
	if len(f.calls()) != m {
		t.Fatal("docker was called for a refused input")
	}
}

func TestAdminPassesThrough(t *testing.T) {
	f := newFake(t)
	mustUp(t, f, answering(t))
	code, out, _ := cmdRun(f, "", "admin", "users", "list")
	calls := f.calls()
	last := calls[len(calls)-1]
	if code != 0 || strings.TrimSpace(out) != "users list" || strings.Join(last[len(last)-3:], " ") != "admin users list" {
		t.Fatalf("%d %q %v", code, out, last)
	}
	f.set("admin_exit", 3)
	if code, _, _ := cmdRun(f, "", "admin", "users", "list"); code != 3 {
		t.Fatalf("exit %d, want 3", code)
	}
	if code, _, _ := cmdRun(f, "PEM", "admin", "ca", "install", "/dev/stdin"); code != 3 {
		t.Fatalf("exit %d", code)
	}
	calls = f.calls()
	if got := string(f.stdin(len(calls) - 1)); got != "PEM" {
		t.Fatalf("recorded standard input %q", got)
	}
}

func TestAdminNotRunning(t *testing.T) {
	f := newFake(t)
	code, _, errs := cmdRun(f, "", "admin", "users", "list")
	if code != 1 || !strings.Contains(errs, "is not running") {
		t.Fatalf("no deployment: %d %q", code, errs)
	}
	mustUp(t, f, answering(t))
	fakeRun(t, f, "", "compose", "-p", proj, "down", "--remove-orphans")
	if code, _, errs := cmdRun(f, "", "admin", "users", "list"); code != 1 || !strings.Contains(errs, "is not running") {
		t.Fatalf("after down: %d %q", code, errs)
	}
	if code, _, _ := cmdRun(f, "", "admin"); code != 2 {
		t.Fatalf("no arguments: %d", code)
	}
}

func TestStatusNoneButDockerHoldsIt(t *testing.T) {
	f := newFake(t)
	mustUp(t, f, answering(t))
	if err := os.RemoveAll(stateDirOf(f, "default")); err != nil {
		t.Fatal(err)
	}
	code, _, errs := cmdRun(f, "", "status")
	if code != 1 || !strings.Contains(errs, "agentmesh-deploy down -purge -name default") {
		t.Fatalf("%d %q", code, errs)
	}
}

func TestStatusNoneNoDocker(t *testing.T) {
	f := newFake(t)
	env := append(f.environ(), "AGENTMESH_DOCKER="+filepath.Join(f.dir, "no-such-docker"))
	var o, e bytes.Buffer
	code := Main(context.Background(), []string{"status"}, env, strings.NewReader(""), &o, &e)
	if code != 1 || !strings.Contains(e.String(), "(run agentmesh-deploy up)") {
		t.Fatalf("%d %q", code, e.String())
	}
}

func TestLogsCancelledIsQuiet(t *testing.T) {
	// The fake's logs return at once, so the context is cancelled before the call.
	f := newFake(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var o, e bytes.Buffer
	code := Main(ctx, []string{"logs", "-follow"}, f.environ(), strings.NewReader(""), &o, &e)
	if code != 0 || e.Len() != 0 {
		t.Fatalf("%d %q", code, e.String())
	}
}
