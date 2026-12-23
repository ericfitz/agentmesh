// Package ratelimit is the in-memory rate limiter of api-30 and api-32 and
// the source address of api-32. Counts live in one replica's memory (api-33).
package ratelimit

import (
	"container/list"
	"math"
	"sync"
	"time"
)

// DefaultMaxKeys bounds a limiter's table of keys.
const DefaultMaxKeys = 100000

// Limiter is a token bucket per key: capacity perMinute, refilled at
// perMinute/60 a second, a new key full. It holds at most maxKeys keys and
// evicts the key idle longest. Callers bound any attacker-chosen part of a
// key before building it.
type Limiter struct {
	mu       sync.Mutex
	capacity float64
	rate     float64 // tokens a second
	maxKeys  int
	now      func() time.Time
	keys     map[string]*list.Element
	idle     *list.List // front: most recently used
}

type bucket struct {
	key    string
	tokens float64
	at     time.Time // when tokens was last refilled
}

// New returns a limiter. perMinute and maxKeys must be positive and now
// non-nil; anything else is a programming error and panics.
func New(perMinute, maxKeys int, now func() time.Time) *Limiter {
	if perMinute <= 0 || maxKeys <= 0 || now == nil {
		panic("ratelimit: New needs a positive perMinute and maxKeys and a clock")
	}
	return &Limiter{
		capacity: float64(perMinute),
		rate:     float64(perMinute) / 60,
		maxKeys:  maxKeys,
		now:      now,
		keys:     map[string]*list.Element{},
		idle:     list.New(),
	}
}

// Allow checks and charges cost against key in one step. When the cost is
// not available nothing is charged and retryAfter is the time until it
// would be, in whole seconds rounded up, at least 1; a cost over the
// capacity is refused with one minute. A cost below 1 is refused.
func (l *Limiter) Allow(key string, cost int) (ok bool, retryAfter time.Duration) {
	if cost < 1 {
		return false, time.Minute
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.refill(key)
	c := float64(cost)
	if c > l.capacity {
		return false, time.Minute
	}
	if b.tokens >= c {
		b.tokens -= c
		return true, 0
	}
	return false, l.wait(c - b.tokens)
}

// Exhausted reports whether key has less than one token left and, if so, the
// time until it has one, as Allow does. It charges nothing and adds no key.
func (l *Limiter) Exhausted(key string) (retryAfter time.Duration, exhausted bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.keys[key]; !ok {
		return 0, false
	}
	b := l.refill(key)
	if b.tokens >= 1 {
		return 0, false
	}
	return l.wait(1 - b.tokens), true
}

// wait is the time until missing tokens are back, in whole seconds rounded up,
// at least 1.
func (l *Limiter) wait(missing float64) time.Duration {
	return time.Duration(math.Max(1, math.Ceil(missing/l.rate))) * time.Second
}

// Charge takes cost from key's bucket without a check: at most the balance,
// leaving it at zero at worst, never below, even for a cost above the
// capacity. It charges bytes already consumed (a read an overflow or a
// deadline ended). A cost below 1 does nothing.
func (l *Limiter) Charge(key string, cost int) {
	if cost < 1 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.refill(key)
	b.tokens = math.Max(0, b.tokens-float64(cost))
}

// refill returns key's bucket (see touch), refilled to now.
func (l *Limiter) refill(key string) *bucket {
	now := l.now()
	b := l.touch(key, now)
	if elapsed := now.Sub(b.at).Seconds(); elapsed > 0 {
		b.tokens = math.Min(l.capacity, b.tokens+elapsed*l.rate)
	}
	b.at = now
	return b
}

// touch returns key's bucket, made full if new, and marks it most recently
// used; adding a key to a full table evicts the key idle longest.
func (l *Limiter) touch(key string, now time.Time) *bucket {
	if e, ok := l.keys[key]; ok {
		l.idle.MoveToFront(e)
		return e.Value.(*bucket)
	}
	if l.idle.Len() >= l.maxKeys {
		oldest := l.idle.Back()
		l.idle.Remove(oldest)
		delete(l.keys, oldest.Value.(*bucket).key)
	}
	b := &bucket{key: key, tokens: l.capacity, at: now}
	l.keys[key] = l.idle.PushFront(b)
	return b
}

// Len returns the number of keys held.
func (l *Limiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.idle.Len()
}
