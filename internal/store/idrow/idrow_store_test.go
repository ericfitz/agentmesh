//go:build store

package idrow

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

type loggedStmt struct {
	query string
	args  []any
}

type recordingTx struct {
	*sql.Tx
	mu   sync.Mutex
	logs []loggedStmt
}

func (r *recordingTx) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	r.mu.Lock()
	r.logs = append(r.logs, loggedStmt{query: q, args: append([]any(nil), args...)})
	r.mu.Unlock()
	return r.Tx.ExecContext(ctx, q, args...)
}

func (r *recordingTx) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	r.mu.Lock()
	r.logs = append(r.logs, loggedStmt{query: q, args: append([]any(nil), args...)})
	r.mu.Unlock()
	return r.Tx.QueryContext(ctx, q, args...)
}

func (r *recordingTx) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	r.mu.Lock()
	r.logs = append(r.logs, loggedStmt{query: q, args: append([]any(nil), args...)})
	r.mu.Unlock()
	return r.Tx.QueryRowContext(ctx, q, args...)
}

func TestIdrow_ViewAndViewByName(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		name := env.Unique("idv")
		id := storetest.SeedIdentity(t, env, name, access.Agent, false)

		got, err := View(ctx, env.DB.SQL(), d, id)
		if err != nil {
			t.Fatalf("View(%d): %v", id, err)
		}
		if _, scoped := got.ScopeID(); got.ID() != id || got.Name() != name || got.Kind() != access.Agent || got.Admin() || scoped || got.Retired() {
			t.Fatalf("View(%d) = %+v, unexpected fields", id, got)
		}

		byName, err := ViewByName(ctx, env.DB.SQL(), d, name)
		if err != nil {
			t.Fatalf("ViewByName(%q): %v", name, err)
		}
		if byName != got {
			t.Fatalf("ViewByName = %+v, want %+v", byName, got)
		}

		if _, err := View(ctx, env.DB.SQL(), d, 999999999); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("View(missing) = %v, want ports.ErrNotFound", err)
		}
		if _, err := View(ctx, env.DB.SQL(), d, 0); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("View(0) = %v, want ports.ErrNotFound", err)
		}
		if _, err := ViewByName(ctx, env.DB.SQL(), d, env.Unique("missing")); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("ViewByName(missing) = %v, want ports.ErrNotFound", err)
		}
		if _, err := ViewByName(ctx, env.DB.SQL(), d, "a\x00b"); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("ViewByName(NUL) = %v, want ports.ErrNotFound", err)
		}
		if _, err := ViewByName(ctx, env.DB.SQL(), d, ""); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("ViewByName(empty) = %v, want ports.ErrNotFound", err)
		}
	})
}

func TestIdrow_LockLive(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		liveName := env.Unique("idlive")
		liveID := storetest.SeedIdentity(t, env, liveName, access.Agent, false)
		retName := env.Unique("idret")
		retID := storetest.SeedIdentity(t, env, retName, access.Agent, false)

		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+d.Placeholder(1), retID) //nolint:gosec // dialect text only; id is bound
			return err
		}); err != nil {
			t.Fatalf("retire seed: %v", env.DB.Describe("retire", err))
		}

		// Live row returned.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			v, err := LockLive(ctx, tx, d, liveID)
			if err != nil {
				return err
			}
			if v.ID() != liveID || v.Name() != liveName || v.Retired() {
				t.Fatalf("LockLive = %+v, want live id %d", v, liveID)
			}
			return nil
		}); err != nil {
			t.Fatalf("LockLive(live): %v", err)
		}

		// Retired row answers ports.ErrRetired, while Lock returns it with Retired: true.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := LockLive(ctx, tx, d, retID); !errors.Is(err, ports.ErrRetired) {
				t.Errorf("LockLive(retired) = %v, want ports.ErrRetired", err)
			}
			v, err := Lock(ctx, tx, d, retID)
			if err != nil {
				return err
			}
			if !v.Retired() || v.ID() != retID {
				t.Errorf("Lock(retired) = %+v, want Retired=true", v)
			}
			return nil
		}); err != nil {
			t.Fatalf("Lock(retired): %v", err)
		}

		// Missing row answers ports.ErrNotFound.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := LockLive(ctx, tx, d, 999999999); !errors.Is(err, ports.ErrNotFound) {
				t.Errorf("LockLive(missing) = %v, want ports.ErrNotFound", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("LockLive(missing): %v", err)
		}

		// Held row makes a second pool's LockLive wait and return LockTimeout.
		lockWait := 300 * time.Millisecond
		if env.Engine == dialect.Oracle {
			lockWait = time.Second
		}
		defer store.SetLockWaitForTest(lockWait)()
		pool2 := env.SecondPool(t)
		tx1, err := env.DB.SQL().BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin tx1: %v", err)
		}
		defer func() { _ = tx1.Rollback() }()
		if _, err := LockLive(ctx, tx1, d, liveID); err != nil {
			t.Fatalf("tx1 LockLive: %v", err)
		}

		err2 := pool2.InTx(ctx, func(tx2 *sql.Tx) error {
			_, err := LockLive(ctx, tx2, d, liveID)
			return err
		})
		if err2 == nil || env.DB.Class(err2) != dialect.LockTimeout {
			t.Fatalf("tx2 LockLive while held = %v (class %v), want LockTimeout", err2, env.DB.Class(err2))
		}
	})
}

