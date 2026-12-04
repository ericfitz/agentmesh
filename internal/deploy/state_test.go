package deploy

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestValidName(t *testing.T) {
	for _, ok := range []string{"default", "a", "e2e-123", strings.Repeat("a", 32), "0", "a-"} {
		if err := validName(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "A", "-a", "a_b", "a.b", strings.Repeat("a", 33), "a/b", "a b", "é", "a\n"} {
		if err := validName(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestOpenState(t *testing.T) {
	d := t.TempDir()
	s, err := openState([]string{"AGENTMESH_CONFIG_DIR=" + d}, "x")
	if err != nil {
		t.Fatal(err)
	}
	if s.Base != filepath.Join(d, "deploy") || s.Dir != filepath.Join(d, "deploy", "x") || s.Project != "agentmesh-deploy-x" || s.Name != "x" {
		t.Fatalf("%+v", s)
	}
	if ents, _ := os.ReadDir(d); len(ents) != 0 {
		t.Fatalf("openState created %v", ents)
	}
	if _, err := openState([]string{"AGENTMESH_CONFIG_DIR=" + d}, "A"); err == nil {
		t.Fatal("a bad name was accepted")
	}
}

func TestComposePrefix(t *testing.T) {
	s := state{Name: "x", Project: "agentmesh-deploy-x", Base: "/b", Dir: "/b/x"}
	want := []string{"compose", "-p", "agentmesh-deploy-x", "-f", filepath.Join("/b/x", "compose.yml"), "--project-directory", "/b/x", "ps"}
	if got := s.compose("ps"); !reflect.DeepEqual(got, want) {
		t.Fatalf("%q", got)
	}
}

// lockedBuffer is a bytes.Buffer safe for the goroutine that writes the notice.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func lockState(t *testing.T) state {
	t.Helper()
	s, err := openState([]string{"AGENTMESH_CONFIG_DIR=" + t.TempDir()}, "x")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAcquireSerializes(t *testing.T) {
	s := lockState(t)
	relA, err := acquire(context.Background(), s, &lockedBuffer{})
	if err != nil {
		t.Fatal(err)
	}
	notice := &lockedBuffer{}
	got := make(chan error, 1)
	var relB func()
	go func() {
		var err error
		relB, err = acquire(context.Background(), s, notice)
		got <- err
	}()
	select {
	case <-got:
		t.Fatal("b returned while a held the lock")
	case <-time.After(900 * time.Millisecond):
	}
	if !strings.Contains(notice.String(), `waiting for another agentmesh-deploy command on deployment "x"`) {
		t.Fatalf("notice = %q", notice.String())
	}
	relA()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("b did not get the lock after a released it")
	}
	relB()
	// The lock file is never deleted; a later run takes it at once.
	if _, err := os.Stat(filepath.Join(s.Base, "x.lock")); err != nil {
		t.Fatal(err)
	}
	rel, err := acquire(context.Background(), s, &lockedBuffer{})
	if err != nil {
		t.Fatal(err)
	}
	rel()
}

func TestAcquireCancelled(t *testing.T) {
	s := lockState(t)
	relA, err := acquire(context.Background(), s, &lockedBuffer{})
	if err != nil {
		t.Fatal(err)
	}
	defer relA()
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := acquire(ctx, s, &lockedBuffer{}); err == nil {
		t.Fatal("acquire succeeded while the lock was held")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("acquire took %v after cancel", time.Since(start))
	}
}

func TestServicesParsesBothShapes(t *testing.T) {
	f := newFake(t)
	s := fakeStateDir(t, twoServiceCompose)
	d := newDocker(f.environ())
	ctx := context.Background()
	if got, err := s.services(ctx, d); err != nil || len(got) != 0 {
		t.Fatalf("empty: %v %v", got, err)
	}
	fakeRun(t, f, "", s.compose("up", "--no-start", "--remove-orphans")...)
	lines, err := s.services(ctx, d)
	if err != nil || len(lines) != 2 {
		t.Fatalf("lines: %v %v", lines, err)
	}
	f.set("ps_array", true)
	array, err := s.services(ctx, d)
	if err != nil || !reflect.DeepEqual(lines, array) {
		t.Fatalf("array: %v %v", array, err)
	}
	if lines[0].Service != "postgres" || lines[0].State != "created" || lines[0].ID == "" {
		t.Fatalf("fields: %+v", lines[0])
	}
	f.set("fail", map[string]int{"ps -a": 1})
	if _, err := s.services(ctx, d); err == nil {
		t.Fatal("a failed D3 must be an error")
	}
}

func TestWriteSecretReplacesAndReadsBack(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s")
	for _, v := range []string{"one", "two"} {
		if err := writeSecret(p, []byte(v)); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(p); err != nil || string(b) != v {
			t.Fatalf("%q %v", b, err)
		}
	}
	if err := writeSecret(filepath.Join(t.TempDir(), "no", "dir"), nil); err == nil {
		t.Fatal("writing into a missing directory must fail")
	}
}

func TestAcquireDifferentNamesDoNotBlock(t *testing.T) {
	env := []string{"AGENTMESH_CONFIG_DIR=" + t.TempDir()}
	a, err := openState(env, "a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := openState(env, "b")
	if err != nil {
		t.Fatal(err)
	}
	relA, err := acquire(context.Background(), a, &lockedBuffer{})
	if err != nil {
		t.Fatal(err)
	}
	defer relA()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	notice := &lockedBuffer{}
	relB, err := acquire(ctx, b, notice)
	if err != nil {
		t.Fatal(err)
	}
	relB()
	if notice.String() != "" {
		t.Fatalf("b waited: %q", notice.String())
	}
}

// A lock file left by a run that died (the file exists, nobody holds it) is
// taken at once and without a notice.
func TestAcquireFromLeftoverLockFile(t *testing.T) {
	s := lockState(t)
	if err := os.MkdirAll(s.Base, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Base, s.Name+".lock"), []byte("left over by a killed run"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	notice := &lockedBuffer{}
	rel, err := acquire(ctx, s, notice)
	if err != nil {
		t.Fatal(err)
	}
	rel()
	if notice.String() != "" {
		t.Fatalf("notice = %q", notice.String())
	}
}
