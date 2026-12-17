//go:build store

package wake_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/wake"
)

// The counters are server-wide state: no test here runs in parallel.

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

func safe(env *storetest.Env, err error) string {
	if err == nil {
		return "<nil>"
	}
	return env.DB.Describe("error", err).Error()
}

// lockedBuffer is a log sink the poller's goroutine and the test share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// records returns the JSON log records written so far.
func (b *lockedBuffer) records(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for line := range strings.Lines(b.buf.String()) {
		var r map[string]any
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("a log line is not JSON: %v", err)
		}
		out = append(out, r)
	}
	return out
}

// start starts a poller at the default interval and stops it when the test
// ends.
func start(t *testing.T, env *storetest.Env) *wake.Poller {
	t.Helper()
	p, _ := startLogged(t, env)
	return p
}

func startLogged(t *testing.T, env *storetest.Env) (*wake.Poller, *lockedBuffer) {
	t.Helper()
	logs := &lockedBuffer{}
	p, err := wake.Start(t.Context(), env.Config, wake.DefaultInterval, slog.New(slog.NewJSONHandler(logs, nil)))
	if err != nil {
		t.Fatal(safe(env, err))
	}
	// A connect can be in flight when the test ends (a reconnect after a
	// kill or an abort), and Stop waits for it: ConnectTimeout at most.
	t.Cleanup(func() { stopWithin(t, p, wake.ConnectTimeout+store.AbortGrace+time.Second) })
	return p, logs
}

// stopWithin stops p, failing the test (and leaving the poller behind)
// when Stop does not return within limit, so a hang fails rather than
// waiting for the package timeout.
func stopWithin(t *testing.T, p *wake.Poller, limit time.Duration) {
	t.Helper()
	stopped := make(chan struct{})
	go func() { p.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(limit):
		t.Errorf("Stop did not return within %v", limit)
	}
}

// ownPool opens a runtime store of its own with one connection.
func ownPool(t *testing.T, env *storetest.Env) *store.DB {
	t.Helper()
	cfg := env.Config
	cfg.MaxOpenConns, cfg.MaxIdleConns = 1, 1
	db, err := store.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(safe(env, err))
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// bump commits a bump of name on db and returns the new value.
func bump(t *testing.T, env *storetest.Env, db *store.DB, name string) int64 {
	t.Helper()
	var v int64
	err := db.InTx(t.Context(), func(tx *sql.Tx) error {
		var err error
		v, err = counters.Bump(t.Context(), tx, db.Dialect(), name, 30*time.Second)
		return err
	})
	if err != nil {
		t.Fatal(safe(env, err))
	}
	return v
}

func valueOf(e wake.Event, name string) int64 {
	if name == counters.Watch {
		return e.Watch
	}
	return e.CommitOrder
}

// await waits up to limit for an event whose name value reaches want and
// returns how long it took.
func await(t *testing.T, events <-chan wake.Event, name string, want int64, limit time.Duration) time.Duration {
	t.Helper()
	begun := time.Now()
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	for {
		select {
		case e, ok := <-events:
			if !ok {
				t.Fatal("the events channel closed")
			}
			if valueOf(e, name) >= want {
				return time.Since(begun)
			}
		case <-deadline.C:
			t.Fatalf("no event with %s >= %d within %v", name, want, limit)
		}
	}
}

func TestWake_SeesBumpFromAnotherPool(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		p := start(t, env)
		other := ownPool(t, env)
		events, cancel := p.Subscribe()
		defer cancel()
		bound := wake.DefaultInterval + wake.QueryTimeout
		for _, name := range []string{counters.Watch, counters.CommitOrder} {
			var delays []time.Duration
			for range 20 {
				v := bump(t, env, other, name)
				delays = append(delays, await(t, events, name, v, 3*time.Second))
			}
			longest := slices.Max(delays)
			t.Logf("%s: the longest of 20 delays is %v", name, longest)
			if longest > bound {
				t.Errorf("%s: the longest delay is %v, want at most %v", name, longest, bound)
			}
		}
	})
}

func TestWake_QuietWithoutChange(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		p := start(t, env)
		events, cancel := p.Subscribe()
		defer cancel()
		select {
		case e := <-events:
			t.Fatalf("an event %+v without a bump", e)
		case <-time.After(4 * wake.DefaultInterval):
		}
	})
}

