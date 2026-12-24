//go:build apitest

package delivery

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

type watchAnswer struct {
	status int
	raw    []byte
	err    error
}

func (r receiving) watch(ctx context.Context, query string) watchAnswer {
	path := sessionsPath + "/" + r.session.Id + "/watch?" + query
	status, raw, err := r.in.TryDo(ctx, "GET", path, &r.agent, nil)
	return watchAnswer{status, raw, err}
}

// Presence is part of the contract, including count_capped on a small wake.
func (a watchAnswer) checkWake(t *testing.T, seq int64, count int, channels ...int64) {
	t.Helper()
	var v struct {
		Outcome  string  `json:"outcome"`
		Highest  int64   `json:"highest_seq"`
		Count    int     `json:"count"`
		Capped   *bool   `json:"count_capped"`
		Channels []int64 `json:"channels"`
	}
	if a.err != nil || a.status != 200 || json.Unmarshal(a.raw, &v) != nil {
		t.Fatalf("watch HTTP %d err=%v", a.status, a.err)
	}
	if v.Outcome != "wake" || v.Highest != seq || v.Count != min(count, 100) || v.Capped == nil || *v.Capped != (count >= 100) || !slices.Equal(v.Channels, channels) {
		t.Fatalf("watch outcome=%q highest=%d count=%d capped=%v channels=%v, want seq %d and count %d on %v", v.Outcome, v.Highest, v.Count, v.Capped, v.Channels, seq, count, channels)
	}
}

func (a watchAnswer) checkTimeout(t *testing.T) {
	t.Helper()
	var keys map[string]string
	if a.err != nil || a.status != 200 || json.Unmarshal(a.raw, &keys) != nil || len(keys) != 1 || keys["outcome"] != "timeout" {
		t.Fatalf("expected only timeout, HTTP %d err=%v", a.status, a.err)
	}
}
func (a watchAnswer) checkReplaced(t *testing.T, r receiving) {
	t.Helper()
	if a.err != nil || a.status != 409 {
		t.Fatalf("wanted replaced, HTTP %d err=%v", a.status, a.err)
	}
	if code, retry, _ := r.in.Problem(t, a.raw); code != "replaced" || retry {
		t.Fatalf("code=%q retry=%t", code, retry)
	}
}

func TestRule_delivery_31_Wake(t *testing.T) {
	r := receivingSession(t)
	r.send(t, r.channel, map[string]string{"content": "own"}, "Agentmesh-Session", r.session.Id)
	r.watch(t.Context(), "timeout=1").checkTimeout(t)
	first := r.send(t, r.channel, map[string]string{"content": "sessionless"})
	last := r.send(t, r.channel, map[string]string{"content": "also waiting"})
	r.watch(t.Context(), fmt.Sprintf("after=%d&timeout=5", first)).checkWake(t, last, 1, r.channel)
	// Watching with an explicit floor did not move this session's cursor.
	r.watch(t.Context(), "timeout=5").checkWake(t, last, 2, r.channel)
}

func TestRule_delivery_31_Timeout(t *testing.T) {
	r := receivingSession(t)
	start := time.Now()
	r.watch(t.Context(), "timeout=1").checkTimeout(t)
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Fatalf("one-second watch ended early after %v", elapsed)
	}
}

func TestRule_delivery_31_TimeoutOverMax(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) { c.WatchMax = time.Second })
	a := fixture.NewAgent(t, in.Env)
	r := receiving{in: in, agent: a, session: openSession(t, in, a, nil, 201)}
	bad := r.watch(t.Context(), "timeout=2")
	expectSubProblem(t, in, bad.status, bad.raw, 400, "validation")
	if _, _, errs := in.Problem(t, bad.raw); len(errs) != 1 || errs[0]["member"] != "timeout" {
		t.Fatal("validation must identify timeout")
	}
	r.watch(t.Context(), "timeout=1").checkTimeout(t)
}

