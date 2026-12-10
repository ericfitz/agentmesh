package ratelimit

import (
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func newClock() *clock               { return &clock{t: time.Unix(1_000_000, 0)} }

func TestLimiter_Bucket(t *testing.T) {
	c := newClock()
	l := New(60, DefaultMaxKeys, c.now)
	for i := range 60 {
		if ok, _ := l.Allow("k", 1); !ok {
			t.Fatalf("call %d refused", i+1)
		}
	}
	if ok, ra := l.Allow("k", 1); ok || ra != time.Second {
		t.Fatalf("61st: ok %v, retry %v; want refused with 1s", ok, ra)
	}
	c.add(time.Second)
	if ok, _ := l.Allow("k", 1); !ok {
		t.Fatal("refused a second later")
	}
	if ok, _ := l.Allow("other", 1); !ok {
		t.Fatal("a new key is not full")
	}
}

func TestLimiter_Cost(t *testing.T) {
	c := newClock()
	l := New(6000, DefaultMaxKeys, c.now) // 100 a second
	if ok, _ := l.Allow("k", 5900); !ok {
		t.Fatal("first charge refused")
	}
	if ok, ra := l.Allow("k", 500); ok || ra != 4*time.Second {
		t.Fatalf("cost 500 with 100 left: ok %v, retry %v; want refused with 4s", ok, ra)
	}
	if ok, ra := l.Allow("k", 100); !ok || ra != 0 {
		t.Fatalf("the refusal was charged: ok %v, retry %v", ok, ra)
	}
	if ok, ra := l.Allow("fresh", 6001); ok || ra != 60*time.Second {
		t.Fatalf("cost over capacity: ok %v, retry %v; want refused with 60s", ok, ra)
	}
	c.add(150 * time.Millisecond) // 15 tokens: 1 short of 16 needs 10 ms, rounded up to 1 s
	if ok, ra := l.Allow("k", 16); ok || ra != time.Second {
		t.Fatalf("rounding: ok %v, retry %v; want refused with 1s", ok, ra)
	}
}

func TestLimiter_Bound(t *testing.T) {
	c := newClock()
	l := New(60, 3, c.now)
	for _, k := range []string{"a", "b", "c", "a", "d"} {
		c.add(time.Millisecond)
		l.Allow(k, 10)
	}
	if l.Len() != 3 {
		t.Fatalf("Len %d, want 3", l.Len())
	}
	// a kept its count: 60 - 20 (+ a refill under one token) leaves 40, so 41 is refused.
	if ok, _ := l.Allow("a", 41); ok {
		t.Error("a lost its count")
	}
	// b is gone: a new b is full, and adding it evicts the idlest (c).
	if ok, _ := l.Allow("b", 60); !ok {
		t.Error("b was kept")
	}
	if l.Len() != 3 {
		t.Fatalf("Len %d after re-adding b", l.Len())
	}
}

func TestLimiter_BadArgs(t *testing.T) {
	for name, f := range map[string]func(){
		"perMinute": func() { New(0, 1, time.Now) },
		"maxKeys":   func() { New(1, 0, time.Now) },
		"now":       func() { New(1, 1, nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			f()
		}()
	}
	l := New(60, 1, time.Now)
	if ok, _ := l.Allow("k", 0); ok {
		t.Error("a cost of 0 passed")
	}
	if l.Len() != 0 {
		t.Error("a refused cost of 0 made a key")
	}
}

func TestLimiter_Charge(t *testing.T) {
	c := newClock()
	l := New(60, DefaultMaxKeys, c.now)
	l.Allow("k", 50)
	l.Charge("k", 20) // 10 left: drained to 0, never below
	if ok, ra := l.Allow("k", 1); ok || ra != time.Second {
		t.Errorf("after a draining charge: ok %v, retry %v; want refused with 1s", ok, ra)
	}
	c.add(time.Second)
	if ok, _ := l.Allow("k", 1); !ok {
		t.Error("the balance went below zero")
	}
	l.Charge("big", 1000) // above capacity: drains a new key to 0
	if ok, _ := l.Allow("big", 1); ok {
		t.Error("a charge above capacity did not drain")
	}
	l.Charge("zero", 0)
	if l.Len() != 2 {
		t.Errorf("a charge of 0 made a key: Len %d", l.Len())
	}
}

func TestLimiter_FractionalWait(t *testing.T) {
	c := newClock()
	l := New(60, DefaultMaxKeys, c.now)
	l.Allow("k", 60)
	c.add(500 * time.Millisecond) // 0.5 left; 2 needs 1.5 s, rounded up to 2
	if ok, ra := l.Allow("k", 2); ok || ra != 2*time.Second {
		t.Errorf("ok %v, retry %v; want refused with 2s", ok, ra)
	}
}