func TestWake_OwnConnection(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		rtt := env.RoundTrip(t)
		other := ownPool(t, env)
		var counter storetest.ExchangeCounter
		p, _ := startWrapped(t, env, counter.Wrap)
		events, cancel := p.Subscribe()
		defer cancel()
		held := make([]*sql.Conn, 0, env.Config.MaxOpenConns)
		for range env.Config.MaxOpenConns {
			c, err := env.DB.SQL().Conn(t.Context())
			if err != nil {
				t.Fatal(safe(env, err))
			}
			held = append(held, c)
		}
		defer func() {
			for _, c := range held {
				_ = c.Close()
			}
		}()
		if n := env.DB.SQL().Stats().InUse; n != env.Config.MaxOpenConns {
			t.Fatalf("%d runtime connections in use, want all %d", n, env.Config.MaxOpenConns)
		}
		// At most an in-flight poll completing plus the detecting poll (up to 2
		// exchanges each). Because ExchangeCounter counts completed turns, an
		// in-flight poll whose write preceded this window can be credited when
		// its read lands inside it (bounded at 4 exchanges total — accepted for
		// wake liveness only; do not copy to lock-hold tests such as B.7, where
		// only exchanges starting inside the timed window may count).
		const maxExchanges = 4
		bound := wake.DefaultInterval + wake.QueryTimeout
		v := bump(t, env, other, counters.Watch)
		func() {
			before := counter.Count()
			begun := time.Now()
			defer func() {
				env.CheckLatency(t, "wake_own", time.Since(begun), int(counter.Count()-before), maxExchanges, bound)
			}()
			await(t, events, counters.Watch, v, bound+time.Duration(maxExchanges)*rtt)
		}()
	})
}

func TestWake_IntervalBound(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		for _, d := range []time.Duration{wake.MaxInterval + time.Millisecond, 0, -time.Millisecond, time.Nanosecond, time.Millisecond - 1} {
			p, err := wake.Start(t.Context(), env.Config, d, nil)
			if err == nil {
				p.Stop()
				t.Fatalf("Start(%v) succeeded, want a refusal", d)
			}
			if !strings.Contains(err.Error(), "wake_poll_interval_milliseconds") {
				t.Errorf("Start(%v): %s does not name wake_poll_interval_milliseconds", d, safe(env, err))
			}
		}
		p, err := wake.Start(t.Context(), env.Config, wake.MaxInterval, nil)
		if err != nil {
			t.Fatalf("Start(%v): %s", wake.MaxInterval, safe(env, err))
		}
		p.Stop()
	})
}

// kill ends every session of the run's runtime user and drops the shared
// store's idle connections, now and at the end of the test.
func kill(t *testing.T, env *storetest.Env) {
	t.Helper()
	if err := env.Admin().KillSessions(t.Context(), env.RuntimeUser); err != nil {
		t.Fatalf("kill sessions: %s", safe(env, err))
	}
	drain := func() {
		env.DB.SQL().SetMaxIdleConns(0)
		env.DB.SQL().SetMaxIdleConns(min(env.Config.MaxIdleConns, env.Config.MaxOpenConns))
	}
	drain()
	t.Cleanup(drain)
}

func TestWake_ReconnectsAfterKill(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		p, logs := startLogged(t, env)
		events, cancel := p.Subscribe()
		defer cancel()
		kill(t, env)
		// Let a poll or two meet the killed session before the bump.
		time.Sleep(3 * wake.DefaultInterval)
		other := ownPool(t, env)
		v := bump(t, env, other, counters.Watch)
		await(t, events, counters.Watch, v, 3*time.Second)
		// A second outage-free stretch adds no records.
		time.Sleep(3 * wake.DefaultInterval)
		var failed, recovered int
		for _, r := range logs.records(t) {
			msg, _ := r["msg"].(string)
			switch msg {
			case "wake: poll failed":
				failed++
				if c, _ := r["class"].(string); c == "" {
					t.Errorf("the failure record has no class: %v", r)
				}
				for k := range r {
					if !slices.Contains([]string{"time", "level", "msg", "class", "timeout", "failed_polls", "outage_age_milliseconds"}, k) {
						t.Errorf("the failure record carries %q: %v", k, r)
					}
				}
			case "wake: poll recovered":
				recovered++
			}
		}
		// One outage gives one failure record; a second (a poll that failed
		// after the recovery, a killed slot the server still answers) is
		// tolerated.
		if failed < 1 || failed > 2 || recovered < 1 || recovered > failed {
			t.Errorf("%d failure and %d recovery records, want one or two failures, each recovered at most once", failed, recovered)
		}
	})
}