func TestRule_delivery_33_PendingBatchNeverWakes(t *testing.T) {
	r := receivingSession(t)
	seq := r.send(t, r.channel, map[string]string{"content": "pending"})
	b := r.batch(t, nil, seq)
	r.watch(t.Context(), "timeout=1").checkTimeout(t)
	if repeated := r.batch(t, nil, seq); *repeated.BatchToken != *b.BatchToken {
		t.Fatal("watch changed pending batch")
	}
}

func TestRule_delivery_34_Filter(t *testing.T) {
	r := receivingSession(t)
	other := r.subscribe(t)
	r.send(t, r.channel, map[string]string{"content": "not selected"})
	q := fmt.Sprintf("channels=%d", other)
	r.watch(t.Context(), q+"&timeout=1").checkTimeout(t)
	seq := r.send(t, other, map[string]string{"content": "selected"})
	r.watch(t.Context(), q+"&timeout=5").checkWake(t, seq, 1, other)
}

func TestRule_access_15_WatchFilter(t *testing.T) {
	r := receivingSession(t)
	another := fixture.NewAgent(t, r.in.Env)
	hidden := fixture.NewChannel(t, r.in.Env, another, []access.Entry{}...)
	before := readAPILease(t, r.in, r.session)
	bad := r.watch(t.Context(), fmt.Sprintf("channels=%d&channels=%d&timeout=1", r.channel, hidden))
	expectSubProblem(t, r.in, bad.status, bad.raw, 404, "not_found")
	if !readAPILease(t, r.in, r.session).Equal(before) {
		t.Fatal("hidden filter renewed the lease")
	}
}

// Wait for the real server to reach a particular state. Never use a sleep
// to guess whether the watch is armed. Later arrivals pass the barrier.
func (r receiving) pauseWatch(t *testing.T, point string) (<-chan watchAnswer, func()) {
	t.Helper()
	return r.armPaused(t.Context(), t, point, 20)
}
func (r receiving) armPaused(parent context.Context, t *testing.T, point string, seconds int) (<-chan watchAnswer, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, time.Duration(seconds+5)*time.Second)
	t.Cleanup(cancel)
	entered, release := hook.Pause(t, point)
	done := make(chan watchAnswer, 1)
	go func() { done <- r.watch(ctx, fmt.Sprintf("timeout=%d", seconds)) }()
	select {
	case <-entered:
	case a := <-done:
		t.Fatalf("watch returned before %s: HTTP %d err=%v", point, a.status, a.err)
	case <-ctx.Done():
		t.Fatal("watch never reached " + point)
	}
	return done, release
}

// A two-connection pool admits one lock-taking request per identity.
// The same caller can touch and close immediately once the arm commits.
func TestWatch_AdmissionThroughArmOnly(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) { c.DBMaxOpenConns = 2; c.DBMaxIdleConns = 2 })
	a := fixture.NewAgent(t, in.Env)
	r := receiving{in: in, agent: a, session: openSession(t, in, a, nil, 201)}
	path := sessionsPath + "/" + r.session.Id
	committed, hold := hook.Pause(t, "delivery.watch.before_hold")
	defer hold()
	answer, arm := r.armPaused(t.Context(), t, "delivery.watch.before_arm", 15)
	defer arm()
	if status, raw := in.Do(t, "POST", path+"/touch", &a, nil); status != 429 {
		t.Fatalf("touch while arming HTTP %d", status)
	} else if code, retry, _ := in.Problem(t, raw); code != "rate_limited" || !retry {
		t.Fatal("expected retryable rate limit during arm")
	}
	arm()
	select {
	case <-committed:
	case a := <-answer:
		t.Fatalf("watch ended before hold HTTP %d", a.status)
	case <-time.After(15 * time.Second):
		t.Fatal("watch did not arm")
	}
	if in.Store.SQL().Stats().InUse != 0 {
		t.Fatal("watch kept a connection after committing")
	}
	if status, _ := in.Do(t, "POST", path+"/touch", &a, nil); status != 200 {
		t.Fatalf("touch after arm HTTP %d", status)
	}
	if status, _ := in.Do(t, "DELETE", path, &a, nil); status != 204 {
		t.Fatalf("close after arm HTTP %d", status)
	}
	hold()
	(<-answer).checkReplaced(t, r)
	if !in.WatchIdle() {
		t.Fatal("closed watch kept its reservation")
	}
}

