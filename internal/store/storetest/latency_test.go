package storetest

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"strings"
	"testing"
	"time"
)

func TestMeasureRoundTrip(t *testing.T) {
	t.Run("discards warm-up and takes minimum of nine", func(t *testing.T) {
		// Warm-up is 10 ms (smaller than every measured sample) to prove it is
		// discarded rather than winning the minimum.
		recorded := []time.Duration{
			10 * time.Millisecond,
			45 * time.Millisecond,
			43 * time.Millisecond,
			41 * time.Millisecond,
			44 * time.Millisecond,
			42 * time.Millisecond,
			46 * time.Millisecond,
			40 * time.Millisecond,
			48 * time.Millisecond,
			42 * time.Millisecond,
		}
		calls := 0
		got, err := measureRoundTrip(t.Context(), func(context.Context) (time.Duration, error) {
			d := recorded[calls]
			calls++
			return d, nil
		})
		if err != nil {
			t.Fatalf("measureRoundTrip: %v", err)
		}
		if calls != 1+roundTripSamples {
			t.Fatalf("calls = %d, want %d", calls, 1+roundTripSamples)
		}
		if got != 40*time.Millisecond {
			t.Fatalf("min = %v, want 40ms", got)
		}
	})

	t.Run("accepts exact ceiling", func(t *testing.T) {
		got, err := measureRoundTrip(t.Context(), func(context.Context) (time.Duration, error) {
			return MaxRoundTrip, nil
		})
		if err != nil {
			t.Fatalf("exact ceiling failed: %v", err)
		}
		if got != MaxRoundTrip {
			t.Fatalf("min = %v, want %v", got, MaxRoundTrip)
		}
	})

	t.Run("refuses over ceiling as unfit environment", func(t *testing.T) {
		_, err := measureRoundTrip(t.Context(), func(context.Context) (time.Duration, error) {
			return MaxRoundTrip + time.Nanosecond, nil
		})
		if !errors.Is(err, errUnfitEnvironment) {
			t.Fatalf("err = %v, want %v", err, errUnfitEnvironment)
		}
	})

	t.Run("propagates warm-up and sample errors", func(t *testing.T) {
		boom := errors.New("ping failed")
		if _, err := measureRoundTrip(t.Context(), func(context.Context) (time.Duration, error) {
			return 0, boom
		}); !errors.Is(err, boom) {
			t.Fatalf("warm-up err = %v, want %v", err, boom)
		}
		calls := 0
		if _, err := measureRoundTrip(t.Context(), func(context.Context) (time.Duration, error) {
			calls++
			if calls == 4 {
				return 0, boom
			}
			return time.Millisecond, nil
		}); !errors.Is(err, boom) {
			t.Fatalf("sample err = %v, want %v", err, boom)
		}
		if calls != 4 {
			t.Fatalf("calls = %d, want 4 (stop immediately on error)", calls)
		}
	})

	t.Run("rejects negative sample", func(t *testing.T) {
		calls := 0
		_, err := measureRoundTrip(t.Context(), func(context.Context) (time.Duration, error) {
			calls++
			if calls == 2 {
				return -time.Millisecond, nil
			}
			return time.Millisecond, nil
		})
		if err == nil || !strings.Contains(err.Error(), "negative") {
			t.Fatalf("err = %v, want negative duration error", err)
		}
	})
}

