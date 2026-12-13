package oauth

import (
	"container/list"
	"math"
	"sync"
	"time"

	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/ratelimit"
)

// Attempts rate-limits failed authentication attempts per (client_id, source
// address) (api-32). Successful attempts never consume tokens; only Fail
// charges a bucket. When clientID is empty or does not match the name grammar
// (glossary-03), the attempt is keyed under the source address alone so
// attacker-chosen strings never expand the key table.
type Attempts struct {
	mu       sync.Mutex
	capacity float64
	rate     float64 // tokens per second
	maxKeys  int
	now      func() time.Time
	keys     map[string]*list.Element
	idle     *list.List
}

type attemptBucket struct {
	key    string
	tokens float64
	at     time.Time
}

// NewAttempts returns a failed-attempt limiter allowing perMinute failures per
// (client_id, source address) key. Panics on non-positive perMinute or nil now.
func NewAttempts(perMinute int, now func() time.Time) *Attempts {
	if perMinute <= 0 || now == nil {
		panic("oauth: NewAttempts needs a positive perMinute and a clock")
	}
	return &Attempts{
		capacity: float64(perMinute),
		rate:     float64(perMinute) / 60,
		maxKeys:  ratelimit.DefaultMaxKeys,
		now:      now,
		keys:     map[string]*list.Element{},
		idle:     list.New(),
	}
}

func attemptKey(clientID, addr string) string {
	if name.ValidComponent(clientID) {
		return "c:" + clientID + "\x00" + addr
	}
	return "a:" + addr
}

// Blocked reports whether (clientID, addr) has exhausted its failed-attempt
// budget, without charging a token.
func (a *Attempts) Blocked(clientID, addr string) (retryAfter time.Duration, blocked bool) {
	key := attemptKey(clientID, addr)
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.keys[key]
	if !ok {
		return 0, false
	}
	a.idle.MoveToFront(e)
	b := e.Value.(*attemptBucket)
	now := a.now()
	if elapsed := now.Sub(b.at).Seconds(); elapsed > 0 {
		b.tokens = math.Min(a.capacity, b.tokens+elapsed*a.rate)
	}
	b.at = now
	if b.tokens >= 1 {
		return 0, false
	}
	secs := math.Max(1, math.Ceil((1-b.tokens)/a.rate))
	return time.Duration(secs) * time.Second, true
}

// Fail records one failed authentication attempt for (clientID, addr).
func (a *Attempts) Fail(clientID, addr string) {
	key := attemptKey(clientID, addr)
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	var b *attemptBucket
	if e, ok := a.keys[key]; ok {
		a.idle.MoveToFront(e)
		b = e.Value.(*attemptBucket)
		if elapsed := now.Sub(b.at).Seconds(); elapsed > 0 {
			b.tokens = math.Min(a.capacity, b.tokens+elapsed*a.rate)
		}
		b.at = now
	} else {
		if a.idle.Len() >= a.maxKeys {
			oldest := a.idle.Back()
			a.idle.Remove(oldest)
			delete(a.keys, oldest.Value.(*attemptBucket).key)
		}
		b = &attemptBucket{key: key, tokens: a.capacity, at: now}
		a.keys[key] = a.idle.PushFront(b)
	}
	b.tokens = math.Max(0, b.tokens-1)
}
