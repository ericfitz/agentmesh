package delivery

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	delivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/wake"
)

func TestRegistry_NoPoller(t *testing.T) {
	r := NewRegistry(nil, &delivery.Store{}, 1)
	if _, err := r.Reserve(1); !errors.Is(err, ErrBusy) {
		t.Fatal("registry without a poller accepted a reservation")
	}
	outcome, wake, err := r.Hold(t.Context(), delivery.WatchQuery{IdentityID: 1, SessionID: 1}, 1, time.Second)
	if err != nil || outcome != Timeout || wake.Highest != 0 || wake.Count != 0 || wake.Capped || len(wake.Channels) != 0 {
		t.Fatal("expected a plain timeout without a poller")
	}
}

func TestWatch_Caps(t *testing.T) {
	r := newRegistry(nil, nil, 1)
	defer r.Stop(t.Context())
	var releases []func()
	for range WatchesPerIdentity - 1 {
		release, err := r.Reserve(9)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	type result struct {
		release func()
		err     error
	}
	out := make(chan result, 2)
	start := make(chan struct{})
	for range 2 {
		go func() { <-start; f, err := r.Reserve(9); out <- result{f, err} }()
	}
	close(start)
	refused := 0
	for range 2 {
		v := <-out
		if errors.Is(v.err, ErrBusy) {
			refused++
			continue
		}
		if v.err != nil {
			t.Fatal(v.err)
		}
		releases = append(releases, v.release)
	}
	if refused != 1 {
		t.Fatalf("two contenders for the last slot: %d refused", refused)
	}
	for _, release := range releases {
		release()
		release()
	}
	r.capacity = 3
	for i := int64(1); i <= 3; i++ {
		release, err := r.Reserve(i)
		if err != nil {
			t.Fatal(err)
		}
		releases[int(i-1)] = release
	}
	if _, err := r.Reserve(4); !errors.Is(err, ErrBusy) {
		t.Fatal("fourth reservation exceeded replica capacity")
	}
	releases[0]()
	releases[0]()
	release, err := r.Reserve(4)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := r.Reserve(5); !errors.Is(err, ErrBusy) {
		t.Fatal("duplicate release freed another watch")
	}
	releases[1]()
	releases[2]()
	r.Stop(t.Context())
	if _, err := r.Reserve(8); !errors.Is(err, ErrBusy) {
		t.Fatal("stopped registry took a reservation")
	}
}

type fakeEvents struct {
	mu       sync.Mutex
	stream   chan wake.Event
	baseline wake.Event
	count    int
}

func (p *fakeEvents) SubscribeFromCurrent() (wake.Event, <-chan wake.Event, func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.count != 0 {
		panic("one poller subscription per held group")
	}
	p.count++
	events := make(chan wake.Event, 1)
	p.stream = events
	return p.baseline, events, func() { p.mu.Lock(); defer p.mu.Unlock(); p.count-- }
}
func (p *fakeEvents) subscriptions() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.count
}
func (p *fakeEvents) drain() {
	p.mu.Lock()
	defer p.mu.Unlock()
	close(p.stream)
}
func (p *fakeEvents) push(e wake.Event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stream <- e
}

type watchCounts struct {
	gen, changes, identities, probes, reads int
}
type fakeWatchStore struct {
	mu           sync.Mutex
	calls        watchCounts
	active, peak int
	overflow     bool
	from         int64
	bindings     int
	ready        bool
	gen          int64
	block        atomic.Bool
}