func TestEvaluateLatency(t *testing.T) {
	t.Run("subtracts observed exchanges within max", func(t *testing.T) {
		// 2.665 s raw over 42 ms RTT with 59 exchanges -> 187 ms adjusted (< 2 s).
		adj, err := evaluateLatency(42*time.Millisecond, 2665*time.Millisecond, 59, 65, 2*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := 2665*time.Millisecond - 59*42*time.Millisecond
		if adj != want {
			t.Fatalf("adjusted = %v, want %v", adj, want)
		}
	})

	t.Run("fails when adjusted exceeds limit", func(t *testing.T) {
		adj, err := evaluateLatency(42*time.Millisecond, 3*time.Second, 10, 65, 2*time.Second)
		if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
			t.Fatalf("err = %v, want limit exceeded", err)
		}
		if want := 3*time.Second - 420*time.Millisecond; adj != want {
			t.Fatalf("adjusted = %v, want %v", adj, want)
		}
	})

	t.Run("fails on observed above max before any subtraction", func(t *testing.T) {
		// Even though subtracting 66*42ms would leave < 2s, exceeding max must fail
		// and return the unadjusted elapsed time.
		raw := 2665 * time.Millisecond
		adj, err := evaluateLatency(42*time.Millisecond, raw, 66, 65, 2*time.Second)
		if err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
			t.Fatalf("err = %v, want max exchanges error", err)
		}
		if adj != raw {
			t.Fatalf("adjusted = %v, want unadjusted %v", adj, raw)
		}
	})

	t.Run("no exchange count gets zero adjustment", func(t *testing.T) {
		raw := 600 * time.Millisecond
		adj, err := evaluateLatency(42*time.Millisecond, raw, 10, 0, 500*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
			t.Fatalf("maxExchanges=0: err = %v, want limit exceeded", err)
		}
		if adj != raw {
			t.Fatalf("maxExchanges=0: adjusted = %v, want raw %v", adj, raw)
		}

		adj, err = evaluateLatency(42*time.Millisecond, raw, 0, 5, 500*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
			t.Fatalf("observed=0: err = %v, want limit exceeded", err)
		}
		if adj != raw {
			t.Fatalf("observed=0: adjusted = %v, want raw %v", adj, raw)
		}

		adj, err = evaluateLatency(42*time.Millisecond, 400*time.Millisecond, 0, 0, 500*time.Millisecond)
		if err != nil || adj != 400*time.Millisecond {
			t.Fatalf("within limit with no count: adj=%v err=%v", adj, err)
		}
	})

	t.Run("over-subtraction clamps at zero without overflow", func(t *testing.T) {
		adj, err := evaluateLatency(50*time.Millisecond, 80*time.Millisecond, 2, 4, 500*time.Millisecond)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if adj != 0 {
			t.Fatalf("adjusted = %v, want 0", adj)
		}

		adj, err = evaluateLatency(100*time.Millisecond, time.Second, math.MaxInt, math.MaxInt, 2*time.Second)
		if err != nil {
			t.Fatalf("large observed overflowed: %v", err)
		}
		if adj != 0 {
			t.Fatalf("large observed adjusted = %v, want 0", adj)
		}

		// Exact division boundary must not clamp prematurely: 10ms - 2*4ms = 2ms.
		adj, err = evaluateLatency(4*time.Millisecond, 10*time.Millisecond, 2, 4, 500*time.Millisecond)
		if err != nil || adj != 2*time.Millisecond {
			t.Fatalf("exact quotient boundary: adj=%v err=%v, want 2ms nil", adj, err)
		}
	})

	t.Run("refuses invalid inputs", func(t *testing.T) {
		if _, err := evaluateLatency(time.Millisecond, -time.Millisecond, 1, 2, 500*time.Millisecond); err == nil {
			t.Fatal("negative elapsed accepted")
		}
		if _, err := evaluateLatency(time.Millisecond, 100*time.Millisecond, -1, 2, 500*time.Millisecond); err == nil {
			t.Fatal("negative observed accepted")
		}
		if _, err := evaluateLatency(time.Millisecond, 100*time.Millisecond, 1, 2, 0); err == nil {
			t.Fatal("zero limit accepted")
		}
	})
}

func TestExchangeCounter(t *testing.T) {
	var ec ExchangeCounter
	c1, s1 := net.Pipe()
	t.Cleanup(func() { _ = c1.Close(); _ = s1.Close() })
	w1 := ec.Wrap(c1)

	// Multiple writes followed by multiple reads count as one exchange.
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 4)
		if _, err := io.ReadFull(s1, buf); err != nil {
			done <- err
			return
		}
		if _, err := s1.Write([]byte("r1")); err != nil {
			done <- err
			return
		}
		if _, err := s1.Write([]byte("r2")); err != nil {
			done <- err
			return
		}
		done <- nil
	}()

	if _, err := w1.Write([]byte("w1")); err != nil {
		t.Fatal(err)
	}
	if _, err := w1.Write([]byte("w2")); err != nil {
		t.Fatal(err)
	}
	if ec.Count() != 0 {
		t.Fatalf("after writes only: count = %d, want 0", ec.Count())
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(w1, reply); err != nil {
		t.Fatal(err)
	}
	if ec.Count() != 1 {
		t.Fatalf("after first read: count = %d, want 1", ec.Count())
	}
	if _, err := io.ReadFull(w1, reply); err != nil {
		t.Fatal(err)
	}
	if ec.Count() != 1 {
		t.Fatalf("after second read without write: count = %d, want 1", ec.Count())
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// Independent socket wrapped by the same counter maintains its own turn state.
	c2, s2 := net.Pipe()
	t.Cleanup(func() { _ = c2.Close(); _ = s2.Close() })
	w2 := ec.Wrap(c2)

	// Server-initiated read on w2 without a prior write on w2 does not count.
	go func() { _, _ = s2.Write([]byte("hi")) }()
	if _, err := io.ReadFull(w2, reply); err != nil {
		t.Fatal(err)
	}
	if ec.Count() != 1 {
		t.Fatalf("unsolicited read on socket 2: count = %d, want 1", ec.Count())
	}

	// A write then read on w2 increments the shared total to 2.
	go func() {
		b := make([]byte, 1)
		if _, err := io.ReadFull(s2, b); err == nil {
			_, _ = s2.Write([]byte("x"))
		}
	}()
	if _, err := w2.Write([]byte("q")); err != nil {
		t.Fatal(err)
	}
	one := make([]byte, 1)
	if _, err := io.ReadFull(w2, one); err != nil {
		t.Fatal(err)
	}
	if ec.Count() != 2 {
		t.Fatalf("after socket 2 turn: count = %d, want 2", ec.Count())
	}

	// Zero-byte read (EOF) after a write does not count an exchange.
	go func() {
		b := make([]byte, 1)
		_, _ = io.ReadFull(s2, b)
		_ = s2.Close()
	}()
	if _, err := w2.Write([]byte("z")); err != nil {
		t.Fatal(err)
	}
	if n, err := w2.Read(one); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("eof read = %d, %v; want 0, EOF", n, err)
	}
	if ec.Count() != 2 {
		t.Fatalf("after EOF read: count = %d, want 2", ec.Count())
	}
}
