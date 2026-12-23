package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/handlers/chat"
	"github.com/ericfitz/agentmesh/internal/handlers/delivery"
	"github.com/ericfitz/agentmesh/internal/handlers/identity"
	"github.com/ericfitz/agentmesh/internal/store/pg"
	"github.com/ericfitz/agentmesh/internal/wire"
)

var errTest = errors.New("the step failed for the test")

// freeAddr returns a loopback address nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func accepts(t *testing.T, addr string) bool {
	t.Helper()
	d := net.Dialer{Timeout: 200 * time.Millisecond}
	c, err := d.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func testApp(t *testing.T, steps []wire.StartStep, stop func(context.Context)) wire.App {
	t.Helper()
	impl, err := handlers.Implemented()
	if err != nil {
		t.Fatal(err)
	}
	return wire.App{
		Server:      handlers.New(identity.Handlers{}, chat.Handlers{}, delivery.Handlers{}),
		Implemented: impl,
		Unsupported: handlers.Unsupported(),
		Auth:        fakeAuth{},
		Steps:       steps,
		Stop:        stop,
	}
}

// Steps run in the frozen order, before the listener accepts; a failing step
// stops the start with its name in the error, and the listener never opens.
func TestServe_StartSteps(t *testing.T) {
	var mu sync.Mutex
	var ran []string
	var opened []string // steps that found the listener already accepting
	addr := freeAddr(t)
	mk := func(name string, err error) wire.StartStep {
		return wire.StartStep{Name: name, Run: func(context.Context) error {
			mu.Lock()
			defer mu.Unlock()
			ran = append(ran, name)
			if accepts(t, addr) {
				opened = append(opened, name)
			}
			return err
		}}
	}
	cfg := config.Config{Listen: addr, DBMaxOpenConns: 2, MaxRequestBytes: 1 << 20}
	log := slog.New(slog.DiscardHandler)

	t.Run("in order before the listener", func(t *testing.T) {
		ran, opened = nil, nil
		steps := []wire.StartStep{
			mk(wire.StepSharedSettings, nil), mk(wire.StepBootstrap, nil), mk(wire.StepGeneral, nil),
			mk(wire.StepInboxBackfill, nil), mk(wire.StepAdminWarning, nil),
		}
		var stopped sync.WaitGroup
		stopped.Add(1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		code := make(chan int, 1)
		var stderr bytes.Buffer
		go func() {
			code <- serveApp(ctx, cfg, log, testApp(t, steps, func(context.Context) { stopped.Done() }), pg.Dialect{}.Classify, &stderr)
		}()
		deadline := time.Now().Add(5 * time.Second)
		for !accepts(t, addr) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if !accepts(t, addr) {
			t.Fatalf("the listener never opened: %s", stderr.String())
		}
		cancel()
		if c := <-code; c != 0 {
			t.Errorf("exit %d: %s", c, stderr.String())
		}
		stopped.Wait() // Stop ran when the drain began
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(ran, wire.StepNames()) {
			t.Errorf("ran %v, want %v", ran, wire.StepNames())
		}
		if len(opened) != 0 {
			t.Errorf("steps %v ran with the listener already open", opened)
		}
	})

	t.Run("a failing step stops the start", func(t *testing.T) {
		ran, opened = nil, nil
		steps := []wire.StartStep{mk(wire.StepSharedSettings, nil), mk(wire.StepBootstrap, errTest), mk(wire.StepGeneral, nil)}
		var stderr bytes.Buffer
		stopCalled := false
		code := serveApp(t.Context(), cfg, log, testApp(t, steps, func(context.Context) { stopCalled = true }), pg.Dialect{}.Classify, &stderr)
		if code != 1 || !strings.Contains(stderr.String(), "bootstrap") {
			t.Errorf("exit %d, %q; want 1 naming bootstrap", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), errTest.Error()) {
			t.Errorf("stderr %q lacks the cause", stderr.String())
		}
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(ran, []string{"shared settings", "bootstrap"}) {
			t.Errorf("ran %v; the step after the failure must not run", ran)
		}
		if accepts(t, addr) {
			t.Error("the listener opened after a failed step")
		}
		if stopCalled {
			t.Error("Stop ran for a start that never served")
		}
	})

	t.Run("a bad list stops the start", func(t *testing.T) {
		var stderr bytes.Buffer
		bad := []wire.StartStep{{Name: wire.StepBootstrap, Run: func(context.Context) error { return nil }}, {Name: wire.StepSharedSettings, Run: func(context.Context) error { return nil }}}
		if code := serveApp(t.Context(), cfg, log, testApp(t, bad, nil), pg.Dialect{}.Classify, &stderr); code != 1 || accepts(t, addr) {
			t.Errorf("exit %d, listener accepting %v: %s", code, accepts(t, addr), stderr.String())
		}
	})
}
