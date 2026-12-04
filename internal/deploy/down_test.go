package deploy

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// cmdRun runs one command of Main with the given standard input.
func cmdRun(f *fake, stdin string, args ...string) (int, string, string) {
	var o, e bytes.Buffer
	code := Main(context.Background(), args, f.environ(), strings.NewReader(stdin), &o, &e)
	return code, o.String(), e.String()
}

const proj = "agentmesh-deploy-default"

func TestDownKeepsVolumesAndState(t *testing.T) {
	f := newFake(t)
	mustUp(t, f, answering(t))
	n := len(f.calls())
	code, out, errs := cmdRun(f, "", "down")
	if code != 0 || !strings.Contains(out, "is down; its volumes and trust material are kept") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	got := ids(f.calls()[n:])
	if !strings.Contains(got, "D17") || strings.Contains(got, "D18") {
		t.Fatalf("calls %s", got)
	}
	if len(f.services()) != 0 {
		t.Fatalf("containers: %v", f.services())
	}
	vols := strings.Join(f.volumes(), " ")
	if !strings.Contains(vols, proj+"_trust") || !strings.Contains(vols, proj+"_pgdata") {
		t.Fatalf("volumes: %s", vols)
	}
	dir := stateDirOf(f, "default")
	for _, p := range []string{"deployment.json", "root"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}

func TestDownNothing(t *testing.T) {
	f := newFake(t)
	code, out, _ := cmdRun(f, "", "down")
	if code != 0 || !strings.Contains(out, `no deployment named "default"`) {
		t.Fatalf("%d %q", code, out)
	}
}

func TestDownRefusesArguments(t *testing.T) {
	f := newFake(t)
	for _, a := range [][]string{{"down", "extra"}, {"down", "-bogus"}, {"down", "-name", "Bad_Name"}, {"status", "x"}, {"logs", "a", "b"}} {
		if code, _, _ := cmdRun(f, "", a...); code != 2 {
			t.Errorf("%v: exit %d", a, code)
		}
	}
	if n := len(f.calls()); n != 0 {
		t.Errorf("docker was called %d times", n)
	}
}

func TestPurgeNeedsExactYes(t *testing.T) {
	for _, in := range []string{"", "y\n", "YES\n", "yes please\n", " yes\n"} {
		f := newFake(t)
		mustUp(t, f, answering(t))
		n := len(f.calls())
		code, _, errs := cmdRun(f, in, "down", "-purge")
		if code != 1 || !strings.Contains(errs, "purge cancelled") {
			t.Fatalf("%q: %d %q", in, code, errs)
		}
		if strings.Contains(ids(f.calls()[n:]), "D18") {
			t.Errorf("%q: D18 called", in)
		}
		if _, err := os.Stat(filepath.Join(stateDirOf(f, "default"), "deployment.json")); err != nil {
			t.Errorf("%q: state gone: %v", in, err)
		}
	}
	for _, in := range []string{"yes\n", "yes\r\n"} {
		f := newFake(t)
		mustUp(t, f, answering(t))
		code, out, errs := cmdRun(f, in, "down", "-purge")
		if code != 0 || !strings.Contains(out, "deployment default purged") {
			t.Fatalf("%q: %d %q %q", in, code, out, errs)
		}
		if f.callIndex("D18") < 0 {
			t.Errorf("%q: D18 not called", in)
		}
		if _, err := os.Stat(stateDirOf(f, "default")); !os.IsNotExist(err) {
			t.Errorf("%q: state directory remains: %v", in, err)
		}
		if _, err := os.Stat(filepath.Join(f.dir, "deploy", "default.lock")); err != nil {
			t.Errorf("%q: lock file: %v", in, err)
		}
		if v := f.volumes(); len(v) != 0 {
			t.Errorf("%q: volumes %v", in, v)
		}
	}
}

func TestPurgeReadsAtMost4096Bytes(t *testing.T) {
	f := newFake(t)
	mustUp(t, f, answering(t))
	// 5000 bytes with the newline after the limit: no line, so no "yes".
	code, _, errs := cmdRun(f, "yes"+strings.Repeat(" ", 5000)+"\nyes\n", "down", "-purge")
	if code != 1 || !strings.Contains(errs, "purge cancelled") {
		t.Fatalf("%d %q", code, errs)
	}
}

func TestPurgeListsWhatGoes(t *testing.T) {
	f := newFake(t)
	mustUp(t, f, answering(t))
	_, out, _ := cmdRun(f, "no\n", "down", "-purge")
	for _, want := range []string{proj + "_trust", proj + "_pgdata", stateDirOf(f, "default"), "the root key", "Type yes to continue: "} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "external database") {
		t.Errorf("sibling deployment mentions an external database:\n%s", out)
	}
}

func TestPurgeNothingAsksNothing(t *testing.T) {
	f := newFake(t)
	code, out, _ := cmdRun(f, "", "down", "-purge")
	if code != 0 || strings.Contains(out, "Type yes") || !strings.Contains(out, "nothing to remove") {
		t.Fatalf("%d %q", code, out)
	}
}

