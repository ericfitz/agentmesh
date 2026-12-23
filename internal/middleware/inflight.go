package middleware

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

type inflight struct {
	mu     sync.Mutex
	active map[int64]int
	limit  int
}

func (l *inflight) acquire(id int64) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active[id] >= l.limit {
		return nil, false
	}
	l.active[id]++
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.active[id]--
		if l.active[id] == 0 {
			delete(l.active, id)
		}
	}, true
}

type inflightKey struct{}

// A request runs its authorization and transactions synchronously. A signed
// token request records a JTI and then issues a token under the same slot.
type admission struct {
	limiter *inflight
	id      int64
	release func()
}

func (a *admission) enter(id int64) bool {
	if a.release != nil {
		return a.id == id
	}
	release, ok := a.limiter.acquire(id)
	if ok {
		a.id = id
		a.release = release
	}
	return ok
}

// leave and the middleware defer run on the same request goroutine.
// Clearing the release prevents a second decrement at handler return.
func (a *admission) leave() {
	if a.release != nil {
		a.release()
		a.release = nil
	}
}

// ReleaseWatch returns only a watch's admission after arming commits.
// The separate registry reservation remains held until the watch ends.
func ReleaseWatch(ctx context.Context) {
	op := OpFrom(ctx)
	if op == nil || op.ID != "watch" || op.OAuth {
		return
	}
	if a, ok := ctx.Value(inflightKey{}).(*admission); ok {
		a.leave()
	}
}

// AcquireClient admits a verified OAuth client before it starts a locking
// transaction. InFlight owns the slot until the handler returns.
func AcquireClient(ctx context.Context, id int64) bool {
	a, ok := ctx.Value(inflightKey{}).(*admission)
	op := OpFrom(ctx)
	return ok && op != nil && op.OAuth && a.enter(id)
}

// InFlight bounds concurrent requests per authenticated caller for operations
// that can wait on the caller's identity row or run bounded history reads
// (ADR 0005 Decisions 55 and 59). The configured lookup count is half the
// request pool, rounded down.
func InFlight(authLookups int) func(http.Handler) http.Handler {
	l := &inflight{active: make(map[int64]int), limit: max(1, min(2, authLookups))}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if op := OpFrom(ctx); op != nil && opmeta.InFlightLimited(op.ID) {
				a := admission{limiter: l}
				defer a.leave()
				if op.OAuth || op.ID == "watch" {
					r = r.WithContext(context.WithValue(ctx, inflightKey{}, &a))
				}
				if !op.OAuth {
					p, ok := access.PrincipalFrom(ctx)
					if !ok {
						problem.Write(w, r, problem.New(problem.Unauthenticated, "Authentication required."))
						return
					}
					if !a.enter(p.IdentityID()) {
						problem.Write(w, r, rateLimited(time.Second))
						return
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}
