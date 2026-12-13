//go:build store

package store_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func count(t *testing.T, env *storetest.Env, table string) int {
	t.Helper()
	var n int
	if err := env.DB.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM "+table).Scan(&n); err != nil { //nolint:gosec // a test's own table name
		t.Fatal(safe(env.DB, err))
	}
	return n
}

// TestNoIdempotency_ProblemRollsBack: a do that inserts a row and returns a
// Problem leaves no row; one whose INSERT fails with a unique violation and
// returns a Problem returns that Problem on both engines (on Postgres the
// failed statement aborted the transaction, so only the rollback may follow).
func TestNoIdempotency_ProblemRollsBack(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		scratch(t, env, "idem_probe", "(id bigint PRIMARY KEY)", "(id NUMBER(19) PRIMARY KEY)")
		p := env.DB.Dialect().Placeholder
		ins := "INSERT INTO idem_probe (id) VALUES (" + p(1) + ")" //nolint:gosec // dialect placeholder; values are bound
		n := ports.NoIdempotency{DB: env.DB}
		authorize := func(context.Context) error { return nil }
		prob := problem.New(problem.Conflict, "taken")

		res, replayed, err := n.Run(t.Context(), ports.IdemRequest{Operation: "x"}, authorize,
			func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
				if _, err := tx.ExecContext(ctx, ins, 1); err != nil {
					return ports.IdemResult{}, err
				}
				return ports.IdemResult{Problem: prob}, nil
			})
		if err != nil || replayed || res.Problem != prob {
			t.Fatalf("problem result: res %+v replayed %v err %v", res, replayed, err)
		}
		if c := count(t, env, "idem_probe"); c != 0 {
			t.Fatalf("a Problem left %d rows", c)
		}

		// A success commits.
		if _, _, err := n.Run(t.Context(), ports.IdemRequest{Operation: "x"}, authorize,
			func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
				_, err := tx.ExecContext(ctx, ins, 1)
				return ports.IdemResult{Status: 201, ID: 1}, err
			}); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if c := count(t, env, "idem_probe"); c != 1 {
			t.Fatalf("a success left %d rows, want 1", c)
		}

		// A failed statement, then a Problem.
		res, _, err = n.Run(t.Context(), ports.IdemRequest{Operation: "x"}, authorize,
			func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
				_, uerr := tx.ExecContext(ctx, ins, 1)
				if env.DB.Class(uerr) != dialect.UniqueViolation {
					t.Errorf("duplicate insert: class %v, want UniqueViolation", env.DB.Class(uerr))
				}
				return ports.IdemResult{Problem: prob}, nil
			})
		if err != nil || res.Problem != prob {
			t.Fatalf("failed-statement problem: res %+v err %v", res, err)
		}

		// An error rolls back and comes back unchanged.
		boom := errors.New("boom")
		_, _, err = n.Run(t.Context(), ports.IdemRequest{Operation: "x"}, authorize,
			func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error) {
				if _, err := tx.ExecContext(ctx, ins, 2); err != nil {
					return ports.IdemResult{}, err
				}
				return ports.IdemResult{}, boom
			})
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want the do error", err)
		}
		if c := count(t, env, "idem_probe"); c != 1 {
			t.Fatalf("an error left %d rows, want 1", c)
		}
	})
}