func TestWake_NoOverlap(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		var running, overlaps, n atomic.Int32
		var mu sync.Mutex
		var starts []time.Time
		var slowStart time.Time
		wake.SetHooks(t, wake.Hooks{Poll: func(ctx context.Context) {
			if running.Add(1) > 1 {
				overlaps.Add(1)
			}
			defer running.Add(-1)
			now := time.Now()
			mu.Lock()
			starts = append(starts, now)
			mu.Unlock()
			// The third poll lasts two intervals and its read.
			if n.Add(1) == 3 {
				mu.Lock()
				slowStart = now
				mu.Unlock()
				select {
				case <-time.After(2 * wake.DefaultInterval):
				case <-ctx.Done():
				}
			}
		}})
		start(t, env)
		time.Sleep(8 * wake.DefaultInterval)
		if o := overlaps.Load(); o != 0 {
			t.Fatalf("%d polls started while another ran", o)
		}
		mu.Lock()
		defer mu.Unlock()
		if slowStart.IsZero() {
			t.Fatal("the slow poll never ran")
		}
		var next time.Time
		for _, s := range starts {
			if s.After(slowStart) {
				next = s
				break
			}
		}
		if next.IsZero() {
			t.Fatal("no poll after the slow one")
		}
		// The slow poll began on a tick and ended two intervals plus its read
		// later. A queued tick would start the next poll as it ended; the
		// skipped one leaves it for the tick three intervals after it began.
		gap := next.Sub(slowStart)
		t.Logf("the next poll started %v after the slow one began", gap)
		if gap < 11*wake.DefaultInterval/4 {
			t.Errorf("the next poll started %v after the slow one began, want the covered tick skipped (about %v)", gap, 3*wake.DefaultInterval)
		}
	})
}

func TestWake_SlowConnect(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		var connects atomic.Int32
		// The hook delays the connect path under the same deadline the dial
		// gets (ConnectTimeout); on Oracle the reconnect below also makes a
		// real dial, which takes longer than QueryTimeout (about 0.58 s).
		wake.SetHooks(t, wake.Hooks{Connect: func(ctx context.Context) error {
			connects.Add(1)
			select {
			case <-time.After(400 * time.Millisecond):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}})
		p := start(t, env)
		events, cancel := p.Subscribe()
		defer cancel()
		other := ownPool(t, env)
		v := bump(t, env, other, counters.Watch)
		await(t, events, counters.Watch, v, wake.DefaultInterval+wake.QueryTimeout)
		// A reconnect goes through the slow connect too.
		kill(t, env)
		other = ownPool(t, env)
		v = bump(t, env, other, counters.Watch)
		await(t, events, counters.Watch, v, 3*time.Second)
		if c := connects.Load(); c < 2 {
			t.Errorf("%d connects, want the first and a reconnect", c)
		}
	})
}

func TestWake_SlowSubscriber(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		p := start(t, env)
		stuck, cancelStuck := p.Subscribe()
		defer cancelStuck()
		reader, cancelReader := p.Subscribe()
		defer cancelReader()
		other := ownPool(t, env)
		var last int64
		for range 5 {
			last = bump(t, env, other, counters.Watch)
			await(t, reader, counters.Watch, last, wake.DefaultInterval+wake.QueryTimeout)
		}
		select {
		case e := <-stuck:
			if e.Watch != last {
				t.Errorf("the slow subscriber read watch %d, want the latest %d", e.Watch, last)
			}
		case <-time.After(time.Second):
			t.Fatal("the slow subscriber has no event")
		}
		select {
		case e := <-stuck:
			t.Errorf("a second, stale event %+v", e)
		default:
		}
	})
}

func TestWake_StopClosesSubscriptions(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		p, err := wake.Start(t.Context(), env.Config, wake.DefaultInterval, nil)
		if err != nil {
			t.Fatal(safe(env, err))
		}
		events, cancel := p.Subscribe()
		p.Stop()
		p.Stop()
		cancel()
		if _, ok := <-events; ok {
			t.Fatal("an event after Stop, want the channel closed")
		}
		cctx, ccancel := context.WithCancel(t.Context())
		q, err := wake.Start(cctx, env.Config, wake.DefaultInterval, nil)
		if err != nil {
			t.Fatal(safe(env, err))
		}
		events, cancel = q.Subscribe()
		defer cancel()
		ccancel()
		select {
		case _, ok := <-events:
			if ok {
				t.Fatal("an event after the context ended")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the poller did not stop when its context ended")
		}
		q.Stop()
	})
}