func TestIdrow_LockAllOrder(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		d := env.DB.Dialect()
		id1 := storetest.SeedIdentity(t, env, env.Unique("la1"), access.Agent, false)
		id2 := storetest.SeedIdentity(t, env, env.Unique("la2"), access.Agent, false)
		id3 := storetest.SeedIdentity(t, env, env.Unique("la3"), access.Agent, false)

		// Verify statement log: three single-row statements in ascending id order.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			rec := &recordingTx{Tx: tx}
			got, err := lockAll(ctx, rec, d, id3, id1, id2, id1, 999999999)
			if err != nil {
				return err
			}
			if len(got) != 3 {
				t.Fatalf("LockAll returned %d rows, want 3 (missing id omitted)", len(got))
			}
			var selectIDs []int64
			for _, st := range rec.logs {
				if strings.HasPrefix(st.query, "SELECT ") && strings.Contains(st.query, "FROM identities WHERE id = ") {
					if len(st.args) != 2 {
						t.Fatalf("expected 2 args on single-row select, got %d", len(st.args))
					}
					idArg, ok := st.args[1].(int64)
					if !ok {
						t.Fatalf("arg[1] type %T, want int64", st.args[1])
					}
					selectIDs = append(selectIDs, idArg)
				}
			}
			wantOrder := []int64{id1, id2, id3, 999999999}
			if len(selectIDs) != len(wantOrder) {
				t.Fatalf("logged %d identity lock statements (%v), want %d (%v)", len(selectIDs), selectIDs, len(wantOrder), wantOrder)
			}
			for i := range wantOrder {
				if selectIDs[i] != wantOrder[i] {
					t.Fatalf("lock order = %v, want %v", selectIDs, wantOrder)
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("statement-log LockAll: %v", err)
		}

		// Forced overlap: pool 1 holds after its first row while pool 2 requests
		// the same three IDs in opposite argument order. Neither deadlocks.
		pool2 := env.SecondPool(t)
		if err := pool2.SQL().PingContext(ctx); err != nil {
			t.Fatalf("warm pool2: %v", env.DB.Describe("warm pool2", err))
		}
		reached, release := hook.Pause(t, "idrow.lock_all.after_first")

		errCh1 := make(chan error, 1)
		go func() {
			errCh1 <- env.DB.InTx(ctx, func(tx *sql.Tx) error {
				_, err := LockAll(ctx, tx, d, id3, id1, id2)
				return err
			})
		}()

		select {
		case <-reached:
		case err := <-errCh1:
			t.Fatalf("pool 1 exited before hook: %v", err)
		}
		errCh2 := make(chan error, 1)
		go func() {
			errCh2 <- pool2.InTx(ctx, func(tx *sql.Tx) error {
				_, err := LockAll(ctx, tx, d, id2, id3, id1)
				return err
			})
		}()

		env.WaitForLockWaiter(t, errCh2)
		release()
		if err := <-errCh1; err != nil {
			t.Fatalf("pool 1 forced overlap: %v (class %v)", err, env.DB.Class(err))
		}
		if err := <-errCh2; err != nil {
			t.Fatalf("pool 2 forced overlap: %v (class %v)", err, env.DB.Class(err))
		}

		// 50 unsynchronized rounds from two pools in opposite argument orders.
		for round := range 50 {
			var wg sync.WaitGroup
			errs := make([]error, 2)
			wg.Add(2)
			go func() {
				defer wg.Done()
				errs[0] = env.DB.InTx(ctx, func(tx *sql.Tx) error {
					_, err := LockAll(ctx, tx, d, id3, id1, id2)
					return err
				})
			}()
			go func() {
				defer wg.Done()
				errs[1] = pool2.InTx(ctx, func(tx *sql.Tx) error {
					_, err := LockAll(ctx, tx, d, id2, id3, id1)
					return err
				})
			}()
			wg.Wait()
			for i, err := range errs {
				if err != nil {
					t.Fatalf("round %d pool %d: %v (class %v)", round, i+1, err, env.DB.Class(err))
				}
			}
		}
	})
}
