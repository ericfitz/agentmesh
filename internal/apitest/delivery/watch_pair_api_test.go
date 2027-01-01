//go:build apitest

package delivery

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	handlers "github.com/ericfitz/agentmesh/internal/handlers/delivery"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/wake"
)

// Only the backing schema and client inputs are shared. Each instance has
// its own HTTP listener, runtime pool, poller and registry.
func watchReplicas(t *testing.T, settings func(*config.Config)) (*apitest.Instance, *apitest.Instance) {
	t.Helper()
	left, right := apitest.StartRealPair(t, settings)
	if left.URL == right.URL || left.Store.SQL() == right.Store.SQL() || left.Env != right.Env {
		t.Fatal("expected two listeners and two pools on the same schema")
	}
	return left, right
}

func watchPair(t *testing.T, lease time.Duration) (receiving, receiving) {
	t.Helper()
	return watchPairAt(t, lease, wake.DefaultInterval)
}

func watchPairAt(t *testing.T, lease, interval time.Duration) (receiving, receiving) {
	t.Helper()
	left, right := watchReplicas(t, func(c *config.Config) {
		c.SessionLease = lease
		c.WakePollInterval = interval
	})
	a := receiving{in: left, agent: fixture.NewAgent(t, left.Env)}
	a.channel = a.subscribe(t)
	a.session = openSession(t, left, a.agent, nil, 201)
	b := a
	b.in = right
	return a, b
}

// pairRounds is how often a cross-replica test repeats: more on Oracle, where
// these tests fail now and then for a cause not yet proven (#263).
func (r receiving) pairRounds() int {
	if r.in.Env.Engine == dialect.Oracle {
		return 20
	}
	return 5
}

type observedWatch struct {
	watchAnswer
	at time.Time
}

func (r receiving) observe(ctx context.Context, query string, results chan<- observedWatch) {
	a := r.watch(ctx, query)
	results <- observedWatch{a, time.Now()}
}