// TestWake_ReadRoundTrip logs the round trip of counters.Read on one pinned
// connection (20 reads), for docs/test-databases.md.
func TestWake_ReadRoundTrip(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		cfg := env.Config
		cfg.MaxOpenConns, cfg.MaxIdleConns = 1, 1
		db, err := store.Open(t.Context(), cfg)
		if err != nil {
			t.Fatal(safe(env, err))
		}
		defer func() { _ = db.Close() }()
		conn, err := db.SQL().Conn(t.Context())
		if err != nil {
			t.Fatal(safe(env, err))
		}
		defer func() { _ = conn.Close() }()
		var rt []time.Duration
		for range 20 {
			begun := time.Now()
			if _, _, err := counters.Read(t.Context(), conn, db.Dialect()); err != nil {
				t.Fatal(safe(env, err))
			}
			rt = append(rt, time.Since(begun))
		}
		slices.Sort(rt)
		t.Logf("%s counters.Read round trip over 20: median %v, min %v, max %v",
			env.Engine, (rt[9]+rt[10])/2, rt[0], rt[19])
	})
}

// startWrapped starts a poller whose own session's sockets (dialed while it
// starts, before any later pool in the test) pass through wrap. Later dials
// are plain.
func startWrapped(t *testing.T, env *storetest.Env, wrap func(net.Conn) net.Conn) (*wake.Poller, *lockedBuffer) {
	t.Helper()
	restore := store.SetDialWrapForTest(wrap)
	defer restore()
	return startLogged(t, env)
}

// failedAt waits up to limit for the poller's failure record.
func failedAt(t *testing.T, logs *lockedBuffer, limit time.Duration) bool {
	t.Helper()
	end := time.Now().Add(limit)
	for time.Now().Before(end) {
		for _, r := range logs.records(t) {
			if r["msg"] == "wake: poll failed" {
				return true
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func TestWake_FrozenReadAborts(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		bound := wake.DefaultInterval + wake.QueryTimeout + store.AbortGrace + time.Second
		t.Run("poll", func(t *testing.T) {
			var frozen storetest.Freezer
			p, logs := startWrapped(t, env, frozen.Wrap)
			events, cancel := p.Subscribe()
			defer cancel()
			frozen.Freeze()
			begun := time.Now()
			if !failedAt(t, logs, bound) {
				t.Fatalf("no failed poll within %v of the freeze", bound)
			}
			t.Logf("the frozen poll failed after %v", time.Since(begun))
			other := ownPool(t, env)
			v := bump(t, env, other, counters.Watch)
			await(t, events, counters.Watch, v, 5*time.Second)
		})
		t.Run("stop", func(t *testing.T) {
			var frozen storetest.Freezer
			p, _ := startWrapped(t, env, frozen.Wrap)
			frozen.Freeze()
			// Let a poll start on the frozen socket.
			time.Sleep(wake.DefaultInterval + 50*time.Millisecond)
			stopped := make(chan struct{})
			begun := time.Now()
			go func() { p.Stop(); close(stopped) }()
			select {
			case <-stopped:
				t.Logf("Stop returned after %v", time.Since(begun))
			case <-time.After(store.AbortGrace + 2*time.Second):
				t.Fatal("Stop did not return while a read was frozen")
			}
		})
		t.Run("stop_context", func(t *testing.T) {
			var frozen storetest.Freezer
			p, _ := startWrapped(t, env, frozen.Wrap)
			frozen.Freeze()
			// Let a poll start on the frozen socket.
			time.Sleep(wake.DefaultInterval + 50*time.Millisecond)
			sctx, scancel := context.WithTimeout(t.Context(), store.AbortGrace+1500*time.Millisecond)
			defer scancel()
			begun := time.Now()
			if err := p.StopContext(sctx); err != nil {
				t.Fatalf("StopContext during frozen read failed after %v: %v (want clean stop within %v)",
					time.Since(begun), err, store.AbortGrace+1500*time.Millisecond)
			}
		})
	})
}

// TestWake_AbortedReadLogsOnceAndTimesOut: on a silent peer the Oracle
// session's own guard ends the read, with its single log line, and the poll
// failure is classed as a timeout. The guard's grace is made longer than
// AbortGrace so that a second abort timer in the poller (which once existed,
// at AbortGrace) would deterministically win: it would close the sockets
// first, leaving no guard line and a raw transport error that is no timeout.
func TestWake_AbortedReadLogsOnceAndTimesOut(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("only an Oracle session has the guard (pgx bounds a Postgres read itself)")
		}
		guardLogs := &lockedBuffer{}
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(guardLogs, nil)))
		t.Cleanup(func() { slog.SetDefault(old) })
		grace := store.AbortGrace + time.Second
		t.Cleanup(store.SetGuardGraceForTest(grace))
		// Registered before the poller starts, so these run after its Stop.
		var frozen storetest.Freezer
		_, logs := startWrapped(t, env, frozen.Wrap)
		frozen.Freeze()
		bound := wake.DefaultInterval + wake.QueryTimeout + grace + time.Second
		if !failedAt(t, logs, bound) {
			t.Fatalf("no failed poll within %v of the freeze", bound)
		}
		var failed []map[string]any
		for _, r := range logs.records(t) {
			if r["msg"] == "wake: poll failed" {
				failed = append(failed, r)
			}
		}
		if got := failed[0]["timeout"]; got != true {
			t.Errorf("the failed poll's timeout = %v, want true (class %v)", got, failed[0]["class"])
		}
		var aborts int
		for _, r := range guardLogs.records(t) {
			if r["msg"] == "store: aborted a call past its grace" {
				aborts++
			}
		}
		if aborts != 1 {
			t.Errorf("the guard logged its abort %d times, want once", aborts)
		}
	})
}

