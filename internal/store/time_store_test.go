//go:build store

package store_test

import (
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// TestTime_BindRoundTrip: every time the slice binds is a UTC value
// truncated to milliseconds in Go. It round-trips through a time column and
// compares as =, >= and < against a value one millisecond later. A value
// with microseconds bound untruncated is stored as the engine stores it; the
// test logs which (rounded or truncated).
func TestTime_BindRoundTrip(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		scratch(t, env, "time_probe",
			"(id bigint PRIMARY KEY, t timestamptz(3) NOT NULL)",
			"(id NUMBER(19) PRIMARY KEY, t TIMESTAMP(3) NOT NULL)")
		d := env.DB.Dialect()
		p := d.Placeholder
		tp := func(n int) string { return d.TimeParam(p(n)) }
		ctx := t.Context()
		want := time.Now().UTC().Truncate(time.Millisecond)
		if _, err := env.DB.SQL().ExecContext(ctx, "INSERT INTO time_probe (id, t) VALUES (1, "+tp(1)+")", want); err != nil { //nolint:gosec // dialect placeholders; values are bound
			t.Fatal(safe(env.DB, err))
		}
		read := func(id int64) time.Time {
			t.Helper()
			var got time.Time
			if err := env.DB.SQL().QueryRowContext(ctx, "SELECT t FROM time_probe WHERE id = "+p(1), id).Scan(&got); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			return got
		}
		if got := read(1); !got.Equal(want) {
			t.Fatalf("read back %v, want %v", got.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
		}
		later := want.Add(time.Millisecond)
		for _, c := range []struct {
			cond string
			arg  time.Time
			want int
		}{
			{"t = " + tp(1), want, 1},
			{"t >= " + tp(1), want, 1},
			{"t < " + tp(1), later, 1},
			{"t = " + tp(1), later, 0},
			{"t >= " + tp(1), later, 0},
			{"t < " + tp(1), want, 0},
		} {
			var n int
			if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM time_probe WHERE id = 1 AND "+c.cond, c.arg).Scan(&n); err != nil { //nolint:gosec // dialect placeholders; values are bound
				t.Fatal(safe(env.DB, err))
			}
			if n != c.want {
				t.Errorf("%s with %v: %d rows, want %d", c.cond, c.arg.Format(time.RFC3339Nano), n, c.want)
			}
		}
		// A bind in another zone (+05:00) stores the same instant, and
		// compares as it.
		zone := want.Add(time.Second).In(time.FixedZone("plus5", 5*3600))
		if _, err := env.DB.SQL().ExecContext(ctx, "INSERT INTO time_probe (id, t) VALUES (2, "+tp(1)+")", zone); err != nil { //nolint:gosec // dialect placeholders; values are bound
			t.Fatal(safe(env.DB, err))
		}
		if got := read(2); !got.Equal(zone) {
			t.Errorf("a +05:00 bind stored %v, want the instant %v", got.Format(time.RFC3339Nano), zone.UTC().Format(time.RFC3339Nano))
		}
		var n int
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT count(*) FROM time_probe WHERE id = 2 AND t = "+tp(1), zone).Scan(&n); err != nil { //nolint:gosec // dialect placeholders; values are bound
			t.Fatal(safe(env.DB, err))
		}
		if n != 1 {
			t.Errorf("t = a +05:00 bind of the stored instant: %d rows, want 1", n)
		}
		// Microseconds bound untruncated: record what the engine stores.
		base := want.Add(2 * time.Millisecond)
		for _, us := range []time.Duration{400 * time.Microsecond, 600 * time.Microsecond} {
			id := int64(us / time.Microsecond)
			if _, err := env.DB.SQL().ExecContext(ctx, "INSERT INTO time_probe (id, t) VALUES ("+p(1)+", "+tp(2)+")", id, base.Add(us)); err != nil { //nolint:gosec // dialect placeholders; values are bound
				t.Fatal(safe(env.DB, err))
			}
			t.Logf("%s: base+%v stored as base%+v", env.Engine, us, read(id).Sub(base))
		}
		how := "truncated"
		if read(600).Sub(base) == time.Millisecond {
			how = "rounded"
		}
		t.Logf("%s: base+600us is stored %s (base+1ms means rounded, base means truncated)", env.Engine, how)
	})
}

// TestStore_Now: the database clock, in UTC, within seconds of the host's.
func TestStore_Now(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		got, err := env.DB.Now(t.Context())
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if d := time.Since(got); d < -5*time.Second || d > 5*time.Second {
			t.Errorf("Now is %v off the host clock", d)
		}
		if got.Location() != time.UTC {
			t.Errorf("Now is in %v, want UTC", got.Location())
		}
		if store.LockWait != 5*time.Second || store.SessionGrace != 5*time.Second {
			t.Errorf("LockWait %v, SessionGrace %v, want 5s each", store.LockWait, store.SessionGrace)
		}
	})
}