func TestPurgeExternalDatabase(t *testing.T) {
	f := newFake(t)
	mustUp(t, f, answering(t), "-postgres", "postgres://u:s3cretpw@db.example:5432/x")
	code, out, errs := cmdRun(f, "yes\n", "down", "-purge")
	if code != 0 || !strings.Contains(out, "the external database is not touched") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	for _, s := range []string{"s3cretpw", "u:s3", "db.example"} {
		if strings.Contains(out+errs, s) {
			t.Errorf("output holds %q", s)
		}
	}
}

func TestPurgeAfterLostState(t *testing.T) {
	f := newFake(t)
	mustUp(t, f, answering(t))
	if err := os.RemoveAll(stateDirOf(f, "default")); err != nil {
		t.Fatal(err)
	}
	code, out, errs := cmdRun(f, "yes\n", "down", "-purge")
	if code != 0 || !strings.Contains(out, proj+"_pgdata") || strings.Contains(out, "state directory") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if v := f.volumes(); len(v) != 0 {
		t.Fatalf("volumes %v", v)
	}
	// The purge left nothing the next up would refuse as foreign.
	mustUp(t, f, answering(t))
}

func TestPurgeThenUpMakesANewRoot(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	mustUp(t, f, port)
	cfg := filepath.Join(f.dir, "config.json")
	before := readFile(t, cfg)
	first := strings.Fields(string(readFile(t, filepath.Join(stateDirOf(f, "default"), "root", "root.pem"))))
	code, out, errs := cmdRun(f, "yes\n", "down", "-purge")
	if code != 0 || !strings.Contains(out, "profile default in "+cfg+" still points at it") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	code, upOut, upErr := upRun(f, port)
	if code != 0 {
		t.Fatalf("up: %d %q %q", code, upOut, upErr)
	}
	second := strings.Fields(string(readFile(t, filepath.Join(stateDirOf(f, "default"), "root", "root.pem"))))
	if strings.Join(first, "") == strings.Join(second, "") {
		t.Fatal("the root did not change")
	}
	if !strings.Contains(upErr, "pins root") {
		t.Errorf("no root-mismatch notice: %q", upErr)
	}
	if after := readFile(t, cfg); !bytes.Equal(before, after) {
		t.Errorf("config.json changed:\n%s\n%s", before, after)
	}
}

func TestDownTwice(t *testing.T) {
	f := newFake(t)
	mustUp(t, f, answering(t))
	for i := 0; i < 2; i++ {
		n := len(f.calls())
		code, out, errs := cmdRun(f, "", "down")
		if code != 0 || !strings.Contains(out, "is down") {
			t.Fatalf("run %d: %d %q %q", i, code, out, errs)
		}
		if got := ids(f.calls()[n:]); !strings.Contains(got, "D17") || strings.Contains(got, "D18") {
			t.Fatalf("run %d: calls %s", i, got)
		}
	}
	if len(f.volumes()) == 0 {
		t.Error("volumes lost")
	}
	if _, err := os.Stat(filepath.Join(stateDirOf(f, "default"), "deployment.json")); err != nil {
		t.Error(err)
	}
}

func TestPurgeAfterD18ByHand(t *testing.T) {
	f := newFake(t)
	port := answering(t)
	mustUp(t, f, port)
	fakeRun(t, f, "", "compose", "-p", proj, "down", "-v", "--remove-orphans")
	code, out, errs := cmdRun(f, "yes\n", "down", "-purge")
	if code != 0 || !strings.Contains(out, "purged") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if _, err := os.Stat(stateDirOf(f, "default")); !os.IsNotExist(err) {
		t.Fatalf("state remains: %v", err)
	}
	mustUp(t, f, port)
}

func TestPurgeTwice(t *testing.T) {
	f := newFake(t)
	mustUp(t, f, answering(t))
	if code, _, _ := cmdRun(f, "yes\n", "down", "-purge"); code != 0 {
		t.Fatal(code)
	}
	code, out, _ := cmdRun(f, "", "down", "-purge")
	if code != 0 || strings.Contains(out, "Type yes") || !strings.Contains(out, "nothing to remove") {
		t.Fatalf("%d %q", code, out)
	}
}

func TestPurgeCancelledAtPrompt(t *testing.T) {
	f := newFake(t)
	mustUp(t, f, answering(t))
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	var o, e syncBuf
	go func() { done <- Main(ctx, []string{"down", "-purge"}, f.environ(), pr, &o, &e) }()
	for !strings.Contains(o.String(), "Type yes") { // o is written only by the command; poll until the prompt
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case code := <-done:
		if code != 1 || !strings.Contains(e.String(), "purge cancelled; nothing was removed") {
			t.Fatalf("%d %q", code, e.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the purge did not end on cancel")
	}
	if _, err := os.Stat(stateDirOf(f, "default")); err != nil {
		t.Error(err)
	}
}

// syncBuf is a buffer a test may read while a command writes it.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