func TestWake_ConnectBackoff(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		var failing atomic.Bool
		var mu sync.Mutex
		var attempts []time.Time
		wake.SetHooks(t, wake.Hooks{Connect: func(context.Context) error {
			if !failing.Load() {
				return nil
			}
			mu.Lock()
			attempts = append(attempts, time.Now())
			mu.Unlock()
			return errors.New("test: connect refused")
		}})
		p := start(t, env)
		events, cancel := p.Subscribe()
		defer cancel()
		failing.Store(true)
		killed := time.Now()
		kill(t, env)
		time.Sleep(3 * time.Second)
		mu.Lock()
		got := slices.Clone(attempts)
		mu.Unlock()
		t.Logf("%d connect attempts in about 3 s", len(got))
		if len(got) == 0 {
			t.Fatal("no connect attempt after the kill")
		}
		if first := got[0].Sub(killed); first > 3*wake.DefaultInterval+wake.QueryTimeout {
			t.Errorf("the first retry came %v after the kill, want it at the next tick", first)
		}
		if len(got) > 6 {
			t.Errorf("%d connect attempts in about 3 s, want at most 6 (a tick each would be about 12)", len(got))
		}
		failing.Store(false)
		other := ownPool(t, env)
		v := bump(t, env, other, counters.Watch)
		await(t, events, counters.Watch, v, wake.MaxBackoff+2*time.Second)
	})
}

func TestWake_TimedOutReadDiscards(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		var connects, reads atomic.Int32
		wake.SetHooks(t, wake.Hooks{
			Connect: func(context.Context) error { connects.Add(1); return nil },
			Read: func(ctx context.Context) error {
				// The second read (the first tick's) runs past QueryTimeout.
				if reads.Add(1) == 2 {
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			},
		})
		start(t, env)
		end := time.Now().Add(3 * time.Second)
		for connects.Load() < 2 && time.Now().Before(end) {
			time.Sleep(20 * time.Millisecond)
		}
		if c := connects.Load(); c < 2 {
			t.Fatalf("%d connects after a timed-out read, want a new session", c)
		}
	})
}

func TestWake_SlowFirstReadAfterReconnect(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		var connects atomic.Int32
		var armed atomic.Bool
		wake.SetHooks(t, wake.Hooks{
			Connect: func(context.Context) error {
				// Start's connect is the first; arm the first read of the
				// reconnect after the kill.
				if connects.Add(1) == 2 {
					armed.Store(true)
				}
				return nil
			},
			Read: func(ctx context.Context) error {
				if !armed.CompareAndSwap(true, false) {
					return nil
				}
				select {
				case <-time.After(400 * time.Millisecond):
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		})
		p := start(t, env)
		events, cancel := p.Subscribe()
		defer cancel()
		kill(t, env)
		other := ownPool(t, env)
		v := bump(t, env, other, counters.Watch)
		await(t, events, counters.Watch, v, 5*time.Second)
		time.Sleep(4 * wake.DefaultInterval)
		if c := connects.Load(); c != 2 {
			t.Errorf("%d connects, want Start's and one reconnect (a slow first read on a new session must not redial)", c)
		}
	})
}

