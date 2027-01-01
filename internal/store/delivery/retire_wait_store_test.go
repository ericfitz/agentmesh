//go:build store

package delivery_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Deliberately violate the identity-first rule in a separate transaction.
// Even then the administrator must get a retryable failure, with retirement
// rolled back, and a shorter caller deadline must take precedence.
func TestOnRetire_BlockedSession(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		other, probe := env.SecondPool(t), env.SecondPool(t)
		if err := probe.SQL().PingContext(t.Context()); err != nil {
			t.Fatal(probe.Describe("test: warm probe", err))
		}
		if err := other.SQL().PingContext(t.Context()); err != nil {
			t.Fatal(other.Describe("test: warm pool", err))
		}
		for _, name := range []string{"store", "caller", "inbox", "watch"} {
			t.Run(name, func(t *testing.T) { blockedRetire(t, env, other, probe, name) })
		}
	})
}

func blockedRetire(t *testing.T, env *storetest.Env, other, probe *store.DB, name string) {
	t.Helper()
	db := env.DB
	r := newReceiver(t, env, 1)
	who, dm := r.caller.IdentityID(), inboxOf(t, r)
	seq := r.send(t, 0, nil, "", "keep")
	first := r.receive(t, r.params(1, ""))
	generation, _ := r.watchState(t)
	before := countsForRetire(t, db)
	lockWait, storeLimit, callerWait := 400*time.Millisecond, 900*time.Millisecond, 250*time.Millisecond
	if env.Engine == dialect.Oracle {
		// Oracle WaitForLockWaiter falls back at 1.5s, and WAIT n can end up to
		// ~1s early, so keep callerWait > 1.5s, lockWait >= 3s, and storeLimit 6s.
		lockWait, storeLimit, callerWait = 3*time.Second, 6*time.Second, 2*time.Second
	}
	defer store.SetLockWaitForTest(lockWait)()
	delivery.SetRetireDeadlineForTest(t, storeLimit)
	ctx, cancel := context.WithTimeout(t.Context(), 5*store.LockWait)
	defer cancel()
	blocker, err := db.SQL().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(db.Describe("test: begin blocker", err))
	}
	var wg sync.WaitGroup
	defer func() { cancel(); _ = blocker.Rollback(); wg.Wait() }()
	var id int64
	_, suffix, _, err := db.Dialect().ForUpdate(store.LockWait)
	if err != nil {
		t.Fatal(err)
	}
	//nolint:gosec // Placeholder and lock suffix come from the dialect.
	q := "SELECT id FROM sessions WHERE id=" + db.Dialect().Placeholder(1) + suffix
	var target any = r.session.View.ID()
	switch name {
	case "inbox":
		//nolint:gosec // Dialect placeholder and lock suffix only.
		q = "SELECT id FROM channels WHERE id=" + db.Dialect().Placeholder(1) + suffix
		target = dm
	case "watch":
		//nolint:gosec // Dialect placeholder and lock suffix only.
		q = "SELECT value FROM counters WHERE name=" + db.Dialect().Placeholder(1) + suffix
		target = "watch"
	}
	if err := blocker.QueryRowContext(ctx, q, target).Scan(&id); err != nil {
		t.Fatal(db.Describe("test: lock row without identity", err))
	}
	done := make(chan error, 1)
	var start time.Time
	var elapsed time.Duration // OnRetire alone: its limits do not cover the rollback's round trip
	wg.Go(func() {
		done <- other.InTx(ctx, func(tx *sql.Tx) error {
			if !start.IsZero() {
				return errors.New("retirement retried after blocked session")
			}
			if err := markRetired(ctx, other, tx, who); err != nil {
				return err
			}
			call := ctx
			if name == "caller" {
				var stop context.CancelFunc
				call, stop = context.WithTimeout(ctx, callerWait)
				defer stop()
			}
			start = time.Now()
			err := sessionStore(other, 100).OnRetire(call, tx, who)
			elapsed = time.Since(start)
			return err
		})
	})
	env.WaitForLockWaiter(t, done)
	err = <-done
	total := time.Since(start)
	if ctx.Err() != nil || start.IsZero() || errors.Is(err, store.ErrCommitUnknown) {
		t.Fatalf("retirement failed outside the session wait: %v", err)
	}
	// The set UPDATE has no native wait. The inbox and watch SELECTs do.
	limit := storeLimit
	native := name == "inbox" || name == "watch"
	if native {
		limit = lockWait
	} else if name == "caller" {
		limit = callerWait
	}
	deadline := errors.Is(err, context.DeadlineExceeded)
	if native && (deadline || other.Class(err) != dialect.LockTimeout) || !native && !deadline {
		t.Fatalf("retirement after %v: %v, want a retryable timeout", elapsed, err)
	}
	// Oracle can end a WAIT of whole seconds a fraction of a second early.
	slack := 50 * time.Millisecond
	if native && env.Engine == dialect.Oracle {
		slack = time.Second
	}
	if elapsed < limit-slack || elapsed > limit+store.AbortGrace+2*time.Second {
		t.Fatalf("blocked retirement took %v (%v with its rollback) for limit %v", elapsed, total, limit)
	}
	t.Logf("blocked retirement limit=%v elapsed=%v with rollback=%v class=%v deadline=%t", limit, elapsed, total, other.Class(err), deadline)
	// A new pool must be able to lock the identity immediately, while
	// the original blocker still holds its row.
	if err := probe.InTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT id FROM identities WHERE id="+probe.Dialect().Placeholder(1)+" FOR UPDATE NOWAIT", who).Scan(&id)
	}); err != nil {
		t.Fatal(probe.Describe("test: identity still locked after retirement failure", err))
	}
	if err := blocker.Rollback(); err != nil {
		t.Fatal(db.Describe("test: release blocker", err))
	}
	if got, _ := r.watchState(t); got != generation || countsForRetire(t, db) != before || inboxOf(t, r) != dm {
		t.Fatal("timeout changed generation, counters or inbox")
	}
	again := r.receive(t, r.params(1, ""))
	checkMessages(t, again, seq)
	if again.Token != first.Token {
		t.Fatal("timeout changed pending batch")
	}
	retireDelivery(t, db, who)
	checkRetiredRows(t, db, who, 1)
}
