//go:build store

package identities_test

import (
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports/portstest"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func countJTIs(t *testing.T, env *storetest.Env, identityID int64, jti string) int {
	t.Helper()
	p := env.DB.Dialect().Placeholder
	var n int
	if err := env.DB.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM assertion_jtis WHERE identity_id = "+p(1)+" AND jti = "+p(2),
		identityID, jti).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRule_identity_28_ExpiryEdge(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}})

		var idA, idB int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			a, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: env.Unique("jtia"), Method: "client_secret_basic"})
			if err != nil {
				return err
			}
			b, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: env.Unique("jtib"), Method: "client_secret_basic"})
			if err != nil {
				return err
			}
			idA, idB = a.View.ID(), b.View.ID()
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		dbNow, err := env.DB.Now(ctx)
		if err != nil {
			t.Fatal(err)
		}

		// 1. exp one second behind the database clock -> ErrAssertionExpired, no row left.
		err = env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, env.DB.Dialect(), idA); err != nil {
				return err
			}
			return s.RecordJTI(ctx, tx, idA, "expired-jti", dbNow.Add(-time.Second))
		})
		if !errors.Is(err, identities.ErrAssertionExpired) {
			t.Fatalf("expired RecordJTI err = %v, want ErrAssertionExpired", err)
		}
		if n := countJTIs(t, env, idA, "expired-jti"); n != 0 {
			t.Fatalf("expired jti row leaked: count=%d", n)
		}

		// 2. exp ahead -> records; replay for same identity -> ErrReplay; same jti for another identity -> succeeds.
		expAhead := dbNow.Add(2 * time.Minute)
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, env.DB.Dialect(), idA); err != nil {
				return err
			}
			return s.RecordJTI(ctx, tx, idA, "live-jti", expAhead)
		}); err != nil {
			t.Fatalf("live RecordJTI: %v", err)
		}
		if n := countJTIs(t, env, idA, "live-jti"); n != 1 {
			t.Fatalf("live jti count = %d, want 1", n)
		}

		err = env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, env.DB.Dialect(), idA); err != nil {
				return err
			}
			return s.RecordJTI(ctx, tx, idA, "live-jti", expAhead)
		})
		if !errors.Is(err, identities.ErrReplay) {
			t.Fatalf("replay RecordJTI err = %v, want ErrReplay", err)
		}

		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, env.DB.Dialect(), idB); err != nil {
				return err
			}
			return s.RecordJTI(ctx, tx, idB, "live-jti", expAhead)
		}); err != nil {
			t.Fatalf("other identity same jti: %v", err)
		}
	})
}

