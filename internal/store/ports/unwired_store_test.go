//go:build store

package ports_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{}) }

// A Problem result is rolled back and returned with no error. When the
// rollback cannot happen (do ended the transaction itself), InTx's error says
// the attempt was not retried and the outcome is unknown: Run must return it,
// not the Problem.
func TestNoIdempotency_RollbackFailureIsNotSwallowed(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		n := ports.NoIdempotency{DB: env.DB}
		authorize := func(context.Context) error { return nil }
		prob := &problem.Error{Code: problem.Forbidden}

		res, replayed, err := n.Run(t.Context(), ports.IdemRequest{IdentityID: 1, Operation: "x"}, authorize,
			func(context.Context, *sql.Tx) (ports.IdemResult, error) { return ports.IdemResult{Problem: prob}, nil })
		if err != nil || replayed || res.Problem != prob {
			t.Errorf("a Problem: %+v %v %v, want the Problem and a nil error", res, replayed, err)
		}

		_, _, err = n.Run(t.Context(), ports.IdemRequest{IdentityID: 1, Operation: "x"}, authorize,
			func(_ context.Context, tx *sql.Tx) (ports.IdemResult, error) {
				if cerr := tx.Commit(); cerr != nil {
					t.Fatal(cerr)
				}
				return ports.IdemResult{Problem: prob}, nil
			})
		if !errors.Is(err, store.ErrNotRetried) {
			t.Errorf("a Problem after the transaction ended: err = %v, want store.ErrNotRetried", err)
		}
	})
}