func TestRule_delivery_32_ReplacedSameReplica(t *testing.T) {
	r := receivingSession(t)
	first, release := r.pauseWatch(t, "delivery.watch.held")
	release()
	r.watch(t.Context(), "timeout=1").checkTimeout(t)
	(<-first).checkReplaced(t, r)
}

func TestRule_delivery_05_CloseEndsWatch(t *testing.T) {
	r := receivingSession(t)
	first, release := r.pauseWatch(t, "delivery.watch.held")
	release()
	if status, _ := r.in.Do(t, "DELETE", sessionsPath+"/"+r.session.Id, &r.agent, nil); status != 204 {
		t.Fatalf("close HTTP %d", status)
	}
	(<-first).checkReplaced(t, r)
}

func TestRule_delivery_33_MergeWindow(t *testing.T) {
	r := receivingSession(t)
	held, release := r.pauseWatch(t, "delivery.watch.held")
	closing, finish := hook.Pause(t, "delivery.watch.before_answer")
	defer finish()
	release()
	started := time.Now()
	r.send(t, r.channel, map[string]string{"content": "first"})
	select {
	case <-closing:
		if time.Since(started) < 2*time.Second {
			t.Fatal("watch closed before the merge window elapsed")
		}
	case <-held:
		t.Fatal("watch ended without a closing read")
	case <-time.After(8 * time.Second):
		t.Fatal("no closing read")
	}
	seq := r.send(t, r.channel, map[string]string{"content": "second"})
	finish()
	(<-held).checkWake(t, seq, 2, r.channel)
}

func TestWatch_ReadsStateAfterSubscribe(t *testing.T) {
	r := receivingSession(t)
	held, release := r.pauseWatch(t, "delivery.watch.before_subscribe")
	seq := r.send(t, r.channel, map[string]string{"content": "while armed"})
	release()
	(<-held).checkWake(t, seq, 1, r.channel)
}

func TestWatch_ReplacedBeforeSubscribe(t *testing.T) {
	r := receivingSession(t)
	first, release := r.pauseWatch(t, "delivery.watch.before_subscribe")
	r.watch(t.Context(), "timeout=1").checkTimeout(t)
	release()
	(<-first).checkReplaced(t, r)
}

func TestWatch_ReplacementBeatsWake(t *testing.T) {
	r := receivingSession(t)
	first, armed := r.pauseWatch(t, "delivery.watch.held")
	closing, release := hook.Pause(t, "delivery.watch.before_answer")
	defer release()
	armed()
	seq := r.send(t, r.channel, map[string]string{"content": "waiting"})
	select {
	case <-closing:
	case <-first:
		t.Fatal("watch ended before its closing read")
	case <-time.After(8 * time.Second):
		t.Fatal("no closing read")
	}
	// Pause the new watch after commit. The old read must observe its
	// generation even if the poller has not published the counter change.
	next, hold := r.pauseWatch(t, "delivery.watch.before_hold")
	defer hold()
	release()
	(<-first).checkReplaced(t, r)
	hold()
	(<-next).checkWake(t, seq, 1, r.channel)
}

func (r receiving) addWaiting(t *testing.T, ch int64, n int) int64 {
	t.Helper()
	first := r.send(t, ch, map[string]string{"content": "unread"})
	fixture.GrowBacklog(t, r.in.Env, r.agent.ID, []delivery.Subscription{{ChannelID: ch}}, first, 1, n)
	return first + int64(n-1)
}