// Regression test for #45: while a reconnect is blocked inside Connect (which
// cannot be canceled mid-flight due to go-ora v2.9.0), StopContext closes
// subscriptions immediately and returns ctx.Err() at its bound rather than
// adding up to ConnectTimeout (10 s) to server shutdown.
func TestWake_StopContextBoundedDuringSlowConnect(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		var connects atomic.Int32
		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		wake.SetHooks(t, wake.Hooks{
			Connect: func(ctx context.Context) error {
				if connects.Add(1) == 2 {
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return nil
			},
		})
		p, err := wake.Start(t.Context(), env.Config, wake.DefaultInterval, nil)
		if err != nil {
			t.Fatal(safe(env, err))
		}
		defer func() {
			unblock()
			stopWithin(t, p, wake.ConnectTimeout+store.AbortGrace+time.Second)
		}()
		events, cancel := p.Subscribe()
		defer cancel()

		kill(t, env)
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("poller did not enter reconnect hook after kill")
		}

		begun := time.Now()
		sctx, scancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
		defer scancel()
		err = p.StopContext(sctx)
		elapsed := time.Since(begun)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("StopContext err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed > 2*time.Second {
			t.Errorf("StopContext took %v with 250 ms timeout", elapsed)
		}
		// Subscriptions must already be closed even though Connect is still blocked.
		select {
		case _, ok := <-events:
			if ok {
				t.Fatal("received an event after StopContext, want channel closed")
			}
		case <-time.After(200 * time.Millisecond):
			t.Fatal("subscriber channel did not close immediately on StopContext")
		}
		// Unblocking Connect lets Stop finish cleanly with no lingering goroutine.
		// Wait up to ConnectTimeout+AbortGrace+1s: on Oracle the unblocked Connect
		// performs a real mTLS login bounded by ConnectTimeout.
		unblock()
		stopWithin(t, p, wake.ConnectTimeout+store.AbortGrace+time.Second)
		doneCtx, doneCancel := context.WithCancel(t.Context())
		doneCancel()
		if err := p.StopContext(doneCtx); err != nil {
			t.Errorf("StopContext on already-stopped poller = %v, want nil", err)
		}
	})
}

// TestWake_OutageWarningRepeats: a lasting outage is logged again every
// OutageRepeat (here shortened) with a rising count of failed polls and the
// outage's age, never faster than that interval, and one info line follows
// when a poll succeeds again.
func TestWake_OutageWarningRepeats(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		const repeat = 400 * time.Millisecond
		wake.SetOutageRepeat(t, repeat)
		var failing atomic.Bool
		wake.SetHooks(t, wake.Hooks{Read: func(context.Context) error {
			if failing.Load() {
				return errors.New("test: read refused")
			}
			return nil
		}})
		p, logs := startLogged(t, env)
		_ = p
		failing.Store(true)
		time.Sleep(3*repeat + 300*time.Millisecond)
		failing.Store(false)
		recovered := false
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && !recovered; time.Sleep(20 * time.Millisecond) {
			for _, r := range logs.records(t) {
				recovered = recovered || r["msg"] == "wake: poll recovered"
			}
		}
		if !recovered {
			t.Fatal("no recovery line after the outage")
		}
		var warns []map[string]any
		var recoveries int
		for _, r := range logs.records(t) {
			switch r["msg"] {
			case "wake: poll failed":
				warns = append(warns, r)
			case "wake: poll recovered":
				recoveries++
			}
		}
		if len(warns) < 3 {
			t.Fatalf("%d outage lines over three intervals, want at least 3", len(warns))
		}
		if recoveries != 1 {
			t.Errorf("%d recovery lines, want 1", recoveries)
		}
		var prevAt time.Time
		var prevCount, prevAge float64
		for i, r := range warns {
			at, err := time.Parse(time.RFC3339Nano, r["time"].(string))
			if err != nil {
				t.Fatalf("line %d: %v", i, err)
			}
			count, _ := r["failed_polls"].(float64)
			age, _ := r["outage_age_milliseconds"].(float64)
			if r["level"] != "WARN" || r["class"] == nil || r["class"] == "" {
				t.Errorf("line %d: %v, want a WARN line with a class", i, r)
			}
			if i > 0 {
				if gap := at.Sub(prevAt); gap < repeat-10*time.Millisecond {
					t.Errorf("line %d came %v after the one before, want at least %v", i, gap, repeat)
				}
				if count < prevCount || age <= prevAge {
					t.Errorf("line %d: %v failed polls and age %v ms after %v and %v ms, want a count and an age that do not fall and rise", i, count, age, prevCount, prevAge)
				}
			}
			prevAt, prevCount, prevAge = at, count, age
		}
		if first, _ := warns[0]["failed_polls"].(float64); first != 1 {
			t.Errorf("the first line counts %v failed polls, want 1", first)
		}
		if last, _ := warns[len(warns)-1]["failed_polls"].(float64); last <= 1 {
			t.Errorf("the last line counts %v failed polls, want more than 1", last)
		}
	})
}