func TestJTI_PurgeBounded(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}})

		// Clean any leftover expired rows from prior tests in the shared run schema.
		p := env.DB.Dialect().Placeholder
		// Table-wide is safe: the run has its own schema and the store suite
		// runs one package and one test at a time (-p 1, no t.Parallel).
		if _, err := env.DB.SQL().ExecContext(ctx, "DELETE FROM assertion_jtis"); err != nil {
			t.Fatal(err)
		}

		ids := make([]int64, 5)
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			for i := range ids {
				a, err := s.CreateAgent(ctx, tx, identities.NewAgent{
					Name:   env.Unique(fmt.Sprintf("pb%d", i)),
					Method: "client_secret_basic",
				})
				if err != nil {
					return err
				}
				ids[i] = a.View.ID()
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		dbNow, err := env.DB.Now(ctx)
		if err != nil {
			t.Fatal(err)
		}

		// Seed 250 expired rows and 5 unexpired rows across the 5 identities.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			stmt := "INSERT INTO assertion_jtis (identity_id, jti, expires_at) VALUES (" + p(1) + ", " + p(2) + ", " + p(3) + ")" //nolint:gosec // dialect placeholders only; values are bound
			for i := range 250 {
				exp := dbNow.Add(-time.Duration(250-i+10) * time.Second)
				if _, err := tx.ExecContext(ctx, stmt, ids[i%len(ids)], fmt.Sprintf("exp-%03d", i), exp); err != nil {
					return err
				}
			}
			for i := range 5 {
				exp := dbNow.Add(5 * time.Minute)
				if _, err := tx.ExecContext(ctx, stmt, ids[i], fmt.Sprintf("live-%d", i), exp); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		deleted, err := s.PurgeJTIs(ctx)
		if err != nil {
			t.Fatalf("PurgeJTIs: %v", err)
		}
		if deleted != identities.JTIPurgeBatch {
			t.Fatalf("deleted = %d, want %d", deleted, identities.JTIPurgeBatch)
		}

		var remExpired, remLive int
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT count(*) FROM assertion_jtis WHERE jti LIKE 'exp-%'").Scan(&remExpired); err != nil {
			t.Fatal(err)
		}
		if err := env.DB.SQL().QueryRowContext(ctx,
			"SELECT count(*) FROM assertion_jtis WHERE jti LIKE 'live-%'").Scan(&remLive); err != nil {
			t.Fatal(err)
		}
		if remExpired != 150 || remLive != 5 {
			t.Fatalf("remaining expired=%d live=%d, want 150 and 5", remExpired, remLive)
		}

		// Purged to the end, a row that expired only just now stays: it is
		// inside the margin for the next few seconds.
		if dbNow, err = env.DB.Now(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := env.DB.SQL().ExecContext(ctx,
			"INSERT INTO assertion_jtis (identity_id, jti, expires_at) VALUES ("+p(1)+", "+p(2)+", "+p(3)+")", //nolint:gosec // dialect placeholders only; values are bound
			ids[0], "just", dbNow); err != nil {
			t.Fatal(env.DB.Describe("seed jti", err))
		}
		for n := int64(1); n > 0; {
			if n, err = s.PurgeJTIs(ctx); err != nil {
				t.Fatalf("PurgeJTIs: %v", err)
			}
		}
		if just, old := countJTIs(t, env, ids[0], "just"), countJTIs(t, env, ids[4], "exp-249"); just != 1 || old != 0 {
			t.Fatalf("after the last purge just=%d old=%d, want 1 and 0", just, old)
		}
	})
}

func TestJTI_PurgeFailureKeepsReplayCheck_Store(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}})

		// Table-wide is safe: the run has its own schema and the store suite
		// runs one package and one test at a time (-p 1, no t.Parallel).
		if _, err := env.DB.SQL().ExecContext(ctx, "DELETE FROM assertion_jtis"); err != nil {
			t.Fatal(err)
		}

		var agentID int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			a, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: env.Unique("plk"), Method: "client_secret_basic"})
			if err != nil {
				return err
			}
			agentID = a.View.ID()
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		dbNow, err := env.DB.Now(ctx)
		if err != nil {
			t.Fatal(err)
		}
		p := env.DB.Dialect().Placeholder
		if _, err := env.DB.SQL().ExecContext(ctx,
			"INSERT INTO assertion_jtis (identity_id, jti, expires_at) VALUES ("+p(1)+", "+p(2)+", "+p(3)+")", //nolint:gosec // dialect placeholders only; values are bound
			agentID, "locked-expired", dbNow.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}

		// Hold a row lock on the expired row from a separate transaction.
		lockTx, err := env.DB.SQL().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lockTx.Rollback() }()
		var lockedJTI string
		if err := lockTx.QueryRowContext(ctx,
			"SELECT jti FROM assertion_jtis WHERE identity_id = "+p(1)+" AND jti = "+p(2)+" FOR UPDATE",
			agentID, "locked-expired").Scan(&lockedJTI); err != nil {
			t.Fatal(err)
		}

		// PurgeJTIs must end within JTIPurgeBound + store.AbortGrace + 2s and return an error.
		start := time.Now()
		_, perr := s.PurgeJTIs(ctx)
		elapsed := time.Since(start)
		limit := identities.JTIPurgeBound + store.AbortGrace + 2*time.Second
		if perr == nil {
			t.Fatal("PurgeJTIs succeeded while expired row was locked, want timeout/error")
		}
		if elapsed > limit {
			t.Fatalf("PurgeJTIs took %v, exceeded bound %v", elapsed, limit)
		}

		// Recording a new JTI and rejecting its replay still works cleanly.
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, env.DB.Dialect(), agentID); err != nil {
				return err
			}
			return s.RecordJTI(ctx, tx, agentID, "after-purge-fail", dbNow.Add(2*time.Minute))
		}); err != nil {
			t.Fatalf("RecordJTI after purge failure: %v", err)
		}
		err = env.DB.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, env.DB.Dialect(), agentID); err != nil {
				return err
			}
			return s.RecordJTI(ctx, tx, agentID, "after-purge-fail", dbNow.Add(2*time.Minute))
		})
		if !errors.Is(err, identities.ErrReplay) {
			t.Fatalf("replay err = %v, want ErrReplay", err)
		}

		_ = lockTx.Rollback()
		if n := countJTIs(t, env, agentID, "locked-expired"); n != 1 {
			t.Fatalf("locked expired row count = %d, want 1", n)
		}
	})
}