func (f *fakeWatchStore) stats() (watchCounts, int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.peak, f.active
}
func (f *fakeWatchStore) track(ctx context.Context, n int, counter *int) func() {
	if n < 1 || n > 1000 {
		panic("invalid group width")
	}
	f.mu.Lock()
	*counter++
	f.active++
	f.peak = max(f.peak, f.active)
	f.mu.Unlock()
	if f.block.Load() {
		<-ctx.Done()
	}
	return func() { f.mu.Lock(); f.active--; f.mu.Unlock() }
}
func (f *fakeWatchStore) Generations(ctx context.Context, _ dialect.Queryer, ids []int64) (map[int64]int64, error) {
	defer f.track(ctx, len(ids), &f.calls.gen)()
	f.mu.Lock()
	defer f.mu.Unlock()
	got := map[int64]int64{}
	for _, id := range ids {
		got[id] = f.gen
	}
	return got, ctx.Err()
}
func (f *fakeWatchStore) ChangedChannels(ctx context.Context, from, through int64) ([]int64, error) {
	defer f.track(ctx, 1, &f.calls.changes)()
	f.mu.Lock()
	f.from = from
	f.mu.Unlock()
	if through <= from {
		panic("empty commit interval")
	}
	if f.overflow {
		return nil, ctx.Err()
	}
	return []int64{5}, ctx.Err()
}
func (f *fakeWatchStore) SubscribedIdentities(ctx context.Context, who, _ []int64) (map[int64]bool, error) {
	defer f.track(ctx, len(who), &f.calls.identities)()
	f.mu.Lock()
	f.bindings = len(who)
	f.mu.Unlock()
	result := map[int64]bool{}
	for _, id := range who {
		result[id] = true
	}
	return result, ctx.Err()
}
func (f *fakeWatchStore) HasDeliverable(ctx context.Context, _ dialect.Queryer, ws []delivery.WatchQuery, _ []int64) (map[int64]bool, error) {
	defer f.track(ctx, len(ws), &f.calls.probes)()
	f.mu.Lock()
	defer f.mu.Unlock()
	got := map[int64]bool{}
	if f.ready {
		for _, w := range ws {
			got[w.SessionID] = true
		}
	}
	return got, ctx.Err()
}

func (f *fakeWatchStore) Deliverable(ctx context.Context, _ dialect.Queryer, ws []delivery.WatchQuery) (map[int64]delivery.Wake, error) {
	defer f.track(ctx, len(ws), &f.calls.reads)()
	f.mu.Lock()
	defer f.mu.Unlock()
	got := map[int64]delivery.Wake{}
	if f.ready {
		for _, w := range ws {
			got[w.SessionID] = delivery.Wake{Highest: 81, Count: 1, Channels: []int64{5}}
		}
	}
	return got, ctx.Err()
}

type watchAnswer struct {
	outcome Outcome
	wake    delivery.Wake
	err     error
}

func holdWatch(ctx context.Context, r *Registry, id int64, gen int64, ch chan<- watchAnswer) {
	w := delivery.WatchQuery{IdentityID: id, SessionID: id}
	release, err := r.Reserve(w.IdentityID)
	if err != nil {
		ch <- watchAnswer{err: err}
		return
	}
	defer release()
	outcome, waiting, err := r.Hold(ctx, w, gen, 30*time.Second)
	ch <- watchAnswer{outcome, waiting, err}
}

// The first new message after a long idle period must not rescan from
// seq zero. A group of sessions of the same reader needs one identity.
func TestRegistry_SubscriptionBaseline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakeEvents{baseline: wake.Event{CommitOrder: 9000, Watch: 17}}
		store := &fakeWatchStore{gen: 1}
		r := newRegistry(p, store, 2)
		defer r.Stop(t.Context())
		for i := range 10 {
			release, err := r.Reserve(1)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				defer release()
				q := delivery.WatchQuery{IdentityID: 1, SessionID: int64(i + 1)}
				if _, _, err := r.Hold(t.Context(), q, 1, time.Minute); err != nil {
					t.Error(err)
				}
			}()
		}
		synctest.Wait()
		p.push(wake.Event{CommitOrder: 9001, Watch: 17})
		synctest.Wait()
		store.mu.Lock()
		defer store.mu.Unlock()
		if store.from != 9000 || store.calls.gen != 10 || store.bindings != 1 || store.calls.identities != 1 {
			t.Errorf("first interval from %d, gen checks %d, subscriber calls %d, identity binds %d", store.from, store.calls.gen, store.calls.identities, store.bindings)
		}
	})
}

