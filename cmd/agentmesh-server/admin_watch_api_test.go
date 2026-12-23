//go:build apitest

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

type hostWatchAnswer struct {
	status int
	raw    []byte
	err    error
	at     time.Time
}

func (a hostWatchAnswer) check(t *testing.T, start, returned time.Time) {
	t.Helper()
	// A committed change may wake the serving replica while the CLI is
	// still writing its result or closing its pool. Use a generous hang
	// bound rather than a latency target (ADR 0007 Decision 2).
	if a.at.Before(start) || a.at.Sub(returned) > 30*time.Second {
		t.Fatalf("watch ended %v from CLI start, %v from return", a.at.Sub(start), a.at.Sub(returned))
	}
	if a.err != nil {
		t.Fatal("held watch transport failure")
	}
	apitest.CheckReplaced(t, a.status, a.raw)
}

// The host command has its own pool. Only the serving replica's poller
// can tell an already registered watch about the retirement.
func TestAdmin_WhileServing_HeldWatch(t *testing.T) {
	in := apitest.StartReal(t)
	cfg := writeStoreConfig(t, in.Env.Config, nil)
	agent := fixture.NewAgent(t, in.Env)
	path := "/v1/sessions/" + fixture.OpenSession(t, in.Env, agent) + "/watch?timeout=30"
	held, release := hook.Pause(t, "delivery.watch.held")
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	done := make(chan hostWatchAnswer, 1)
	var wg sync.WaitGroup
	defer func() { release(); cancel(); wg.Wait() }()
	wg.Go(func() {
		status, raw, err := in.TryDo(ctx, "GET", path, &agent, nil)
		done <- hostWatchAnswer{status, raw, err, time.Now()}
	})
	select {
	case <-held:
	case a := <-done:
		t.Fatalf("watch HTTP %d before registration", a.status)
	case <-ctx.Done():
		t.Fatal("watch registration timed out")
	}
	release()
	if in.WatchIdle() {
		t.Fatal("watch not registered")
	}
	select {
	case a := <-done:
		t.Fatalf("watch HTTP %d before retire", a.status)
	default:
	}
	start := time.Now()
	exit, _, _ := runAdminSplit(t, "admin", "identity", "retire", "--config", cfg, "--name", agent.Name)
	returned := time.Now()
	if exit != exitOK {
		t.Fatalf("host identity retire exit %d", exit)
	}
	fixture.AssertRetiredClean(t, in.Env.DB, agent.ID, agent.Name)
	fixture.AssertDeliveryRetired(t, in.Env.DB, agent.ID, 1)

	a := <-done
	a.check(t, start, returned)
	t.Logf("watch ended %v from CLI start, %v from return", a.at.Sub(start), a.at.Sub(returned))

	const rid = "da000099-0000-4000-8000-000000009415"
	status, raw := in.Do(t, "GET", path, &agent, nil, "X-Request-Id", rid)
	ref, body := in.Do(t, "GET", path, &fixture.Agent{Token: "invalid"}, nil, "X-Request-Id", rid)
	var p api.Problem
	if status != 401 || ref != 401 || !bytes.Equal(raw, body) || json.Unmarshal(raw, &p) != nil || p.Code != "unauthenticated" || p.RequestId != rid || p.Retryable {
		t.Fatalf("watch retry HTTP %d, reference %d, want identical 401 unauthenticated", status, ref)
	}
	if !in.WatchIdle() {
		t.Fatal("host retirement left a watch registered")
	}
}
