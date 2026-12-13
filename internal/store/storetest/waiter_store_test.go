//go:build store

package storetest

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

func TestWaitForLockWaiter(t *testing.T) {
	EachEngine(t, func(t *testing.T, env *Env) {
		ctx := t.Context()
		d := env.DB.Dialect()

		// Negative case: when done completes before a lock wait, waitForLockWaiter
		// returns an error immediately instead of hanging.
		earlyDone := make(chan error, 1)
		earlyDone <- nil
		if _, err := waitForLockWaiter(ctx, env, earlyDone); err == nil || !strings.Contains(err.Error(), "no overlap") {
			t.Fatalf("early completion: err = %v, want no-overlap error", err)
		}

		// Positive case: tx1 holds a lock on an identity row while tx2 on a
		// second pool blocks on the same row.
		id := SeedIdentity(t, env, env.Unique("wfw"), access.Agent, false)
		pool2 := env.SecondPool(t)
		if err := pool2.SQL().PingContext(ctx); err != nil {
			t.Fatalf("warm pool2: %v", env.DB.Describe("warm pool2", err))
		}

		setup, suffix, reset, err := d.ForUpdate(10 * time.Second)
		if err != nil {
			t.Fatalf("ForUpdate: %v", err)
		}
		tx1, err := env.DB.SQL().BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin tx1: %v", err)
		}
		defer func() { _ = tx1.Rollback() }()
		if setup != "" {
			if _, err := tx1.ExecContext(ctx, setup); err != nil {
				t.Fatalf("tx1 setup: %v", err)
			}
		}
		var got int64
		if err := tx1.QueryRowContext(ctx, "SELECT id FROM identities WHERE id = "+d.Placeholder(1)+suffix, id).Scan(&got); err != nil {
			t.Fatalf("tx1 lock: %v", env.DB.Describe("tx1 lock", err))
		}
		if reset != "" {
			if _, err := tx1.ExecContext(ctx, reset); err != nil {
				t.Fatalf("tx1 reset: %v", err)
			}
		}

		done := make(chan error, 1)
		go func() {
			done <- pool2.InTx(ctx, func(tx2 *sql.Tx) error {
				if setup != "" {
					if _, err := tx2.ExecContext(ctx, setup); err != nil {
						return err
					}
				}
				var id2 int64
				if err := tx2.QueryRowContext(ctx, "SELECT id FROM identities WHERE id = "+d.Placeholder(1)+suffix, id).Scan(&id2); err != nil {
					return err
				}
				if reset != "" {
					if _, err := tx2.ExecContext(ctx, reset); err != nil {
						return err
					}
				}
				return nil
			})
		}()

		observed, err := waitForLockWaiter(ctx, env, done)
		if err != nil {
			t.Fatalf("waitForLockWaiter: %v", err)
		}
		if env.Engine == dialect.Postgres && !observed {
			t.Errorf("Postgres WaitForLockWaiter: observed = false, want true")
		}
		t.Logf("WaitForLockWaiter(%s): observed=%v", env.Engine, observed)

		if err := tx1.Commit(); err != nil {
			t.Fatalf("tx1 commit: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("tx2 after commit: %v", env.DB.Describe("tx2", err))
		}
	})
}
