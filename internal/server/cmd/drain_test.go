package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/core/identities"
	"github.com/ericfitz/agentmesh/internal/core/maintenance"
	"github.com/ericfitz/agentmesh/internal/gen"
	"github.com/ericfitz/agentmesh/internal/slackapi"
	"github.com/ericfitz/agentmesh/internal/slackapi/slackfake"
	"github.com/ericfitz/agentmesh/internal/slackbridge"
)

// drainServer is a Serve under test whose first signal (cancel) and second
// signal (abort) the test sends itself.
type drainServer struct {
	addr   string
	cancel context.CancelFunc
	abort  chan struct{}
	errc   chan error
}

func startDrain(t *testing.T, c Config) *drainServer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	abort := make(chan struct{})
	ready := make(chan net.Addr, 1)
	c.Listen = "127.0.0.1:0"
	if c.Registration == "" {
		c.Registration = identities.ModeOpen
	}
	c.Abort = abort
	c.Ready = func(a net.Addr) { ready <- a }
	d := &drainServer{cancel: cancel, abort: abort, errc: make(chan error, 1)}
	go func() { d.errc <- Serve(ctx, c) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-d.errc:
			d.errc <- err // a test that already read it re-reads nothing
		case <-time.After(20 * time.Second):
			t.Error("Serve did not return after the test ended")
		}
	})
	select {
	case a := <-ready:
		d.addr = a.String()
	case err := <-d.errc:
		t.Fatalf("Serve returned before listening: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not become ready")
	}
	return d
}

func (d *drainServer) waitReturn(t *testing.T, bound time.Duration) error {
	t.Helper()
	select {
	case err := <-d.errc:
		d.errc <- err
		return err
	case <-time.After(bound):
		t.Fatalf("Serve did not return within %v", bound)
		return nil
	}
}

// health returns the status and, for a non-200, the problem body.
func health(t *testing.T, addr string) (int, gen.Problem) {
	t.Helper()
	resp, err := (&http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}).Get("http://" + addr + "/v1/health")
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var p gen.Problem
	if resp.StatusCode != http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
			t.Fatalf("health %d: body: %v", resp.StatusCode, err)
		}
	}
	return resp.StatusCode, p
}

