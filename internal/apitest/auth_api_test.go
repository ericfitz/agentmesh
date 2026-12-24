//go:build apitest

package apitest

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/httpserver"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

const (
	pathWhoami   = "/v1/whoami"
	pathChannels = "/v1/channels"
)

func seed(t *testing.T, in *Instance, lifetime time.Duration) (id int64, name, tok string) {
	t.Helper()
	name = in.Env.Unique("api")
	id = storetest.SeedIdentity(t, in.Env, name, access.Agent, false)
	return id, name, storetest.SeedToken(t, in.Env, id, lifetime)
}

func problemOf(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not JSON: %s", Redact(b))
	}
	return m
}

func TestRule_identity_23(t *testing.T) {
	a, b := StartPair(t)
	_, name, tok := seed(t, a, time.Hour)
	status, body := a.Get(t, pathWhoami, tok)
	if status != 200 || problemOf(t, body)["name"] != name {
		t.Fatalf("whoami: %d %s", status, Redact(body))
	}

	_, _, short := seed(t, a, time.Second)
	time.Sleep(1500 * time.Millisecond)
	if status, _ := a.Get(t, pathWhoami, short); status != 401 {
		t.Errorf("expired token: %d", status)
	}

	if status, _ := b.Get(t, pathWhoami, tok); status != 200 {
		t.Fatalf("instance B before the delete: %d", status)
	}
	s := tokens.NewStore(a.Store)
	if err := a.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		ok, err := s.Delete(t.Context(), tx, credential.Hash(tok))
		if err == nil && !ok {
			err = fmt.Errorf("no row deleted")
		}
		return err
	}); err != nil {
		t.Fatal(a.Store.Describe("delete", err))
	}
	if status, _ := b.Get(t, pathWhoami, tok); status != 401 {
		t.Errorf("instance B after the delete through A: %d", status)
	}

	rid, _, rtok := seed(t, a, time.Hour)
	d := a.Store.Dialect()
	if err := a.Store.InTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+d.Placeholder(1), rid) //nolint:gosec // dialect text only; the id is bound
		return err
	}); err != nil {
		t.Fatal(a.Store.Describe("retire", err))
	}
	if status, _ := a.Get(t, pathWhoami, rtok); status != 401 {
		t.Errorf("retired identity: %d", status)
	}
}

func TestRule_api_30(t *testing.T) {
	t.Run("shared_by_tokens", func(t *testing.T) {
		in := Start(t, func(d *httpserver.Deps) { d.Limits.RequestsPerMinute = 3 })
		id, _, first := seed(t, in, time.Hour)
		second := storetest.SeedToken(t, in.Env, id, time.Hour)
		for i, tok := range []string{first, second, first} {
			if status, _ := in.Get(t, pathChannels, tok); status != 200 {
				t.Fatalf("request %d: %d", i+1, status)
			}
		}
		status, body := in.Get(t, pathChannels, second)
		if status != 429 || problemOf(t, body)["code"] != "rate_limited" {
			t.Errorf("4th through the second token: %d %s", status, Redact(body))
		}
	})
}

func TestRule_api_34(t *testing.T) {
	t.Run("pool", func(t *testing.T) {
		in := Start(t)
		if open := in.Store.SQL().Stats().MaxOpenConnections; open != 4 {
			t.Fatalf("pool of %d, want 4", open)
		}
		_, _, tok := seed(t, in, time.Hour)
		var most atomic.Int64
		stop := make(chan struct{})
		sampled := make(chan struct{})
		go func() {
			defer close(sampled)
			for {
				if n := int64(in.Store.SQL().Stats().InUse); n > most.Load() {
					most.Store(n)
				}
				select {
				case <-stop:
					return
				case <-time.After(100 * time.Microsecond): // yield between samples
				}
			}
		}()
		ctx := t.Context()
		var wg sync.WaitGroup
		for i := range 50 {
			wg.Go(func() {
				if _, _, err := in.TryDo(ctx, "GET", pathChannels, nil, nil,
					"Authorization", fmt.Sprintf("Bearer amtok_%043d", i)); err != nil {
					t.Errorf("flood request %d: %v", i, err)
				}
			})
		}
		for range 5 {
			status, body := in.Get(t, pathChannels, tok)
			if status != 200 && (status != 503 || problemOf(t, body)["retryable"] != true) {
				t.Errorf("valid token during the flood: %d %s", status, Redact(body))
			}
		}
		wg.Wait()
		close(stop)
		<-sampled
		if m := most.Load(); m > 2 {
			t.Errorf("%d connections in use at once, bound 2", m)
		}
		if status, _ := in.Get(t, pathChannels, tok); status != 200 {
			t.Errorf("after the flood: %d", status)
		}
	})
}

