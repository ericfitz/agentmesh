//go:build store

package storetest

import (
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
)

// TestExchangeCounter_OnePingIsOneExchange verifies on each selected database
// engine that one PingContext on an idle pinned connection produces exactly one
// counted socket exchange, and that Env.RoundTrip caches its measurement.
func TestExchangeCounter_OnePingIsOneExchange(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		ctx := t.Context()
		cfg := env.Config
		cfg.MaxOpenConns, cfg.MaxIdleConns = 1, 1
		var ec ExchangeCounter
		db, err := store.OpenForTest(ctx, cfg, ec.Wrap)
		if err != nil {
			t.Fatal(env.DB.Describe("open counted pool", err))
		}
		t.Cleanup(func() { _ = db.Close() })

		conn, err := db.SQL().Conn(ctx)
		if err != nil {
			t.Fatal(db.Describe("pin conn", err))
		}
		t.Cleanup(func() { _ = conn.Close() })

		// Warm-up ping excludes connection/session setup from the counted window.
		if err := conn.PingContext(ctx); err != nil {
			t.Fatal(db.Describe("warm-up ping", err))
		}

		const pings = 5
		before := ec.Count()
		begun := time.Now()
		for range pings {
			if err := conn.PingContext(ctx); err != nil {
				t.Fatal(db.Describe("counted ping", err))
			}
		}
		elapsed := time.Since(begun)
		observed := int(ec.Count() - before)
		if observed != pings {
			t.Fatalf("%s: %d PingContext calls produced %d exchanges, want %d", env.Engine, pings, observed, pings)
		}

		first := env.RoundTrip(t)
		second := env.RoundTrip(t)
		if first != second {
			t.Fatalf("%s: RoundTrip not cached (%v then %v)", env.Engine, first, second)
		}
		if first <= 0 || first > MaxRoundTrip {
			t.Fatalf("%s: RoundTrip = %v, want (0, %v]", env.Engine, first, MaxRoundTrip)
		}
		env.CheckLatency(t, "five_pings", elapsed, observed, pings, time.Second)
	})
}