// TestWake_SlowDial is a regression guard, not a fails-before test: the
// poller's connect was already bounded, and this test pins that bound with the
// delay inside the driver's dial. It holds the first bytes of the poller's new connection, so
// the delay is inside the driver's dial and not before it: held for longer
// than QueryTimeout and less than ConnectTimeout the poller connects and
// delivers the next event; held past ConnectTimeout the connect fails within
// ConnectTimeout plus AbortGrace plus one second.
func TestWake_SlowDial(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		t.Run("held less than ConnectTimeout", func(t *testing.T) {
			p, _ := startLogged(t, env)
			events, cancel := p.Subscribe()
			defer cancel()
			var h storetest.Holder
			h.SetHold(wake.QueryTimeout + 750*time.Millisecond)
			// The wrapper goes in after the kill (the admin's own connections
			// dial through it too); the poller's reconnect takes a tick at
			// least, so it dials through the wrapper.
			kill(t, env)
			restore := store.SetDialWrapForTest(h.Wrap)
			defer restore()
			// Every new session, the poller's reconnect and this pool's
			// alike, holds its first bytes.
			other := ownPool(t, env)
			v := bump(t, env, other, counters.Watch)
			await(t, events, counters.Watch, v, wake.ConnectTimeout)
			if h.Held() < 2 {
				t.Errorf("%d connections held their first bytes, want the poller's reconnect and the new pool's", h.Held())
			}
		})
		t.Run("held past ConnectTimeout", func(t *testing.T) {
			wake.SetOutageRepeat(t, 50*time.Millisecond)
			var armed atomic.Bool
			attempts := make(chan time.Time, 8)
			wake.SetHooks(t, wake.Hooks{Connect: func(context.Context) error {
				if armed.Load() {
					select {
					case attempts <- time.Now():
					default:
					}
				}
				return nil
			}})
			other := ownPool(t, env)
			p, logs := startLogged(t, env)
			events, cancel := p.Subscribe()
			defer cancel()
			var h storetest.Holder
			h.SetHold(time.Hour)
			armed.Store(true)
			kill(t, env)
			restore := store.SetDialWrapForTest(h.Wrap)
			defer restore()
			var begun time.Time
			select {
			case begun = <-attempts:
			case <-time.After(wake.DefaultInterval + wake.QueryTimeout + 3*time.Second):
				t.Fatal("no reconnect attempt after the kill")
			}
			// The poll is inside the connect, so no outage line can be logged
			// until the connect has failed: the first line after the attempt's
			// start marks its end (one tick later at most).
			limit := wake.ConnectTimeout + store.AbortGrace + time.Second
			var ended time.Time
			for end := begun.Add(limit + time.Second); ended.IsZero() && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
				for _, r := range logs.records(t) {
					if at, err := time.Parse(time.RFC3339Nano, r["time"].(string)); err == nil && r["msg"] == "wake: poll failed" && at.After(begun) {
						ended = at
					}
				}
			}
			if ended.IsZero() {
				t.Fatalf("the held connect did not fail within %v", limit)
			}
			if d := ended.Sub(begun); d > limit {
				t.Errorf("the held connect failed after %v, want at most ConnectTimeout plus AbortGrace plus one second (%v)", d, limit)
			}
			if h.Held() < 1 {
				t.Error("no connection held its first bytes: the delay was not inside the dial")
			}
			restore()
			v := bump(t, env, other, counters.Watch)
			await(t, events, counters.Watch, v, wake.ConnectTimeout)
		})
	})
}