func TestRule_delivery_31_CountCapped(t *testing.T) {
	t.Run("threshold", func(t *testing.T) {
		r := receivingSession(t)
		last := r.addWaiting(t, r.channel, 99)
		r.watch(t.Context(), "timeout=7").checkWake(t, last, 99, r.channel)
		last = r.send(t, r.channel, map[string]string{"content": "one hundred"})
		r.watch(t.Context(), "timeout=7").checkWake(t, last, 100, r.channel)
		last = r.addWaiting(t, r.channel, 50)
		r.watch(t.Context(), "timeout=7").checkWake(t, last, 150, r.channel)
	})
	t.Run("sum", func(t *testing.T) {
		r := receivingSession(t)
		ch := r.subscribe(t)
		r.addWaiting(t, r.channel, 60)
		last := r.addWaiting(t, ch, 60)
		r.watch(t.Context(), "timeout=7").checkWake(t, last, 120, r.channel, ch)
	})
	t.Run("revoked", func(t *testing.T) {
		r := receivingSession(t)
		ch := r.subscribe(t)
		last := r.addWaiting(t, r.channel, 3)
		r.addWaiting(t, ch, 150)
		// Revoke only after detection has found the hidden backlog.
		// The closing read must recompute every field from current access.
		held, release := r.pauseWatch(t, "delivery.watch.before_answer")
		defer release()
		if err := channels.SetACLForTest(t.Context(), r.in.Env.DB, ch, nil); err != nil {
			t.Fatal(err)
		}
		release()
		(<-held).checkWake(t, last, 3, r.channel)
	})
}

func TestWatch_Inbox(t *testing.T) {
	r := receivingSession(t)
	peer := receiving{in: r.in, agent: fixture.NewAgent(t, r.in.Env)}
	seq := peer.send(t, r.agent.InboxID, map[string]string{"content": "inbox wake"})
	r.watch(t.Context(), fmt.Sprintf("channels=%d&timeout=7", r.agent.InboxID)).checkWake(t, seq, 1, r.agent.InboxID)
}

func TestWatch_PrincipalIsCurrent(t *testing.T) {
	r := receivingSession(t)
	acl := func(id int64, perms ...string) access.Entry {
		e, err := channels.CreationEntry(id, "", perms)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	writer := fixture.NewAgent(t, r.in.Env)
	send := receiving{in: r.in, agent: writer}
	write := acl(writer.ID, "write")
	read := acl(r.agent.ID, "read")
	set := func(entries ...access.Entry) {
		if err := channels.SetACLForTest(t.Context(), r.in.Env.DB, r.channel, entries); err != nil {
			t.Fatal(err)
		}
	}
	set(write, read)
	held, release := r.armPaused(t.Context(), t, "delivery.watch.held", 9)
	set(write)
	release()
	hidden := send.send(t, r.channel, map[string]string{"content": "read revoked"})
	(<-held).checkTimeout(t)
	set(write, read)
	high := send.send(t, r.channel, map[string]string{"content": "read restored"})
	r.watch(t.Context(), fmt.Sprintf("after=%d&timeout=7", hidden)).checkWake(t, high, 1, r.channel)
}

func (r receiving) generation(t *testing.T) int64 {
	t.Helper()
	db := r.in.Env.DB
	var gen int64
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT watch_generation FROM sessions WHERE id="+db.Dialect().Placeholder(1), sessionRowID(t, r.session)).Scan(&gen); err != nil {
		t.Fatal(err)
	}
	return gen
}

