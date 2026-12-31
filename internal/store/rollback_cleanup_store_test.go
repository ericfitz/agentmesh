//go:build store

package store_test

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestRollbackCleanup(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		t.Run("ordinary", func(t *testing.T) { checkRollbackCleanup(t, env, "ordinary") })
		t.Run("serializable", func(t *testing.T) { checkRollbackCleanup(t, env, "serializable") })
		t.Run("transaction", func(t *testing.T) { checkRollbackCleanup(t, env, "transaction") })
		if env.Engine == dialect.Postgres {
			t.Run("past_grace", func(t *testing.T) { checkRollbackCleanup(t, env, "past_grace") })
		}
	})
}

func checkRollbackCleanup(t *testing.T, env *storetest.Env, mode string) {
	ctx := t.Context()
	d := env.DB.Dialect()
	p := d.Placeholder(1)
	held, blocked := env.Unique("held"), env.Unique("blocked")
	for _, name := range []string{held, blocked} {
		if _, err := env.DB.SQL().ExecContext(ctx, "INSERT INTO probe (name) VALUES ("+p+")", name); err != nil {
			t.Fatal(safe(env.DB, err))
		}
	}
	// Only the connection pgx opens to cancel the blocked statement is delayed.
	grace := store.AbortGrace
	delay := 100 * time.Millisecond
	if mode == "past_grace" {
		grace = 200 * time.Millisecond
		defer store.SetGuardGraceForTest(grace)()
		delay = 3 * grace
	}
	waitBeforeCancel := 150 * time.Millisecond
	if env.Engine == dialect.Oracle {
		waitBeforeCancel = 300 * time.Millisecond
	}
	var armed, delayed atomic.Bool
	release := make(chan struct{})
	defer close(release)
	db, err := store.OpenForTest(ctx, env.Config, func(c net.Conn) net.Conn {
		if env.Engine == dialect.Postgres && armed.Swap(false) {
			delayed.Store(true)
			select {
			case <-time.After(delay):
			case <-release:
			}
		}
		return c
	})
	if err != nil {
		t.Fatal(safe(env.DB, err))
	}
	defer func() { _ = db.Close() }()
	blocker, err := env.DB.SQL().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(safe(env.DB, err))
	}
	defer func() { _ = blocker.Rollback() }()
	const update = "UPDATE probe SET name=name WHERE name="
	if _, err := blocker.ExecContext(ctx, update+p, blocked); err != nil {
		t.Fatal(safe(env.DB, err))
	}
	if err := tryLock(ctx, env, held); err != nil {
		t.Fatal(safe(env.DB, err))
	}
	run := db.InTx
	if mode == "serializable" {
		run = db.InSerializableTx
	}
	var start time.Time
	// Cancel the BeginTx context only after the first row is locked.
	txCtx, stop := context.WithCancel(ctx)
	defer stop()
	err = run(txCtx, func(tx *sql.Tx) error {
		if !start.IsZero() {
			return errors.New("unexpected retry")
		}
		if _, err := tx.ExecContext(ctx, update+p, held); err != nil {
			return err
		}
		call := txCtx
		if mode == "transaction" {
			timer := time.AfterFunc(waitBeforeCancel, stop)
			defer timer.Stop()
		} else {
			var cancel context.CancelFunc
			call, cancel = context.WithTimeout(txCtx, waitBeforeCancel)
			defer cancel()
		}
		start = time.Now()
		armed.Store(true)
		_, err := tx.ExecContext(call, update+p, blocked)
		if call.Err() != nil {
			return call.Err()
		}
		return err
	})
	elapsed := time.Since(start)
	if mode == "transaction" {
		// Probe before inspecting or logging the rollback result.
		returned := time.Now()
		probeCtx, cancel := context.WithDeadline(ctx, returned.Add(store.LockWait))
		defer cancel()
		probeErr := tryLock(probeCtx, env, held)
		if env.Engine == dialect.Oracle {
			busy := 0
			for probeErr != nil && db.Class(probeErr) == dialect.LockTimeout && probeCtx.Err() == nil {
				busy++
				time.Sleep(50 * time.Millisecond)
				probeErr = tryLock(probeCtx, env, held)
			}
			release := time.Since(returned)
			t.Logf("Oracle NOWAIT busy=%d release_us=%d", busy, release.Microseconds())
			if release >= store.LockWait {
				t.Fatalf("Oracle lock release took %v, limit %v", release, store.LockWait)
			}
		}
		var attempt interface{ Unwrap() []error }
		rollback := "none"
		if errors.As(err, &attempt) && len(attempt.Unwrap()) >= 2 {
			rollback = db.Class(attempt.Unwrap()[1]).String()
		}
		t.Logf("transaction canceled: not_retried=%t rollback_class=%s", errors.Is(err, store.ErrNotRetried), rollback)
		if !errors.Is(err, context.Canceled) || errors.Is(err, store.ErrCommitUnknown) {
			t.Fatalf("want cancellation, got %v", safe(db, err))
		}
		if probeErr != nil {
			t.Fatal(safe(env.DB, probeErr))
		}
		return
	}
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, store.ErrCommitUnknown) {
		t.Fatalf("want deadline, got %v", safe(db, err))
	}
	if env.Engine == dialect.Postgres && !errors.Is(err, store.ErrNotRetried) {
		t.Fatal("expected failed rollback")
	}
	if delay > grace {
		if !delayed.Load() || elapsed < waitBeforeCancel+grace || elapsed > waitBeforeCancel+grace+time.Second {
			t.Fatalf("cleanup exceeded grace or returned early: %v", elapsed)
		}
		return
	}
	// The blocker still holds the second row. No retry or sleep before NOWAIT.
	if err := tryLock(ctx, env, held); err != nil {
		t.Fatal(safe(env.DB, err))
	}
	if env.Engine == dialect.Postgres && !delayed.Load() {
		t.Fatal("did not exercise the delayed cancellation connection")
	}
}

// tryLock takes the row's lock without waiting from another session, and
// releases it.
func tryLock(ctx context.Context, env *storetest.Env, name string) error {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := env.DB.SQL().BeginTx(cctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var n sql.NullString
	return tx.QueryRowContext(cctx, "SELECT name FROM probe WHERE name = "+env.DB.Dialect().Placeholder(1)+" FOR UPDATE NOWAIT", name).Scan(&n)
}
