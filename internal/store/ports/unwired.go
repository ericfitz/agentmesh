package ports

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
)

// NoSessions is a placeholder for tests with no session store.
type NoSessions struct{}

// CheckSession implements SessionResolver.
func (NoSessions) CheckSession(context.Context, int64, string) error { return ErrSessionNotFound }

// ResolveSession implements SessionResolver.
func (NoSessions) ResolveSession(context.Context, int64, string) (access.SessionView, error) {
	return access.SessionView{}, ErrSessionNotFound
}

// NoIdempotency is the Idempotency the server uses until Task C.5 lands. A
// request runs authorize first; one with a key then answers not_implemented
// naming Idempotency-Key, and one without runs do in one transaction, rolled back on an
// error or a Problem.
type NoIdempotency struct{ DB *store.DB }

// ErrNoStore is NoIdempotency's answer when it has no database to run in.
var ErrNoStore = errors.New("ports: no store is wired")

// errRolledBack ends do's transaction when it returned a Problem.
var errRolledBack = errors.New("ports: rolled back for a problem")

// Run implements Idempotency.
func (n NoIdempotency) Run(ctx context.Context, r IdemRequest, authorize func(ctx context.Context) error,
	do func(ctx context.Context, tx *sql.Tx) (IdemResult, error)) (IdemResult, bool, error) {
	if err := authorize(ctx); err != nil {
		return IdemResult{}, false, err
	}
	if r.Key != "" {
		return IdemResult{}, false, problem.NotImplementedInput(r.Operation, "Idempotency-Key", "")
	}
	if n.DB == nil {
		return IdemResult{}, false, ErrNoStore
	}
	var res IdemResult
	err := n.DB.InTx(ctx, func(tx *sql.Tx) error {
		var derr error
		res, derr = do(ctx, tx)
		if derr != nil {
			return derr
		}
		if res.Problem != nil {
			return errRolledBack
		}
		return nil
	})
	if errors.Is(err, errRolledBack) && !errors.Is(err, store.ErrNotRetried) {
		// The Problem's transaction rolled back. If the rollback failed or the
		// transaction had already ended, the error also wraps ErrNotRetried:
		// that outcome is returned, not the Problem.
		return res, false, nil
	}
	if err != nil {
		return IdemResult{}, false, err
	}
	return res, false, nil
}