func discoverStatus(t *testing.T, addr string) int {
	t.Helper()
	resp, err := (&http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}).Get("http://" + addr + "/v1/discover")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func canDial(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func drainDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// During the delay health answers 503 "shutting down" (retryable, code
// unavailable) while discover and an authenticated request still succeed and
// the listener still accepts; after the delay the listener closes and Serve
// returns nil (issue #36, decisions 1 and 2).
func TestDrainReadinessDropsBeforeListenerCloses(t *testing.T) {
	db := filepath.Join(t.TempDir(), "bus.sqlite")
	seedIdentities(t, db, "pat")
	d := startDrain(t, Config{Store: openSQLite(t, db), Auth: headerAuth{}, ShutdownDelay: 1500 * time.Millisecond})
	if code, _ := health(t, d.addr); code != http.StatusOK {
		t.Fatalf("health before the signal = %d, want 200", code)
	}
	start := time.Now()
	d.cancel()

	deadline := time.Now().Add(time.Second)
	var p gen.Problem
	for {
		code, pr := health(t, d.addr)
		if code == http.StatusServiceUnavailable {
			p = pr
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("health still %d 1 s after the signal", code)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if p.Code != "unavailable" || !p.Retryable || p.Detail == nil || *p.Detail != "shutting down" {
		t.Fatalf("draining health problem = %+v, want unavailable, retryable, detail shutting down", p)
	}
	// Still inside the delay: the listener accepts and other operations serve.
	if !canDial(d.addr) {
		t.Fatal("the listener closed during the delay")
	}
	if code := discoverStatus(t, d.addr); code != http.StatusOK {
		t.Fatalf("discover during the delay = %d, want 200", code)
	}
	c := identityClient(t, d.addr, "pat")
	if r, err := c.ListChannelsWithResponse(context.Background()); err != nil || r.JSON200 == nil {
		t.Fatalf("list channels during the delay: %v %+v", err, r)
	}
	if err := d.waitReturn(t, 10*time.Second); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if el := time.Since(start); el < 1400*time.Millisecond {
		t.Fatalf("Serve returned after %v, before the 1.5 s delay passed", el)
	}
	if canDial(d.addr) {
		t.Fatal("the listener is still open after Serve returned")
	}
}

// A delay of 0 turns the step off: the listener closes at once.
func TestDrainDelayZeroIsOff(t *testing.T) {
	d := startDrain(t, Config{Store: openSQLite(t, filepath.Join(t.TempDir(), "b.db")), Auth: headerAuth{}})
	start := time.Now()
	d.cancel()
	if err := d.waitReturn(t, 5*time.Second); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("a drain with no delay and no work took %v", el)
	}
}

// An open watch (timeout far above the drain timeout) stays open through the
// delay, ends with 204 once the drain starts, and Serve returns inside the
// drain timeout (decisions 1 and 3).
func TestDrainEndsOpenWatch(t *testing.T) {
	db := filepath.Join(t.TempDir(), "bus.sqlite")
	seedIdentities(t, db, "pat")
	const delay, timeout = 800 * time.Millisecond, 5 * time.Second
	d := startDrain(t, Config{Store: openSQLite(t, db), Auth: headerAuth{}, ShutdownDelay: delay, ShutdownTimeout: timeout})
	c := identityClient(t, d.addr, "pat")
	session := openSessionID(t, c)

	w := watchAsync(c, session, 30)
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	d.cancel()
	select {
	case o := <-w:
		t.Fatalf("the watch ended during the delay after %v: %+v %v", time.Since(start), o.resp, o.err)
	case <-time.After(delay / 2):
	}
	select {
	case o := <-w:
		if o.err != nil || o.resp.StatusCode() != http.StatusNoContent {
			t.Fatalf("watch ended with %v %+v, want 204", o.err, o.resp)
		}
		if el := o.at.Sub(start); el > delay+time.Second {
			t.Fatalf("the watch ended %v after the signal, want about the delay %v", el, delay)
		}
	case <-time.After(delay + 3*time.Second):
		t.Fatal("the open watch did not end once the drain started")
	}
	if err := d.waitReturn(t, timeout); err != nil {
		t.Fatalf("Serve with a watch open: %v", err)
	}
	if el := time.Since(start); el >= timeout {
		t.Fatalf("the drain took %v, not inside the %v timeout", el, timeout)
	}
}

// stuckConn holds a request half sent: the server counts the connection as
// active, so Shutdown waits for it until its read deadline.
func stuckConn(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("GET /v1/discover HTTP/1.1\r\nHost: x\r\n")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // let the server read the first bytes
	return c
}

// ShutdownTimeout replaces the old 60 s constant: a drain held by a stuck
// request ends at the timeout with the Shutdown error.
func TestDrainTimeoutBoundsTheDrain(t *testing.T) {
	d := startDrain(t, Config{Store: openSQLite(t, filepath.Join(t.TempDir(), "b.db")), Auth: headerAuth{}, ShutdownTimeout: time.Second})
	stuck := stuckConn(t, d.addr)
	defer func() { _ = stuck.Close() }()
	start := time.Now()
	d.cancel()
	err := d.waitReturn(t, 8*time.Second)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Serve = %v, want the drain deadline", err)
	}
	if el := time.Since(start); el < 900*time.Millisecond || el > 4*time.Second {
		t.Fatalf("the drain ended after %v, want about 1 s", el)
	}
}

// The second signal during the delay skips it: Serve returns
// ErrForcedShutdown at once and the maintenance and Slack bridge locks are
// released (decision 4).
func TestDrainSecondSignalDuringDelay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	f := slackfake.New(slackapi.Self{UserID: "UBOT"})
	ticked := make(chan struct{}, 1)
	d := startDrain(t, Config{
		Store: openSQLite(t, path), Cfg: oneSecond(), Slack: f,
		SlackCfg:      slackbridge.Config{ArchiveAfterDone: time.Hour, MaxMessageChars: 3000, LockRenew: 5 * time.Millisecond},
		ShutdownDelay: time.Minute, ShutdownTimeout: time.Minute,
		OnTick: func(ran bool, _ []maintenance.JobResult) {
			if ran {
				select {
				case ticked <- struct{}{}:
				default:
				}
			}
		},
	})
	db := drainDB(t, path)
	waitLocksHeld(t, db, ticked)

	d.cancel()
	time.Sleep(200 * time.Millisecond)
	select {
	case err := <-d.errc:
		t.Fatalf("Serve returned during the delay: %v", err)
	default:
	}
	start := time.Now()
	close(d.abort)
	if err := d.waitReturn(t, ForceBound+2*time.Second); !errors.Is(err, ErrForcedShutdown) {
		t.Fatalf("Serve = %v, want ErrForcedShutdown", err)
	}
	if el := time.Since(start); el > ForceBound {
		t.Fatalf("the forced exit took %v, want at most %v", el, ForceBound)
	}
	assertLocksReleased(t, db)
}