func TestRegistry_FanOutBound(t *testing.T) {
	for _, n := range []int{2500, WatchesPerReplica} {
		synctest.Test(t, func(t *testing.T) {
			p := &fakeEvents{}
			store := &fakeWatchStore{gen: 1}
			r := newRegistry(p, store, 2)
			defer r.Stop(t.Context())
			answers := make(chan watchAnswer, n)
			for i := range n {
				go holdWatch(t.Context(), r, int64(i+1), 1, answers)
			}
			synctest.Wait()
			counts, _, _ := store.stats()
			if p.subscriptions() != 1 || counts.probes != n || counts.reads != 0 || counts.gen != n || len(answers) != 0 {
				t.Fatalf("initial check: %d subscriptions, %+v, %d complete", p.subscriptions(), counts, len(answers))
			}
			store.mu.Lock()
			store.calls = watchCounts{}
			store.ready = true
			store.mu.Unlock()
			p.push(wake.Event{CommitOrder: 81, Watch: 1})
			synctest.Wait()
			counts, _, _ = store.stats()
			groups := (n + 999) / 1000
			if counts != (watchCounts{gen: groups, changes: 1, identities: groups, probes: groups}) || len(answers) != 0 {
				t.Fatalf("%d holds, event %+v, early=%d", n, counts, len(answers))
			}
			time.Sleep(MergeWindow)
			synctest.Wait()
			counts, peak, _ := store.stats()
			if counts != (watchCounts{gen: 2 * groups, changes: 1, identities: groups, probes: groups, reads: groups}) || peak > 2 || len(answers) != n {
				t.Fatalf("%d holds, final %+v, peak=%d finished=%d", n, counts, peak, len(answers))
			}
			for range n {
				a := <-answers
				if a.outcome != Wake || a.wake.Highest != 81 || a.err != nil {
					t.Fatalf("answer %+v", a)
				}
			}
			if p.subscriptions() != 0 {
				t.Fatal("poller subscription survived final completion")
			}
		})
	}
}

func TestRegistry_InitialHitIsImmediate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakeEvents{}
		store := &fakeWatchStore{gen: 1, ready: true}
		r := newRegistry(p, store, 1)
		defer r.Stop(t.Context())
		answers := make(chan watchAnswer, 1)
		go holdWatch(t.Context(), r, 9, 1, answers)
		synctest.Wait()
		if len(answers) != 1 || (<-answers).outcome != Wake || p.subscriptions() != 0 {
			t.Fatal("already-deliverable message waited for a merge window")
		}
	})
}

func TestRegistry_ListenerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakeEvents{}
		store := &fakeWatchStore{gen: 1}
		r := newRegistry(p, store, 1)
		defer r.Stop(t.Context())
		answers := make(chan watchAnswer, 1)
		go holdWatch(t.Context(), r, 9, 1, answers)
		synctest.Wait()
		store.block.Store(true)
		p.push(wake.Event{CommitOrder: 1})
		synctest.Wait()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if len(answers) != 1 || !errors.Is((<-answers).err, context.DeadlineExceeded) || len(r.slots) != 0 {
			t.Fatal("listener kept a query slot beyond the read deadline")
		}
	})
}

func TestRegistry_ReplacementWins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakeEvents{}
		store := &fakeWatchStore{gen: 2}
		r := newRegistry(p, store, 1)
		defer r.Stop(t.Context())
		answers := make(chan watchAnswer, 2)
		go holdWatch(t.Context(), r, 9, 1, answers)
		synctest.Wait()
		if len(answers) != 1 || (<-answers).outcome != Replaced {
			t.Fatal("a replacement before subscription was missed")
		}
		go holdWatch(t.Context(), r, 9, 2, answers)
		synctest.Wait()
		store.mu.Lock()
		store.ready = true
		store.mu.Unlock()
		p.push(wake.Event{CommitOrder: 80})
		synctest.Wait()
		time.Sleep(MergeWindow / 2)
		// Even without another poll, check the generation before answering.
		store.mu.Lock()
		store.gen = 3
		store.ready = false
		store.mu.Unlock()
		time.Sleep(MergeWindow / 2)
		synctest.Wait()
		if len(answers) != 1 || (<-answers).outcome != Replaced {
			t.Fatal("an older generation answered wake")
		}
		go holdWatch(t.Context(), r, 9, 3, answers)
		synctest.Wait()
		go holdWatch(t.Context(), r, 9, 2, answers)
		synctest.Wait()
		if len(answers) != 1 || (<-answers).outcome != Replaced {
			t.Fatal("late registration displaced the newer watch")
		}
		store.mu.Lock()
		store.ready = true
		store.mu.Unlock()
		p.push(wake.Event{CommitOrder: 81})
		synctest.Wait()
		time.Sleep(MergeWindow)
		synctest.Wait()
		if len(answers) != 1 || (<-answers).outcome != Wake {
			t.Fatal("new generation failed to wake")
		}
	})
}

