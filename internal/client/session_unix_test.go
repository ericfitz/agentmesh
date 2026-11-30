//go:build !windows

package client

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/sessionstate"
)

func TestStateWriteFailureDeliversNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	s := newSessEnv(t, 0)
	s.receive(t, "t0") // creates sessions/.state.lock, so the failure is the replace
	dir := sessionstate.Dir(s.dataDir)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o700) }()
	s.inner.recv = bus.ReceiveResult{Messages: []bus.Message{s.human(t, 1, s.nowMs), agentMsg(2, nil)}, Batch: "t1"}
	r, err := s.l.Receive(context.Background(), bus.ReceiveInput{Session: "s1"})
	var be *bus.Error
	if err == nil || !errors.As(err, &be) || be.Code != bus.CodeUnavailable {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), filepath.Join(dir, "s1.json")) {
		t.Fatalf("the error does not name the file: %v", err)
	}
	if len(r.Messages) != 0 || len(r.Dropped) != 0 {
		t.Fatalf("%+v", r)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	wantSeqs(t, "retry", s.receive(t, "t1", s.human(t, 1, s.nowMs), agentMsg(2, nil)).Messages, 1, 2)
}