// Wait for registration and the initial state read before issuing the
// competing request. Each subtest owns one use of the pause point.
func (r receiving) heldOnReplica(t *testing.T, query string) <-chan observedWatch {
	t.Helper()
	arrived, release := hook.Pause(t, "delivery.watch.held")
	defer release()
	done := make(chan observedWatch, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	go r.observe(ctx, query, done)
	select {
	case <-arrived:
	case resp := <-done:
		t.Fatalf("watch returned before arming, HTTP %d", resp.status)
	case <-ctx.Done():
		t.Fatal("watch did not arm")
	}
	return done
}

// Mark the last existing pause before the message transaction commits.
// This bounds delivery-35 from above, including COMMIT itself and the
// watcher's response. Timing from the writer's response would miss any
// delay between that commit and completion of the writer's HTTP call.
func (r receiving) triggerWatch(t *testing.T) (int64, time.Time) {
	t.Helper()
	reached, release := hook.Pause(t, "idempotency.before_commit")
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	target := fmt.Sprintf("/v1/channels/%d/messages", r.channel)
	key := r.in.Env.Unique("wake")
	done := make(chan watchAnswer, 1)
	go func() {
		status, raw, err := r.in.TryDo(ctx, "POST", target, &r.agent, map[string]string{"content": "wake"}, "Idempotency-Key", key)
		done <- watchAnswer{status, raw, err}
	}()
	select {
	case <-reached:
	case a := <-done:
		t.Fatalf("send missed pre-commit marker, HTTP %d", a.status)
	case <-ctx.Done():
		t.Fatal("send did not reach commit")
	}
	start := time.Now()
	release()
	var a watchAnswer
	select {
	case a = <-done:
	case <-ctx.Done():
		t.Fatal("send did not finish")
	}
	var result api.SendResult
	if a.err != nil || a.status != 201 || json.Unmarshal(a.raw, &result) != nil || result.Seq < 1 {
		t.Fatalf("trigger HTTP %d or invalid response", a.status)
	}
	return result.Seq, start
}

func TestRule_delivery_35_CrossReplicaWake(t *testing.T) {
	a, b := watchPairAt(t, time.Minute, wake.MaxInterval)
	rounds := a.pairRounds()
	var after int64
	var slowest time.Duration
	for i := range rounds {
		if !t.Run(fmt.Sprintf("round-%02d", i+1), func(t *testing.T) {
			q := "timeout=10"
			if after != 0 {
				q += fmt.Sprintf("&after=%d", after)
			}
			done := b.heldOnReplica(t, q)
			closing, release := hook.Pause(t, "delivery.watch.before_answer")
			defer release()
			seq, sent := a.triggerWatch(t)
			select {
			case <-closing:
			case early := <-done:
				for line := range strings.Lines(b.in.LogText()) {
					if strings.Contains(line, "wake:") {
						t.Log(line)
					}
				}
				t.Fatalf("watch ended before its closing read: HTTP %d, %v after the send", early.status, early.at.Sub(sent))
			case <-time.After(10 * time.Second):
				t.Fatal("no closing read")
			}
			release()
			answer := <-done
			answer.checkWake(t, seq, 1, a.channel)
			if elapsed := answer.at.Sub(sent); elapsed < 0 {
				t.Fatal("wake preceded trigger")
			} else {
				slowest = max(slowest, elapsed)
			}
			after = seq
		}) {
			return
		}
	}
	t.Logf("cross-replica wake rounds=%d slowest=%v poll_interval=%v", rounds, slowest, wake.MaxInterval)
}

func TestRule_delivery_32_ReplacedAcrossReplicas(t *testing.T) {
	a, b := watchPair(t, time.Minute)
	rounds := a.pairRounds()
	var slowest time.Duration
	for i := range rounds {
		if !t.Run(fmt.Sprintf("round-%02d", i+1), func(t *testing.T) {
			old := a.heldOnReplica(t, "timeout=10")
			// Include authorization and arming. Starting at the end of the
			// replacement's own wait would grant it an extra second.
			started := time.Now()
			next, hold := b.armPaused(t.Context(), t, "delivery.watch.before_hold", 1)
			hold()
			first := <-old
			(<-next).checkTimeout(t)
			first.checkReplaced(t, a)
			elapsed := first.at.Sub(started)
			if elapsed < 0 {
				t.Fatal("old watch ended before replacement request")
			}
			slowest = max(slowest, elapsed)
		}) {
			return
		}
	}
	t.Logf("replacement rounds=%d slowest=%v", rounds, slowest)
}

func TestRule_delivery_32_ResumeReplacesWatch(t *testing.T) {
	a, b := watchPair(t, time.Minute)
	for _, tc := range []struct {
		name string
		peer receiving
	}{{"local", a}, {"remote", b}} {
		if !t.Run(tc.name, func(t *testing.T) {
			held := a.heldOnReplica(t, "timeout=15")
			lease := readAPILease(t, a.in, a.session)
			started := time.Now()
			resumed := openSession(t, tc.peer.in, a.agent, map[string]string{"resume_token": a.session.ResumeToken}, 200)
			answer := <-held
			answer.checkReplaced(t, a)
			elapsed := answer.at.Sub(started)
			if elapsed < 0 || resumed.Id != a.session.Id || time.Time(resumed.LeaseExpiresAt).Before(lease) || !a.in.WatchIdle() {
				t.Fatal("resume failed to retire exactly the old watch and preserve its lease")
			}
			a.session = resumed
		}) {
			return
		}
	}
}

// #179 and Joint 2 must land before watch activation. Both operations
// close the session in their transaction and end holds on other replicas.
func TestWatch_AdminClosesHeldSession(t *testing.T) {
	for _, action := range []string{"reset-credential", "retire"} {
		t.Run(action, func(t *testing.T) {
			a, b := watchPair(t, time.Minute)
			admin := fixture.NewAgent(t, a.in.Env, fixture.WithAdmin())
			held := a.heldOnReplica(t, "timeout=15")
			path := fmt.Sprintf("/v1/identities/%d/%s", a.agent.ID, action)
			status, _ := b.in.Do(t, "POST", path, &admin, nil)
			if status != 200 {
				t.Fatalf("%s HTTP %d", action, status)
			}
			select {
			case answer := <-held:
				answer.checkReplaced(t, a)
			case <-time.After(3 * time.Second):
				t.Fatalf("watch still held three seconds after %s", action)
			}
			if _, closed := a.leaseState(t); !closed.Valid || !a.in.WatchIdle() {
				t.Fatal("session or watch remained live")
			}
		})
	}
}

func (r receiving) requireLive(t *testing.T) {
	t.Helper()
	db := r.in.Store
	s := delivery.NewStore(db, channels.NewStore(db), delivery.Options{SessionLease: 5 * time.Second, SessionRetention: time.Hour})
	view, err := s.SessionView(t.Context(), db.SQL(), r.agent.ID, r.session.Id)
	if err != nil || view.State() != access.SessionLive {
		t.Fatalf("session is not live on the peer, err=%v", err)
	}
}

func TestRule_delivery_36_LeaseAcrossReplicas(t *testing.T) {
	a, b := watchPair(t, 5*time.Second)
	done := a.heldOnReplica(t, "timeout=15")
	armed := readAPILease(t, b.in, b.session)
	select {
	case <-done:
		t.Fatal("watch ended before second 11")
	case <-time.After(11 * time.Second):
	}
	// Check before touch so it cannot conceal a missed lease extension.
	b.requireLive(t)
	if status, _ := b.in.Do(t, "POST", sessionsPath+"/"+b.session.Id+"/touch", &b.agent, nil); status != 200 {
		t.Fatalf("touch on peer returned %d", status)
	}
	(<-done).checkTimeout(t)
	b.checkWatchLease(t, armed)
}

func TestWatch_CancellationKeepsLease(t *testing.T) {
	a, b := watchPair(t, 5*time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	held, release := a.armPaused(ctx, t, "delivery.watch.held", 15)
	armed := readAPILease(t, b.in, b.session)
	release()
	select {
	case <-held:
		t.Fatal("watch ended before cancellation")
	case <-time.After(3 * time.Second):
	}
	cancel()
	if answer := <-held; answer.err == nil {
		t.Fatalf("canceled watch returned HTTP %d", answer.status)
	}
	// Wait for the handler to release its slot before checking the lease.
	deadline := time.After(3 * time.Second)
	for !a.in.WatchIdle() {
		select {
		case <-deadline:
			t.Fatal("watch slot was not released")
		case <-time.After(10 * time.Millisecond):
		}
	}
	b.checkWatchLease(t, armed)
}

func (r receiving) leaseState(t *testing.T) (time.Time, sql.NullTime) {
	t.Helper()
	db := r.in.Store
	var lease time.Time
	var closed sql.NullTime
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT lease_expires_at,closed_at FROM sessions WHERE id="+db.Dialect().Placeholder(1), sessionRowID(t, r.session)).Scan(&lease, &closed); err != nil {
		t.Fatal(db.Describe("read lease on peer", err))
	}
	return lease, closed
}

func TestWatch_StaleCompletionCannotRenew(t *testing.T) {
	a, b := watchPair(t, 5*time.Second)
	old, finishA := a.armPaused(t.Context(), t, "delivery.watch.before_subscribe", 8)
	previous, _ := a.leaseState(t)
	next, finishB := b.armPaused(t.Context(), t, "delivery.watch.held", 15)
	lease, closed := a.leaseState(t)
	if closed.Valid || !lease.After(previous) {
		t.Fatal("replacement did not extend the live session")
	}
	finishA()
	(<-old).checkReplaced(t, a)
	if now, state := b.leaseState(t); state.Valid || !now.Equal(lease) {
		t.Fatal("late completion changed B's lease")
	}
	if status, _ := a.in.Do(t, "DELETE", sessionsPath+"/"+a.session.Id, &a.agent, nil); status != 204 {
		t.Fatalf("close HTTP %d", status)
	}
	lease, closed = b.leaseState(t)
	if !closed.Valid {
		t.Fatal("close did not persist")
	}
	finishB()
	(<-next).checkReplaced(t, b)
	if now, state := a.leaseState(t); !state.Valid || !state.Time.Equal(closed.Time) || !now.Equal(lease) {
		t.Fatal("late completion changed a closed session")
	}
}

// The session opened over A's HTTP listener is immediately live on B's pool.
func TestRule_glossary_13_ReplicasShareState(t *testing.T) {
	_, b := watchPair(t, time.Minute)
	b.requireLive(t)
}

// access-01 rejects an out-of-scope HTTP subscription. Seed the stale row
// through the store as in TestReceive_ScopeGate, then use HTTP throughout.
func scopedWatchReader(t *testing.T, in *apitest.Instance, channel int64) receiving {
	t.Helper()
	scope := fixture.NewScope(t, in.Env, in.Env.Unique("scope"))
	a := fixture.NewAgent(t, in.Env, fixture.WithScope(scope))
	ctx, db := t.Context(), in.Env.DB
	s := delivery.NewStore(db, channels.NewStore(db), delivery.Options{
		Inboxes: true, SessionRetention: time.Hour, MaxSubscriptionsPerIdentity: 10,
	})
	if err := db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, db.Dialect(), a.ID); err != nil {
			return err
		}
		l, err := s.LockSubscription(ctx, tx, a.ID, channel)
		if err == nil {
			_, _, err = l.Subscribe(ctx, true)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return receiving{in: in, agent: a, session: openSession(t, in, a, nil, 201), channel: channel}
}

type watchPosition struct {
	subscription, start int64
	receivePosition
}

// Require the original subscription and cursor even when neither can deliver.
func (r receiving) fanOutState(t *testing.T) watchPosition {
	t.Helper()
	db := r.in.Env.DB
	p := db.Dialect().Placeholder
	row := watchPosition{receivePosition: r.position(t)}
	var pending int
	//nolint:gosec // Only dialect placeholders are interpolated.
	q := "SELECT id,start_seq,(SELECT COUNT(*) FROM batch_items WHERE session_id=" + p(1) + ") FROM subscriptions WHERE identity_id=" + p(2) + " AND channel_id=" + p(3)
	if err := db.SQL().QueryRowContext(t.Context(), q, sessionRowID(t, r.session), r.agent.ID, r.channel).Scan(&row.subscription, &row.start, &pending); err != nil {
		t.Fatal(db.Describe("read fan-out position", err))
	}
	if !row.seq.Valid || pending != 0 {
		t.Fatalf("denied watch: cursor present=%t, batch items=%d", row.seq.Valid, pending)
	}
	return row
}

// The 192 matching watches fit in one group. This exercises cross-replica
// fan-out within delivery-35's unsaturated slot budget.
func TestWatch_FanOutUnderLoad(t *testing.T) {
	const (
		perIdentity = 16 // Fill exactly the registry cap, even if a default changes.
		total       = 12 * perIdentity
	)
	if handlers.WatchesPerIdentity != perIdentity {
		t.Fatalf("watch cap changed to %d, revisit fan-out coverage", handlers.WatchesPerIdentity)
	}
	left, right := watchReplicas(t, func(c *config.Config) {
		c.MaxSessionsPerIdentity = perIdentity
		c.SessionLease, c.WatchMax = time.Hour, 10*time.Minute
	})
	writer := receiving{in: left, agent: fixture.NewAgent(t, left.Env)}
	writer.channel = fixture.NewChannel(t, left.Env, writer.agent)
	unrelated := fixture.NewAgent(t, right.Env)
	other := receiving{in: right, agent: fixture.NewAgent(t, right.Env)}
	other.channel = other.subscribe(t)
	other.session = openSession(t, right, other.agent, nil, 201)
	readers := make([]receiving, total)
	for i := 0; i < total; i += perIdentity {
		a := fixture.NewAgent(t, right.Env)
		if status, _ := right.Do(t, "PUT", subPath(writer.channel), &a, nil); status != 200 {
			t.Fatalf("subscribe HTTP %d", status)
		}
		for j := range perIdentity {
			readers[i+j] = receiving{in: right, agent: a, session: openSession(t, right, a, nil, 201), channel: writer.channel}
		}
	}

	// Subscribe while readable. Keep the row when the ACL changes. The scoped
	// reader has an explicit grant that cannot override access-01 (access-20).
	denied := receiving{in: right, agent: fixture.NewAgent(t, right.Env), channel: writer.channel}
	if status, _ := right.Do(t, "PUT", subPath(writer.channel), &denied.agent, nil); status != 200 {
		t.Fatalf("subscribe before revoking access: HTTP %d", status)
	}
	denied.session = openSession(t, right, denied.agent, nil, 201)
	scoped := scopedWatchReader(t, right, writer.channel)
	var grants []access.Entry
	grant := func(id int64, perm string) {
		t.Helper()
		e, err := channels.CreationEntry(id, "", []string{perm})
		if err != nil {
			t.Fatal(err)
		}
		grants = append(grants, e)
	}
	grant(writer.agent.ID, "write")
	grant(scoped.agent.ID, "read")
	for i := 0; i < total; i += perIdentity {
		grant(readers[i].agent.ID, "read")
	}
	if err := channels.SetACLForTest(t.Context(), right.Env.DB, writer.channel, grants); err != nil {
		t.Fatal(err)
	}
	beforeDenied, beforeScoped := denied.fanOutState(t), scoped.fanOutState(t)
	controls := [...]receiving{other, denied, scoped}
	const all = int64(total + len(controls))

	// A pair may have just one authentication slot. Stage one arm at a time.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	answers := make(chan observedWatch, total)
	negative := make(chan observedWatch, len(controls))
	held := hook.Count(t, "delivery.watch.held")
	ended := hook.Count(t, "delivery.watch.after_hold")
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	awaitHeld := func(want int64) {
		t.Helper()
		for held() < want {
			select {
			case a := <-answers:
				t.Fatalf("early answer during setup, HTTP %d", a.status)
			case a := <-negative:
				t.Fatalf("early unrelated or denied answer, HTTP %d", a.status)
			case <-ctx.Done():
				t.Fatal("watch setup deadline")
			case <-tick.C:
			}
		}
	}
	for i, r := range readers {
		workers.Go(func() { r.observe(ctx, "timeout=600", answers) })
		awaitHeld(int64(i + 1))
	}
	// Reservation must fail before the extra request can replace a held watch.
	checkWatchBusy(t, right, readers[0].watch(ctx, "timeout=1"))
	for i, r := range controls {
		workers.Go(func() { r.observe(ctx, "timeout=10", negative) })
		awaitHeld(int64(total + i + 1))
	}
	if held() != all || ended() != 0 || right.WatchIdle() || !left.WatchIdle() {
		t.Fatal("watchers were not held on B alone")
	}

	// Release the first closing group when the independent request is on
	// the wire. Do not hold the group until the response arrives.
	probeCtx, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	closing, release := hook.Pause(t, "delivery.watch.before_answer")
	defer release()
	checked := make(chan struct{})
	var probe time.Duration
	workers.Go(func() {
		defer close(checked)
		defer release()
		select {
		case <-closing:
		case <-probeCtx.Done():
			t.Error("no closing group during fan-out")
			return
		}
		var wrote atomic.Bool
		traced := httptrace.WithClientTrace(probeCtx, &httptrace.ClientTrace{
			WroteRequest: func(w httptrace.WroteRequestInfo) {
				if w.Err == nil {
					wrote.Store(true)
					release()
				}
			},
		})
		start := time.Now()
		status, raw, err := right.TryDo(traced, "GET", "/v1/whoami", &unrelated, nil)
		probe = time.Since(start)
		var self api.WhoAmI
		if !wrote.Load() || err != nil || status != 200 || json.Unmarshal(raw, &self) != nil || self.Id != unrelated.ID {
			t.Errorf("whoami during fan-out HTTP %d, sent=%t", status, wrote.Load())
		}
	})
	seq, sent := writer.triggerWatch(t)
	var slowest time.Duration
	for range total {
		select {
		case a := <-answers:
			apitest.CheckShape(t, "watch", a.status, a.raw)
			a.checkWake(t, seq, 1, writer.channel)
			elapsed := a.at.Sub(sent)
			if elapsed < 0 {
				t.Fatal("wake preceded trigger")
			}
			slowest = max(slowest, elapsed)
		case <-probeCtx.Done():
			t.Fatal("missing fan-out wake")
		}
	}
	<-checked
	// All requests overlap. No pool-wide exchange count belongs to one clock.
	t.Logf("wakes=%d slowest=%v whoami=%v", total, slowest, probe)
	for range controls {
		select {
		case a := <-negative:
			// The exact timeout shape proves the control never woke; no
			// ordering against the fan-out's elapsed time (ADR 0007 Decision 2).
			a.checkTimeout(t)
		case <-probeCtx.Done():
			t.Fatal("unrelated or denied watch did not time out")
		}
	}
	if ended() != all || !right.WatchIdle() || !left.WatchIdle() {
		t.Fatal("watch slot leaked after fan-out")
	}
	if denied.fanOutState(t) != beforeDenied || scoped.fanOutState(t) != beforeScoped {
		t.Fatal("denied watch changed subscription or cursor")
	}
}