func TestJTI_PurgeConcurrent(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx := t.Context()
		s := identities.NewStore(env.DB, identities.Seams{Inbox: &portstest.Inbox{}})

		// Table-wide is safe: the run has its own schema and the store suite
		// runs one package and one test at a time (-p 1, no t.Parallel).
		if _, err := env.DB.SQL().ExecContext(ctx, "DELETE FROM assertion_jtis"); err != nil {
			t.Fatal(err)
		}

		var agentID int64
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			a, err := s.CreateAgent(ctx, tx, identities.NewAgent{Name: env.Unique("pconc"), Method: "client_secret_basic"})
			if err != nil {
				return err
			}
			agentID = a.View.ID()
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		dbNow, err := env.DB.Now(ctx)
		if err != nil {
			t.Fatal(err)
		}
		p := env.DB.Dialect().Placeholder
		if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
			stmt := "INSERT INTO assertion_jtis (identity_id, jti, expires_at) VALUES (" + p(1) + ", " + p(2) + ", " + p(3) + ")" //nolint:gosec // dialect placeholders only; values are bound
			for i := range 220 {
				if _, err := tx.ExecContext(ctx, stmt, agentID, fmt.Sprintf("conc-%03d", i), dbNow.Add(-time.Duration(300-i)*time.Second)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		reached, release := hook.Pause(t, "identity.jti.purge.before_commit")

		type res struct {
			deleted int64
			elapsed time.Duration
			err     error
		}
		outA := make(chan res, 1)
		outB := make(chan res, 1)

		var wg sync.WaitGroup
		wg.Go(func() {
			start := time.Now()
			n, err := s.PurgeJTIs(ctx)
			outA <- res{n, time.Since(start), err}
		})

		select {
		case <-reached:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for first PurgeJTIs at before_commit")
		}

		// Launch second PurgeJTIs while first holds uncommitted deletes; wait for second
		// to finish (either hitting bound or succeeding), then release first.
		wg.Go(func() {
			start := time.Now()
			n, err := s.PurgeJTIs(ctx)
			outB <- res{n, time.Since(start), err}
		})

		limit := identities.JTIPurgeBound + store.AbortGrace + 2*time.Second
		var resB res
		select {
		case resB = <-outB:
		case <-time.After(limit + 5*time.Second):
			release()
			t.Fatal("second PurgeJTIs blocked past timeout")
		}
		release()
		var resA res
		select {
		case resA = <-outA:
		case <-time.After(limit + 5*time.Second):
			t.Fatal("first PurgeJTIs blocked past timeout")
		}
		wg.Wait()

		if resB.elapsed > limit {
			t.Fatalf("second PurgeJTIs took %v, exceeded bound %v (err=%v)", resB.elapsed, limit, resB.err)
		}
		totalDeleted := resA.deleted + resB.deleted
		if totalDeleted > 2*identities.JTIPurgeBatch {
			t.Fatalf("total deleted = %d, want <= %d", totalDeleted, 2*identities.JTIPurgeBatch)
		}
	})
}