func TestWatch_AfterCallerRetired(t *testing.T) {
	r := receivingSession(t)
	db := r.in.Env.DB
	d := db.Dialect()
	lease, gen := readAPILease(t, r.in, r.session), r.generation(t)
	held, release := r.pauseWatch(t, "delivery.watch.before_arm")
	if _, err := db.SQL().ExecContext(t.Context(), "UPDATE identities SET retired_at="+d.Now()+" WHERE id="+d.Placeholder(1), r.agent.ID); err != nil {
		t.Fatal(err)
	}
	release()
	a := <-held
	if a.err != nil {
		t.Fatal(a.err)
	}
	expectSubProblem(t, r.in, a.status, a.raw, 401, "unauthenticated")
	if gen != r.generation(t) || !lease.Equal(readAPILease(t, r.in, r.session)) {
		t.Fatal("failed arm changed the session")
	}
	if !r.in.WatchIdle() {
		t.Fatal("failed arm leaked a watch slot")
	}
}

func checkWatchBusy(t *testing.T, in *apitest.Instance, a watchAnswer) {
	t.Helper()
	if a.err != nil || a.status != 503 {
		t.Fatalf("expected a busy watch, HTTP %d err=%v", a.status, a.err)
	}
	var detail struct{ Detail string }
	code, retry, _ := in.Problem(t, a.raw)
	if code != "unavailable" || !retry || json.Unmarshal(a.raw, &detail) != nil || detail.Detail != "server busy" {
		t.Fatalf("busy watch code=%q retry=%t or wrong detail", code, retry)
	}
}

