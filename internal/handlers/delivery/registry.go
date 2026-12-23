package delivery

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	delivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/wake"
)

// Watch limits and the common window for combining wake events.
const (
	WatchesPerIdentity = 16
	WatchesPerReplica  = 4096
	MergeWindow        = 2 * time.Second
)

// ErrBusy is returned before arming when a reservation would exceed a cap.
var ErrBusy = errors.New("watch: server busy")

// Outcome tells the handler whether to answer with a wake, timeout or
// replacement problem.
type Outcome int

// A wake carries data. Timeout and Replaced carry no message summary.
const (
	Wake Outcome = iota
	Timeout
	Replaced
)

type watchEvents interface {
	SubscribeFromCurrent() (wake.Event, <-chan wake.Event, func())
}
type watchStore interface {
	Generations(context.Context, dialect.Queryer, []int64) (map[int64]int64, error)
	HasDeliverable(context.Context, dialect.Queryer, []delivery.WatchQuery, []int64) (map[int64]bool, error)
	Deliverable(context.Context, dialect.Queryer, []delivery.WatchQuery) (map[int64]delivery.Wake, error)
	ChangedChannels(context.Context, int64, int64) ([]int64, error)
	SubscribedIdentities(context.Context, []int64, []int64) (map[int64]bool, error)
}

type result struct {
	outcome Outcome
	wake    delivery.Wake
	err     error
}
type heldWatch struct {
	query      delivery.WatchQuery
	generation int64
	answer     chan result
	cancel     context.CancelFunc
	due        time.Time // protected by Registry.mu
}
type watchLoop struct {
	ctx         context.Context
	cancel      context.CancelFunc
	events      <-chan wake.Event
	unsubscribe func()
}

// Registry shares a poller subscription across all concurrent holds.
// Reservations include the interval before arming; only the caller's
// deferred release returns a slot, including when ArmWatch fails.
type Registry struct {
	poller          watchEvents
	store           watchStore
	slots           chan struct{}
	mu              sync.Mutex
	capacity, total int
	byIdentity      map[int64]int
	held            map[int64]*heldWatch
	loop            *watchLoop
	stopped         bool
	workers         sync.WaitGroup
}

// NewRegistry uses at most querySlots concurrent reads, including the
// initial check between an arm and the first poller event. Startup checks
// can build an app without a poller. Such an app cannot arm a watch.
func NewRegistry(p *wake.Poller, s *delivery.Store, querySlots int) *Registry {
	r := newRegistry(p, s, querySlots)
	r.stopped = p == nil
	return r
}
func newRegistry(p watchEvents, s watchStore, n int) *Registry {
	return &Registry{poller: p, store: s, slots: make(chan struct{}, max(1, n)), capacity: WatchesPerReplica, byIdentity: map[int64]int{}, held: map[int64]*heldWatch{}}
}

// Reserve tests and takes both slots atomically.
func (r *Registry) Reserve(id int64) (func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped || r.total >= r.capacity || r.byIdentity[id] >= WatchesPerIdentity {
		return nil, ErrBusy
	}
	r.total++
	r.byIdentity[id]++
	return sync.OnceFunc(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.total--
		r.byIdentity[id]--
		if r.byIdentity[id] == 0 {
			delete(r.byIdentity, id)
		}
	}), nil
}

// Hold waits in a slot reserved before arming. Subscribe before reading
// current state. A poller publishes changes only, with no initial value.
func (r *Registry) Hold(ctx context.Context, q delivery.WatchQuery, generation int64, timeout time.Duration) (Outcome, delivery.Wake, error) {
	wait, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	hook.Reach(wait, "delivery.watch.before_subscribe")
	// An event already being evaluated may outlive this request.
	q.Filter = slices.Clone(q.Filter)
	if q.After != nil {
		after := *q.After
		q.After = &after
	}
	w := &heldWatch{query: q, generation: generation, answer: make(chan result, 1), cancel: cancel}
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return Timeout, delivery.Wake{}, nil
	}
	if old := r.held[q.SessionID]; old != nil {
		if old.generation >= generation {
			r.mu.Unlock()
			return Replaced, delivery.Wake{}, nil
		}
		old.answer <- result{outcome: Replaced}
		old.cancel()
	}
	if r.loop == nil {
		baseline, stream, unsubscribe := r.poller.SubscribeFromCurrent()
		run, stop := context.WithCancel(context.Background())
		loop := &watchLoop{ctx: run, cancel: stop, events: stream, unsubscribe: unsubscribe}
		r.loop = loop
		r.workers.Go(func() { r.listen(loop, baseline) })
	}
	r.held[q.SessionID] = w
	r.workers.Add(1)
	r.mu.Unlock()
	defer r.workers.Done()

	err := r.query(wait, func(read context.Context) error {
		gens, err := r.store.Generations(read, nil, []int64{q.SessionID})
		if err != nil {
			return err
		}
		if gen, ok := gens[q.SessionID]; !ok || gen != generation {
			r.finish(w, result{outcome: Replaced})
			return nil
		}
		pending, err := r.store.HasDeliverable(read, nil, []delivery.WatchQuery{q}, nil)
		if err != nil {
			return err
		}
		if pending[q.SessionID] {
			// Existing work needs no merge delay. Re-read permissions and
			// generation in this same slot, just as for a later event.
			return r.answerGroup(read, []*heldWatch{w})
		}
		return nil
	})
	if err != nil && wait.Err() == nil {
		r.finish(w, result{err: err})
	}
	hook.Reach(wait, "delivery.watch.held")
	select {
	case answer := <-w.answer:
		return answer.outcome, answer.wake, answer.err
	case <-wait.Done():
		// A concurrent replacement or stop may already own the answer.
		r.finish(w, result{outcome: Timeout, err: ctx.Err()})
		answer := <-w.answer
		return answer.outcome, answer.wake, answer.err
	}
}

// Only the current pointer may answer or detach a session. In particular
// a late read cannot complete a newer generation of the same watch.
func (r *Registry) finish(w *heldWatch, a result) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finishLocked(w, a)
}

func (r *Registry) finishLocked(w *heldWatch, a result) {
	id := w.query.SessionID
	if r.held[id] != w {
		return
	}
	delete(r.held, id)
	w.answer <- a
	w.cancel()
	if len(r.held) == 0 {
		r.loop.cancel()
		r.loop.unsubscribe()
		r.loop = nil
	}
}

func (r *Registry) stopLocked() {
	r.stopped = true
	for _, w := range r.held {
		r.finishLocked(w, result{outcome: Timeout})
	}
}

// Stop drains every held request and refuses all future reservations.
func (r *Registry) Stop(ctx context.Context) {
	r.mu.Lock()
	r.stopLocked()
	r.mu.Unlock()
	done := make(chan struct{})
	go func() { r.workers.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (r *Registry) query(ctx context.Context, fn func(context.Context) error) error {
	select {
	case r.slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-r.slots }()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Start the read budget after obtaining a slot. A blocked driver
	// must not monopolize one for the lifetime of the listener.
	read, cancel := context.WithTimeout(ctx, store.LockWait)
	defer cancel()
	return fn(read)
}
