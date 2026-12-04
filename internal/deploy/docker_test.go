package deploy

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestDockerMissingBinary(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-docker")
	err := newDocker([]string{"AGENTMESH_DOCKER=" + missing}).preflight(context.Background())
	// The message quotes the path with %q, which doubles a Windows path's backslashes.
	if err == nil || !strings.Contains(err.Error(), "cannot run") || !strings.Contains(err.Error(), "AGENTMESH_DOCKER") || !strings.Contains(err.Error(), strconv.Quote(missing)) {
		t.Fatalf("err = %v", err)
	}
	_, err = newDocker([]string{"AGENTMESH_DOCKER=" + missing}).output(context.Background(), nil, "ps")
	if err == nil || !strings.Contains(err.Error(), "cannot run") {
		t.Fatalf("output err = %v", err)
	}
}

func TestDockerDefaultBinary(t *testing.T) {
	if got := newDocker(nil).bin; got != "docker" {
		t.Fatalf("bin = %q", got)
	}
}

func TestPreflightOK(t *testing.T) {
	f := newFake(t)
	if err := newDocker(f.environ()).preflight(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := f.calls()
	if len(calls) != 2 || calls[0][0] != "version" || calls[1][1] != "version" {
		t.Fatalf("calls = %q", calls)
	}
}

func TestPreflightDaemonDown(t *testing.T) {
	f := newFake(t)
	f.set("fail", map[string]int{"version --format": 1})
	err := newDocker(f.environ()).preflight(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Docker is not running or not reachable") || !strings.Contains(err.Error(), "fake failure") {
		t.Fatalf("err = %v", err)
	}
	if len(f.calls()) != 1 {
		t.Fatalf("compose version ran after a dead daemon: %q", f.calls())
	}
}

func TestPreflightNoCompose(t *testing.T) {
	f := newFake(t)
	f.set("fail", map[string]int{"compose version": 1})
	err := newDocker(f.environ()).preflight(context.Background())
	if err == nil || !strings.Contains(err.Error(), "the docker compose plugin is not available") {
		t.Fatalf("err = %v", err)
	}
}

func TestOutputFailureHoldsFirstStderrLine(t *testing.T) {
	f := newFake(t)
	f.set("fail", map[string]int{"ps": 3})
	_, err := newDocker(f.environ()).output(context.Background(), nil, "ps")
	if err == nil || !strings.Contains(err.Error(), "exit 3") || !strings.Contains(err.Error(), "fake failure") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunCancelled(t *testing.T) {
	f := newFake(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := newDocker(f.environ()).preflight(ctx); err == nil {
		t.Fatal("a cancelled context must fail")
	}
}