// Each subtest installs a one-shot barrier. Requests outlive their barrier
// and use the parent context, so the first fifteen slots stay occupied.
func TestWatch_Caps(t *testing.T) {
	const sessions = 17
	in := apitest.StartReal(t, func(c *config.Config) { c.MaxSessionsPerIdentity = sessions })
	a := fixture.NewAgent(t, in.Env)
	var r [sessions]receiving
	for i := range r {
		r[i] = receiving{in: in, agent: a, session: openSession(t, in, a, nil, 201)}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	ended := make(chan watchAnswer, sessions-1)
	started := 0
	launch := func(i int) {
		started++
		go func() { ended <- r[i].watch(ctx, "timeout=45") }()
	}
	defer func() {
		cancel()
		for ; started > 0; started-- {
			<-ended
		}
	}()
	wait := func(t *testing.T, arrived <-chan struct{}) {
		t.Helper()
		select {
		case <-arrived:
		case a := <-ended:
			started--
			t.Fatalf("watch returned early, HTTP %d err=%v", a.status, a.err)
		case <-ctx.Done():
			t.Fatal("watch did not reach the barrier")
		}
	}
	for i := range 15 {
		if !t.Run(fmt.Sprintf("occupy_%d", i+1), func(t *testing.T) {
			arrived, release := hook.Pause(t, "delivery.watch.held")
			defer release()
			launch(i)
			wait(t, arrived)
		}) {
			return
		}
	}
	before := r[16].generation(t)
	entered, arm := hook.Pause(t, "delivery.watch.before_arm")
	defer arm()
	held, release := hook.Pause(t, "delivery.watch.held")
	defer release()
	launch(15)
	wait(t, entered)
	// No worker has armed the sixteenth session yet. A check that only
	// increments its counter in Hold lets the other request arm as well.
	rejected := make(chan watchAnswer, 1)
	go func() { rejected <- r[16].watch(ctx, "timeout=5") }()
	select {
	case <-held:
		t.Fatal("a seventeenth session armed while the last slot was reserved")
	case a := <-rejected:
		checkWatchBusy(t, in, a)
	case <-ctx.Done():
		t.Fatal("contender did not return")
	}
	arm()
	wait(t, held)
	release()
	checkWatchBusy(t, in, r[16].watch(ctx, "timeout=5"))
	// Replacing a session at capacity must also fail before the new arm.
	current := r[0].generation(t)
	checkWatchBusy(t, in, r[0].watch(ctx, "timeout=5"))
	if r[0].generation(t) != current {
		t.Fatal("a refused replacement displaced the held watch")
	}
	if before != r[16].generation(t) {
		t.Fatal("refused contender armed")
	}
	select {
	case <-ended:
		started--
		t.Fatal("a held watch ended before the cap check")
	default:
	}
}

// Fill the reservation ledger without opening 4096 sockets. These synthetic
// identities never arm or query the store. The three HTTP requests below use
// other identities and the real runtime pool.
func TestWatch_ReplicaFull(t *testing.T) {
	r := receivingSession(t)
	peer := receiving{in: r.in, agent: fixture.NewAgent(t, r.in.Env)}
	r.in.Client.Timeout = store.LockWait
	gen := r.generation(t)
	lease := readAPILease(t, r.in, r.session)
	if !t.Run("full", func(t *testing.T) {
		for i := range 4096 {
			release, err := r.in.ReserveWatch(1_000_000_000 + int64(i/16))
			if err != nil {
				t.Fatalf("reserve %d: %v", i, err)
			}
			defer release()
		}
		checkWatchBusy(t, r.in, r.watch(t.Context(), "timeout=1"))
		if r.generation(t) != gen || !readAPILease(t, r.in, r.session).Equal(lease) {
			t.Fatal("full registry allowed an arm")
		}
		seq := peer.send(t, r.channel, map[string]string{"content": "while full"})
		r.batch(t, nil, seq)
	}) {
		return
	}
	if !r.in.WatchIdle() {
		t.Fatal("reservation leaked")
	}
}

func shortLeaseSession(t *testing.T) receiving {
	t.Helper()
	in := apitest.StartReal(t, func(c *config.Config) { c.SessionLease = 5 * time.Second })
	a := fixture.NewAgent(t, in.Env)
	r := receiving{in: in, agent: a}
	r.channel = r.subscribe(t)
	r.session = openSession(t, in, a, nil, 201)
	return r
}

func (r receiving) checkWatchLease(t *testing.T, armed time.Time) {
	t.Helper()
	if got := readAPILease(t, r.in, r.session); !got.Equal(armed) {
		t.Fatalf("watch completion changed lease from %v to %v", armed, got)
	}
}

func TestRule_delivery_36_EarlyWakeKeepsLease(t *testing.T) {
	r := shortLeaseSession(t)
	held, release := r.armPaused(t.Context(), t, "delivery.watch.held", 30)
	armed := readAPILease(t, r.in, r.session)
	release()
	seq := r.send(t, r.channel, map[string]string{"content": "wake"})
	(<-held).checkWake(t, seq, 1, r.channel)
	r.checkWatchLease(t, armed)
}

func checkArmedLease(t *testing.T, sendEarly bool) {
	t.Helper()
	r := shortLeaseSession(t)
	// Both sends must commit within the hold: one after it renews the lease.
	held, release := r.armPaused(t.Context(), t, "delivery.watch.held", 20)
	armed := readAPILease(t, r.in, r.session)
	start := time.Now()
	release()
	waitUntil := func(at time.Duration) {
		t.Helper()
		select {
		case <-held:
			t.Fatalf("watch ended before %v", at)
		case <-time.After(time.Until(start.Add(at))):
		}
	}
	ownSend := func() {
		r.send(t, r.channel, map[string]string{"content": "active"}, "Agentmesh-Session", r.session.Id)
	}
	if sendEarly {
		waitUntil(time.Second)
		ownSend()
	}
	waitUntil(10 * time.Second)
	// The harness pool is separate from the HTTP instance's runtime pool.
	db := r.in.Env.DB
	s := delivery.NewStore(db, channels.NewStore(db), delivery.Options{SessionLease: 5 * time.Second, SessionRetention: 24 * time.Hour})
	v, err := s.SessionView(t.Context(), db.SQL(), r.agent.ID, r.session.Id)
	if err != nil || v.State() != access.SessionLive {
		t.Fatalf("session no longer live, err=%v", err)
	}
	if !sendEarly {
		ownSend()
	}
	(<-held).checkTimeout(t)
	r.checkWatchLease(t, armed)
}

func TestRule_delivery_36_ArmedWatchKeepsLease(t *testing.T)      { checkArmedLease(t, false) }
func TestRule_delivery_36_SendDuringWatchKeepsLease(t *testing.T) { checkArmedLease(t, true) }

func TestWatch_EarlyTimeoutOnStop(t *testing.T) {
	for _, point := range []string{"held", "before_hold"} {
		t.Run(point, func(t *testing.T) {
			r := shortLeaseSession(t)
			held, release := r.armPaused(t.Context(), t, "delivery.watch."+point, 15)
			defer release()
			armed := readAPILease(t, r.in, r.session)
			gen := r.generation(t)
			if r.in.Stop == nil || r.in.WatchIdle() {
				t.Fatal("no watch reservation to drain")
			}
			if point == "held" {
				release()
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			r.in.Stop(ctx)
			release()
			select {
			case a := <-held:
				a.checkTimeout(t)
				if ctx.Err() != nil {
					t.Fatal("stop took over one second")
				}
			case <-ctx.Done():
				t.Fatal("stop did not drain watch within one second")
			}
			if !r.in.WatchIdle() {
				t.Fatal("stop left watches or a subscription")
			}
			r.in.Client.Timeout = store.LockWait
			checkWatchBusy(t, r.in, r.watch(t.Context(), "timeout=1"))
			if r.generation(t) != gen || !r.in.WatchIdle() {
				t.Fatal("stopped registry accepted a new arm")
			}
			r.checkWatchLease(t, armed)
		})
	}
}

func TestWatch_ClientGone(t *testing.T) {
	r := shortLeaseSession(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	held, release := r.armPaused(ctx, t, "delivery.watch.held", 15)
	armed := readAPILease(t, r.in, r.session)
	release()
	if r.in.WatchIdle() {
		t.Fatal("no active watch")
	}
	cancel()
	if a := <-held; a.err == nil {
		t.Fatalf("watch returned HTTP %d after cancellation", a.status)
	}
	// The HTTP client may return before the handler releases its slot.
	stop := time.After(3 * time.Second)
	for !r.in.WatchIdle() {
		select {
		case <-stop:
			t.Fatal("client disconnect left a reservation, watch or subscription")
		case <-time.After(10 * time.Millisecond):
		}
	}
	r.checkWatchLease(t, armed)
}

func TestWatch_CounterLockTimeout(t *testing.T) {
	r := receivingSession(t)
	db, ctx := r.in.Env.DB, t.Context()
	lease, gen := readAPILease(t, r.in, r.session), r.generation(t)
	tx, err := db.SQL().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(db.Describe("begin counter hold", err))
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := counters.Bump(ctx, tx, db.Dialect(), counters.Watch, store.LockWait); err != nil {
		t.Fatal(err)
	}
	a := r.watch(ctx, "timeout=10")
	if a.err != nil || a.status != 503 {
		t.Fatalf("blocked watch HTTP %d err=%v", a.status, a.err)
	}
	if code, retry, _ := r.in.Problem(t, a.raw); code != "unavailable" || !retry {
		t.Fatalf("blocked watch code=%q retry=%t", code, retry)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(db.Describe("unlock watch counter", err))
	}
	if gen != r.generation(t) || !lease.Equal(readAPILease(t, r.in, r.session)) || !r.in.WatchIdle() {
		t.Fatal("blocked watch changed the session or kept its reservation")
	}
	r.watch(ctx, "timeout=1").checkTimeout(t)
	if r.generation(t) != gen+1 {
		t.Fatal("retry did not commit exactly one arm")
	}
}

func TestWatch_StoreOutage(t *testing.T) {
	r := receivingSession(t)
	held, release := r.armPaused(t.Context(), t, "delivery.watch.held", 3)
	r.in.Proxy.Stop()
	defer r.in.Proxy.Start()
	deadline := time.After(5 * time.Second)
	release()
	select {
	case a := <-held:
		if a.err != nil {
			t.Fatal(a.err)
		}
		if a.status == 200 {
			a.checkTimeout(t)
		} else if code, retry, _ := r.in.Problem(t, a.raw); a.status != 503 || code != "unavailable" || !retry {
			t.Fatalf("outage HTTP %d code=%q retry=%t", a.status, code, retry)
		}
	case <-deadline:
		t.Fatal("outage watch exceeded timeout + two seconds")
	}
	if !r.in.WatchIdle() {
		t.Fatal("outage left watches or a subscription")
	}
}

func TestWatch_WakesBehindOwnBacklog(t *testing.T) {
	const count = 20
	r := receivingSession(t)
	other := receiving{in: r.in, agent: fixture.NewAgent(t, r.in.Env)}
	first := r.send(t, r.channel, map[string]string{"content": "own"}, "Agentmesh-Session", r.session.Id)
	fixture.GrowBacklog(t, r.in.Env, r.agent.ID, []delivery.Subscription{{ChannelID: r.channel}}, first, 1, 10*count)
	held, release := r.armPaused(t.Context(), t, "delivery.watch.held", 15)
	release()
	b := r.batch(t, map[string]int{"count": count})
	if b.BatchToken == nil {
		t.Fatal("missing token for bounded progress through own messages")
	}
	// Receive must not replace the armed watch. This commit is beyond the
	// five pages of own messages and outside the pending batch.
	seq := other.send(t, r.channel, map[string]string{"content": "waiting"})
	(<-held).checkWake(t, seq, 1, r.channel)
	// A new watch gets the same answer without another poll event.
	r.watch(t.Context(), "timeout=7").checkWake(t, seq, 1, r.channel)
}

// A foreign identity cannot learn whether another session is live or
// lapsed. The owner may learn about a lapse and resume the session.
func TestWatch_SessionVisibility(t *testing.T) {
	r := receivingSession(t)
	other := r
	other.agent = fixture.NewAgent(t, r.in.Env, fixture.WithAdmin())
	gen := r.generation(t)
	for _, offset := range []time.Duration{time.Minute, -time.Minute, -48 * time.Hour} {
		setAPILease(t, r.in, r.session, offset)
		before := readAPILease(t, r.in, r.session)
		a := other.watch(t.Context(), "timeout=1")
		if a.err != nil {
			t.Fatal(a.err)
		}
		expectSubProblem(t, r.in, a.status, a.raw, 404, "not_found")
		if offset < 0 {
			a = r.watch(t.Context(), "timeout=1")
			if a.err != nil {
				t.Fatal(a.err)
			}
			if offset == -time.Minute {
				expectSubProblem(t, r.in, a.status, a.raw, 409, "session_lapsed")
			} else {
				expectSubProblem(t, r.in, a.status, a.raw, 404, "not_found")
			}
		}
		if gen != r.generation(t) || !before.Equal(readAPILease(t, r.in, r.session)) || !r.in.WatchIdle() {
			t.Fatal("refused request changed session or reserved a watch")
		}
	}
}

func TestWatch_LapsedAfterAuthorization(t *testing.T) {
	r := receivingSession(t)
	gen := r.generation(t)
	held, release := r.pauseWatch(t, "delivery.watch.before_arm")
	defer release()
	setAPILease(t, r.in, r.session, -time.Minute)
	before := readAPILease(t, r.in, r.session)
	release()
	a := <-held
	if a.err != nil {
		t.Fatal(a.err)
	}
	expectSubProblem(t, r.in, a.status, a.raw, 409, "session_lapsed")
	if gen != r.generation(t) || !before.Equal(readAPILease(t, r.in, r.session)) || !r.in.WatchIdle() {
		t.Fatal("failed arm revived a session or leaked a watch slot")
	}
}