// The second signal during a drain held open by a stuck request ends it at
// once; and before any second signal the locks are already released as the
// drain starts, so another replica does not wait for the lease.
func TestDrainSecondSignalDuringDrainAndLocksReleasedAtDrainStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	f := slackfake.New(slackapi.Self{UserID: "UBOT"})
	ticked := make(chan struct{}, 1)
	d := startDrain(t, Config{
		Store: openSQLite(t, path), Cfg: oneSecond(), Slack: f, Auth: headerAuth{},
		SlackCfg:        slackbridge.Config{ArchiveAfterDone: time.Hour, MaxMessageChars: 3000, LockRenew: 5 * time.Millisecond},
		ShutdownTimeout: time.Minute,
		OnTick: func(ran bool, _ []maintenance.JobResult) {
			if ran {
				select {
				case ticked <- struct{}{}:
				default:
				}
			}
		},
	})
	db := drainDB(t, path)
	waitLocksHeld(t, db, ticked)
	stuck := stuckConn(t, d.addr)
	defer func() { _ = stuck.Close() }()

	d.cancel()
	deadline := time.Now().Add(ForceBound)
	for !locksReleased(t, db) {
		if time.Now().After(deadline) {
			t.Fatal("the locks were not released while the drain was still waiting")
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case err := <-d.errc:
		t.Fatalf("Serve returned while a request was still open: %v", err)
	default:
	}
	start := time.Now()
	close(d.abort)
	if err := d.waitReturn(t, 3*time.Second); !errors.Is(err, ErrForcedShutdown) {
		t.Fatalf("Serve = %v, want ErrForcedShutdown", err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("the forced exit took %v", el)
	}
}

func waitLocksHeld(t *testing.T, db *sql.DB, ticked <-chan struct{}) {
	t.Helper()
	select {
	case <-ticked:
	case <-time.After(10 * time.Second):
		t.Fatal("no maintenance tick ran")
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if exp, ok := leaseExpiry(t, db, slackbridge.LockName); ok && exp > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the Slack runner never took its lock")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func leaseExpiry(t *testing.T, db *sql.DB, name string) (int64, bool) {
	t.Helper()
	var exp int64
	err := db.QueryRow("SELECT expires_at FROM leases WHERE name = ?", name).Scan(&exp)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return exp, true
}

func locksReleased(t *testing.T, db *sql.DB) bool {
	t.Helper()
	for _, n := range []string{"maintenance", slackbridge.LockName} {
		if exp, ok := leaseExpiry(t, db, n); !ok || exp != 0 {
			return false
		}
	}
	return true
}

func assertLocksReleased(t *testing.T, db *sql.DB) {
	t.Helper()
	if !locksReleased(t, db) {
		m, _ := leaseExpiry(t, db, "maintenance")
		s, _ := leaseExpiry(t, db, slackbridge.LockName)
		t.Fatalf("locks not released: maintenance expires_at %d, %s expires_at %d", m, slackbridge.LockName, s)
	}
}
