package storetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// hasBlockingWaiter reports whether any session of user is currently blocked on
// a lock in Oracle's gv$session.
func (a *oraAdmin) hasBlockingWaiter(ctx context.Context, user string) (bool, error) {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	if !a.p.checked {
		return false, ErrNotChecked
	}
	var n int
	err := a.p.query(ctx,
		"SELECT count(*) FROM gv$session WHERE username = :1 AND blocking_session IS NOT NULL AND status <> 'KILLED'",
		func(r *sql.Rows) error { return r.Scan(&n) },
		strings.ToUpper(user))
	if err != nil {
		if errors.Is(err, ErrNotChecked) {
			return false, err
		}
		return false, DescribeError("storetest: check lock waiter", err)
	}
	return n > 0, nil
}

// WaitForLockWaiter waits until a runtime session of this run is blocked on a
// lock, failing if done completes early (no overlap). On Postgres it polls
// pg_locks (granted = false) for the run's runtime user. On Oracle it polls
// gv$session (blocking_session IS NOT NULL) and returns as soon as a waiter is
// visible or after 1.5s while done remains blocked: Oracle's FOR UPDATE WAIT N
// polls internally and may not hold blocking_session continuously across every
// gv$session sample, while holding past 1.5s on a warmed pool without done
// completing proves the lock wait without risking store.LockWait (5s) expiry.
// A timed-out Oracle poll can drop the shared admin session. RowSourceStats
// rechecks it before starting, but a concurrent drop during measurement
// still fails that measurement. No query is replayed.
func (env *Env) WaitForLockWaiter(t *testing.T, done <-chan error) {
	t.Helper()
	observed, err := waitForLockWaiter(t.Context(), env, done)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("WaitForLockWaiter(%s): observed=%v", env.Engine, observed)
}

// waitForLockWaiter is the testable body of WaitForLockWaiter. observed is true
// when the database's lock view directly reported a blocked runtime session,
// and false when Oracle's 1.5s overlap window elapsed with done still blocked.
func waitForLockWaiter(ctx context.Context, env *Env, done <-chan error) (observed bool, err error) {
	interval := 20 * time.Millisecond
	timeout := 10 * time.Second
	if env.Engine == dialect.Oracle {
		interval = 50 * time.Millisecond
		timeout = 1500 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case derr := <-done:
			return false, fmt.Errorf("second transaction finished before release (no overlap): %w", derr)
		default:
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		pollTimeout := min(500*time.Millisecond, rem)
		pctx, cancel := context.WithTimeout(ctx, pollTimeout)
		blocked, perr := env.hasLockWaiter(pctx)
		cancel()
		if perr != nil {
			// A per-poll deadline expiry on Oracle simply lets the loop check
			// done and exit cleanly at the 1.5s bound without pushing past
			// store.LockWait (5s).
			if env.Engine == dialect.Oracle && errors.Is(pctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
				continue
			}
			return false, fmt.Errorf("WaitForLockWaiter: %w", perr)
		}
		if blocked {
			return true, nil
		}
		select {
		case derr := <-done:
			return false, fmt.Errorf("second transaction finished before release (no overlap): %w", derr)
		case <-time.After(interval):
		}
	}
	if env.Engine == dialect.Oracle {
		select {
		case derr := <-done:
			return false, fmt.Errorf("second transaction finished before release (no overlap): %w", derr)
		default:
			return false, nil
		}
	}
	return false, fmt.Errorf("timed out waiting for a %s runtime session to block on a lock", env.Engine)
}

func (env *Env) hasLockWaiter(ctx context.Context) (bool, error) {
	if env.Engine == dialect.Postgres {
		var n int
		err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT count(*) FROM pg_locks"+
				" WHERE NOT granted"+
				" AND pid IN (SELECT pid FROM pg_stat_activity WHERE datname = current_database() AND usename = current_user)").
			Scan(&n)
		if err != nil {
			return false, env.DB.Describe("storetest: check pg_locks waiter", err)
		}
		return n > 0, nil
	}
	a, ok := env.admin.(*oraAdmin)
	if !ok {
		return false, errors.New("storetest: Oracle env has no Oracle admin")
	}
	blocked, err := a.hasBlockingWaiter(ctx, env.RuntimeUser)
	if errors.Is(err, ErrNotChecked) {
		if cerr := a.CheckIdentity(ctx); cerr != nil {
			return false, cerr
		}
		return a.hasBlockingWaiter(ctx, env.RuntimeUser)
	}
	return blocked, err
}
