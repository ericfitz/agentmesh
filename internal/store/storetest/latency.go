package storetest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// MaxRoundTrip is the highest measured database round trip a timed store test
// accepts before failing as an unfit environment (ADR 0005, Decision 53).
const MaxRoundTrip = 100 * time.Millisecond

const roundTripSamples = 9

var errUnfitEnvironment = errors.New("environment unfit")

// ExchangeCounter counts write-to-read turns across every socket it wraps.
// Pass Wrap to store.OpenForTest or store.SetDialWrapForTest. It observes only
// byte-count transitions (one or more positive writes followed by the first
// positive read on that socket); it never reads, copies, retains or logs socket
// buffer contents. The zero value is ready to use.
type ExchangeCounter struct {
	total atomic.Int64
}

// Count returns the total number of completed write-to-read exchanges across
// all wrapped sockets so far.
func (ec *ExchangeCounter) Count() int64 { return ec.total.Load() }

// Wrap returns c wrapped to count write-to-read exchanges into ec.
func (ec *ExchangeCounter) Wrap(c net.Conn) net.Conn {
	return &countingConn{Conn: c, total: &ec.total}
}

type countingConn struct {
	net.Conn
	total   *atomic.Int64
	written atomic.Bool
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.written.Store(true)
	}
	return n, err
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.written.Swap(false) {
		c.total.Add(1)
	}
	return n, err
}

// RoundTrip measures the database round trip once per Env per package run: one
// warm-up ping followed by nine timed pings on an idle pinned connection,
// returning the minimum. Call before saturating env.DB's pool (a first call
// while the pool is saturated waits up to 15 s and then fails); later calls in
// the same package return the cached value without touching the pool. A
// uniformly slow server can inflate the minimum only by the cost of an empty
// ping, bounded by MaxRoundTrip.
//
// Fails the test immediately on a ping error or if the measured round trip
// exceeds MaxRoundTrip (100 ms, environment unfit; ADR 0005, Decision 53).
func (env *Env) RoundTrip(t *testing.T) time.Duration {
	t.Helper()
	env.rttOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		conn, err := env.DB.SQL().Conn(ctx)
		if err != nil {
			env.rttErr = env.DB.Describe("round trip conn", err)
			return
		}
		defer func() { _ = conn.Close() }()
		rtt, err := measureRoundTrip(ctx, func(ctx context.Context) (time.Duration, error) {
			start := time.Now()
			err := conn.PingContext(ctx)
			return time.Since(start), err
		})
		if err != nil {
			if errors.Is(err, errUnfitEnvironment) {
				env.rttErr = err
			} else {
				env.rttErr = env.DB.Describe("round trip ping", err)
			}
			return
		}
		env.rtt = rtt
	})
	if env.rttErr != nil {
		t.Fatalf("storetest: %s %v", env.Engine, env.rttErr)
	}
	return env.rtt
}

// CheckLatency asserts an upper timing bound after subtracting measured network
// round-trip time for the exchanges observed on the timed path (ADR 0005,
// Decision 53).
//
// Rules enforced:
//   - Round trip is measured once per Env and must not exceed MaxRoundTrip.
//   - When maxExchanges > 0, observed > maxExchanges fails before subtraction.
//   - When maxExchanges <= 0 or observed == 0, no network time is subtracted.
//   - The largest possible allowance is maxExchanges * MaxRoundTrip (only when
//     the measured round trip is near the 100 ms unfit ceiling).
//   - Over-subtraction clamps at zero.
//   - Only serial exchanges on the timed path belong in observed.
//   - Lower bounds (proving a wait did not return early) must be judged on raw
//     elapsed time, never adjusted through CheckLatency.
func (env *Env) CheckLatency(t *testing.T, label string, elapsed time.Duration, observed, maxExchanges int, limit time.Duration) {
	t.Helper()
	rtt := env.RoundTrip(t)
	adjusted, err := evaluateLatency(rtt, elapsed, observed, maxExchanges, limit)
	t.Logf("latency %s: rtt=%v exchanges=%d/%d raw=%v adjusted=%v limit=%v",
		label, rtt, observed, maxExchanges, elapsed, adjusted, limit)
	if err != nil {
		t.Errorf("latency %s: %v (rtt=%v exchanges=%d/%d raw=%v adjusted=%v limit=%v)",
			label, err, rtt, observed, maxExchanges, elapsed, adjusted, limit)
	}
}

func measureRoundTrip(ctx context.Context, sample func(context.Context) (time.Duration, error)) (time.Duration, error) {
	// Warm-up ping is discarded to exclude one-time connection setup.
	if _, err := sample(ctx); err != nil {
		return 0, err
	}
	var minRTT time.Duration
	for i := range roundTripSamples {
		d, err := sample(ctx)
		if err != nil {
			return 0, err
		}
		if d < 0 {
			return 0, fmt.Errorf("negative round trip sample %v", d)
		}
		if i == 0 || d < minRTT {
			minRTT = d
		}
	}
	if minRTT > MaxRoundTrip {
		return minRTT, fmt.Errorf("%w: measured round trip %v exceeds %v ceiling", errUnfitEnvironment, minRTT, MaxRoundTrip)
	}
	return minRTT, nil
}

func evaluateLatency(rtt, elapsed time.Duration, observed, maxExchanges int, limit time.Duration) (adjusted time.Duration, err error) {
	if elapsed < 0 {
		return 0, fmt.Errorf("invalid elapsed duration %v", elapsed)
	}
	if limit <= 0 {
		return elapsed, fmt.Errorf("invalid latency limit %v", limit)
	}
	if observed < 0 {
		return elapsed, fmt.Errorf("invalid observed exchange count %d", observed)
	}
	if maxExchanges > 0 && observed > maxExchanges {
		return elapsed, fmt.Errorf("%d exchanges exceeds maximum %d", observed, maxExchanges)
	}
	adjusted = elapsed
	if maxExchanges > 0 && observed > 0 {
		if rtt > 0 && time.Duration(observed) > elapsed/rtt {
			adjusted = 0
		} else {
			adjusted = elapsed - time.Duration(observed)*rtt
		}
	}
	if adjusted > limit {
		return adjusted, fmt.Errorf("adjusted %v exceeds limit %v", adjusted, limit)
	}
	return adjusted, nil
}