func TestRegistry_CancelAndStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakeEvents{}
		store := &fakeWatchStore{gen: 1}
		r := newRegistry(p, store, 1)
		defer r.Stop(t.Context())
		answers := make(chan watchAnswer, 2)
		ctx, cancel := context.WithCancel(t.Context())
		go holdWatch(ctx, r, 1, 1, answers)
		synctest.Wait()
		cancel()
		synctest.Wait()
		if len(answers) != 1 || !errors.Is((<-answers).err, context.Canceled) || p.subscriptions() != 0 {
			t.Fatal("client cancellation leaked a watch")
		}
		store.block.Store(true)
		go holdWatch(t.Context(), r, 2, 1, answers)
		synctest.Wait()
		go holdWatch(t.Context(), r, 3, 1, answers)
		synctest.Wait()
		start := time.Now()
		r.Stop(t.Context())
		synctest.Wait()
		_, _, active := store.stats()
		if len(answers) != 2 || time.Since(start) > time.Second || active != 0 || p.subscriptions() != 0 {
			t.Fatal("shutdown did not cancel active and queued reads")
		}
		for range 2 {
			if got := <-answers; got.outcome != Timeout || got.err != nil {
				t.Fatalf("drain answer: %+v", got)
			}
		}
	})
}

func TestRegistry_TimeoutAndDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakeEvents{}
		store := &fakeWatchStore{gen: 1}
		r := newRegistry(p, store, 1)
		defer r.Stop(t.Context())
		answers := make(chan watchAnswer, 1)
		go holdWatch(t.Context(), r, 4, 1, answers)
		synctest.Wait()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if len(answers) != 1 || (<-answers).outcome != Timeout || p.subscriptions() != 0 {
			t.Fatal("timeout leaked a watch")
		}
		go holdWatch(t.Context(), r, 5, 1, answers)
		synctest.Wait()
		p.drain()
		synctest.Wait()
		if len(answers) != 1 || (<-answers).outcome != Timeout || p.subscriptions() != 0 {
			t.Fatal("poller drain leaked a watch")
		}
	})
}

func TestRegistry_OverflowAndAccessLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakeEvents{}
		store := &fakeWatchStore{gen: 1, overflow: true}
		r := newRegistry(p, store, 1)
		defer r.Stop(t.Context())
		answers := make(chan watchAnswer, 1)
		go holdWatch(t.Context(), r, 7, 1, answers)
		synctest.Wait()
		store.mu.Lock()
		store.ready = true
		store.mu.Unlock()
		p.push(wake.Event{CommitOrder: 2000})
		synctest.Wait()
		if got, _, _ := store.stats(); got.identities != 0 || got.probes != 2 || got.reads != 0 {
			t.Fatalf("overflow skipped exact read: %+v", got)
		}
		store.mu.Lock()
		store.ready = false // read access removed inside the merge window
		store.mu.Unlock()
		time.Sleep(MergeWindow)
		synctest.Wait()
		if len(answers) != 0 {
			t.Fatal("stale wake survived loss of read")
		}
		store.mu.Lock()
		store.ready = true
		store.mu.Unlock()
		p.push(wake.Event{CommitOrder: 2040})
		synctest.Wait()
		time.Sleep(MergeWindow / 2)
		p.push(wake.Event{CommitOrder: 2060})
		synctest.Wait()
		time.Sleep(MergeWindow / 2)
		synctest.Wait()
		if len(answers) != 1 || (<-answers).outcome != Wake {
			t.Fatal("a later message extended the first merge window")
		}
	})
}

func TestWatch_QuerySlots(t *testing.T) {
	for _, tc := range []struct{ n, want int }{{0, 1}, {1, 1}, {4, 4}} {
		r := NewRegistry(nil, nil, tc.n)
		if got := cap(r.slots); got != tc.want {
			t.Fatalf("requested %d slots, got %d, want %d", tc.n, got, tc.want)
		}
	}
}
