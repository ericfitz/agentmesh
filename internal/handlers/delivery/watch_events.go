package delivery

import (
	"context"
	"slices"
	"sync"
	"time"

	delivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/wake"
)

// One event loop per nonempty registry, with one timer for the earliest
// merge window. Poller events contain both current counters; even if the
// poller coalesces two changes, we read the whole intervening seq range.
func (r *Registry) listen(loop *watchLoop, last wake.Event) {
	for loop.ctx.Err() == nil {
		due, next := r.due(loop)
		if len(due) > 0 {
			r.groups(loop.ctx, due, r.answerGroup)
			continue
		}
		var timer <-chan time.Time
		if !next.IsZero() {
			timer = time.After(time.Until(next))
		}
		select {
		case <-loop.ctx.Done():
			return
		case <-timer:
		case current, ok := <-loop.events:
			if !ok {
				r.mu.Lock()
				if r.loop == loop {
					r.stopLocked()
				}
				r.mu.Unlock()
				return
			}
			r.event(loop, last, current)
			// A failed interval ends its affected holds. Later subscribers
			// perform their own full initial check.
			last = current
		}
	}
}

func (r *Registry) due(loop *watchLoop) (ready []*heldWatch, next time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loop != loop {
		return nil, time.Time{}
	}
	now := time.Now()
	for _, w := range r.held {
		if w.due.IsZero() {
			continue
		}
		if !w.due.After(now) {
			ready = append(ready, w)
			w.due = time.Time{}
		} else if next.IsZero() || w.due.Before(next) {
			next = w.due
		}
	}
	return ready, next
}

func (r *Registry) groups(ctx context.Context, ws []*heldWatch, fn func(context.Context, []*heldWatch) error) {
	var wg sync.WaitGroup
	for group := range slices.Chunk(ws, delivery.MaxWatchGroup) {
		wg.Go(func() {
			if err := r.query(ctx, func(read context.Context) error { return fn(read, group) }); err != nil {
				for _, w := range group {
					r.finish(w, result{err: err})
				}
			}
		})
	}
	wg.Wait()
}

func (r *Registry) current(ctx context.Context, ws []*heldWatch) ([]*heldWatch, error) {
	ids := make([]int64, len(ws))
	for i, w := range ws {
		ids[i] = w.query.SessionID
	}
	gens, err := r.store.Generations(ctx, nil, ids)
	if err != nil {
		return nil, err
	}
	live := make([]*heldWatch, 0, len(ws))
	for _, w := range ws {
		if gen, ok := gens[w.query.SessionID]; !ok || gen != w.generation {
			r.finish(w, result{outcome: Replaced})
		} else {
			live = append(live, w)
		}
	}
	return live, nil
}

func watchQueries(ws []*heldWatch) []delivery.WatchQuery {
	queries := make([]delivery.WatchQuery, len(ws))
	for i, w := range ws {
		queries[i] = w.query
	}
	return queries
}

func (r *Registry) event(loop *watchLoop, last, now wake.Event) {
	deadline := time.Now().Add(MergeWindow)
	r.mu.Lock()
	if r.loop != loop {
		r.mu.Unlock()
		return
	}
	held := make([]*heldWatch, 0, len(r.held))
	for _, w := range r.held {
		held = append(held, w)
	}
	r.mu.Unlock()
	var channels []int64
	commit := now.CommitOrder != last.CommitOrder
	if commit {
		err := r.query(loop.ctx, func(read context.Context) error {
			var err error
			channels, err = r.store.ChangedChannels(read, last.CommitOrder, now.CommitOrder)
			return err
		})
		if err != nil {
			for _, w := range held {
				r.finish(w, result{err: err})
			}
			return
		}
	}
	r.groups(loop.ctx, held, func(ctx context.Context, ws []*heldWatch) error {
		if now.Watch != last.Watch {
			live, err := r.current(ctx, ws)
			if err != nil {
				return err
			}
			ws = live
		}
		if !commit || len(ws) == 0 {
			return nil
		}
		// A nil list means the bounded interval query overflowed. Let the
		// exact read decide for every watch; never silently drop a channel.
		if channels != nil {
			if len(channels) == 0 {
				return nil
			}
			ids := make([]int64, len(ws))
			for i, w := range ws {
				ids[i] = w.query.IdentityID
			}
			slices.Sort(ids)
			ids = slices.Compact(ids)
			subscribed, err := r.store.SubscribedIdentities(ctx, ids, channels)
			if err != nil {
				return err
			}
			candidates := make([]*heldWatch, 0, len(ws))
			for _, w := range ws {
				if subscribed[w.query.IdentityID] {
					candidates = append(candidates, w)
				}
			}
			ws = candidates
		}
		if len(ws) == 0 {
			return nil
		}
		pending, err := r.store.HasDeliverable(ctx, nil, watchQueries(ws), channels)
		if err != nil {
			return err
		}
		// The listener completes each event before starting the next.
		// Only the first hit in a window schedules the closing read.
		r.mu.Lock()
		for _, w := range ws {
			id := w.query.SessionID
			if pending[id] && r.held[id] == w && w.due.IsZero() {
				w.due = deadline
			}
		}
		r.mu.Unlock()
		return nil
	})
}

// Build a fresh answer at the end of the window. Recheck generation
// last, including when the watch counter event has not arrived yet.
func (r *Registry) answerGroup(ctx context.Context, ws []*heldWatch) error {
	hook.Reach(ctx, "delivery.watch.before_answer")
	answers, err := r.store.Deliverable(ctx, nil, watchQueries(ws))
	if err != nil {
		return err
	}
	live, err := r.current(ctx, ws)
	if err != nil {
		return err
	}
	for _, w := range live {
		if a, ok := answers[w.query.SessionID]; ok {
			r.finish(w, result{outcome: Wake, wake: a})
		}
	}
	return nil
}