var requestID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// checkOutageBody checks the fixed answer to an outage: exactly the
// problem's members, the fixed detail, a well-formed request id, and
// neither the store's host nor its port anywhere in the body.
func checkOutageBody(t *testing.T, in *Instance, status int, body []byte) {
	t.Helper()
	p := problemOf(t, body)
	want := map[string]any{
		"type": "urn:agentmesh:problem:unavailable", "title": "Unavailable", "status": float64(503),
		"code": "unavailable", "detail": "store unreachable", "retryable": true,
	}
	if status != 503 {
		t.Errorf("status %d, want 503", status)
	}
	for k, v := range want {
		if p[k] != v {
			t.Errorf("%s = %v, want %v", k, p[k], v)
		}
	}
	if len(p) != 7 {
		t.Errorf("members %v, want type, title, status, code, detail, retryable, request_id", p)
	}
	if id, _ := p["request_id"].(string); !requestID.MatchString(id) {
		t.Errorf("request_id %q", p["request_id"])
	}
	// The request id is random hex and checked above; the scan for the
	// store's host and port covers everything else in the body.
	rest := strings.Replace(string(body), fmt.Sprint(p["request_id"]), "", 1)
	host, port := storeHostPort(t, in.Env.Config.Connect)
	if strings.Contains(rest, host) || strings.Contains(rest, port) {
		t.Error("the body names the store's host or port")
	}
}

// storeHostPort reads the host and port of a Postgres connect string or an
// Oracle descriptor.
func storeHostPort(t *testing.T, connect string) (host, port string) {
	t.Helper()
	if m := regexp.MustCompile(`host='([^']+)' port=(\d+)`).FindStringSubmatch(connect); m != nil {
		return m[1], m[2]
	}
	// An Oracle descriptor names HOST and PORT in either order.
	h := regexp.MustCompile(`(?i)\(\s*host\s*=\s*([^)\s]+)\s*\)`).FindStringSubmatch(connect)
	p := regexp.MustCompile(`(?i)\(\s*port\s*=\s*(\d+)\s*\)`).FindStringSubmatch(connect)
	if h == nil || p == nil {
		t.Fatal("the store's connect string names no host and port")
	}
	return h[1], p[1]
}

// TestProxy_Scope: stopping one instance's gate cuts that instance alone:
// another replica, and the run's own pools, still reach the store.
func TestProxy_Scope(t *testing.T) {
	a, b := StartPair(t)
	_, _, tok := seed(t, a, time.Hour)
	a.Proxy.Stop()
	t.Cleanup(a.Proxy.Start)
	if status, body := a.Get(t, pathChannels, tok); status != 503 {
		t.Errorf("instance A during its outage: %d %s", status, Redact(body))
	}
	if status, _ := b.Get(t, pathChannels, tok); status != 200 {
		t.Errorf("instance B during A's outage: %d", status)
	}
	if err := a.Env.DB.SQL().PingContext(t.Context()); err != nil {
		t.Errorf("the run's pool during A's outage: %s", a.Env.DB.Describe("ping", err))
	}
}

func TestEngine_RefusesUnknown(t *testing.T) {
	t.Setenv(EnvEngine, "bogus")
	if _, err := Engine(); err == nil || !strings.Contains(err.Error(), `"bogus"`) {
		t.Errorf("Engine = %v, want an error naming the value", err)
	}
}

func TestRule_api_12(t *testing.T) {
	t.Run("store_outage", func(t *testing.T) {
		in := Start(t)
		_, _, tok := seed(t, in, time.Hour)
		if status, _ := in.Get(t, pathChannels, tok); status != 200 {
			t.Fatalf("before the outage: %d", status)
		}
		in.Proxy.Stop()
		t.Cleanup(in.Proxy.Start) // a failed assertion never leaves the gate closed
		status, body := in.Get(t, pathChannels, tok)
		checkOutageBody(t, in, status, body)
		if status, _ := in.Get(t, "/livez", ""); status != 200 {
			t.Errorf("livez during the outage: %d", status)
		}
		in.Proxy.Start()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		for {
			status, _ = in.Get(t, pathChannels, tok)
			if status == 200 || ctx.Err() != nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if status != 200 {
			t.Errorf("after the outage: %d", status)
		}
	})
}
