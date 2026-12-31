package store

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// lockWaitOverride, when positive, replaces LockWait in LockRead; only
// SetLockWaitForTest sets it. Other explicit waits (such as BootstrapWait)
// are never shortened.
var lockWaitOverride atomic.Int64

// Tx is a transaction: *sql.Tx, or a wrapper that embeds one. LockRead takes
// it so that neither a *sql.DB nor a *sql.Conn compiles: a FOR UPDATE outside
// a transaction leaves its transaction and row locks on a pooled session.
type Tx interface {
	dialect.Execer
	Commit() error
	Rollback() error
}

// LockRead runs one locking read in tx: ForUpdate's setup, read with the
// suffix its SELECT ends in, and the reset. It reports whether read found a row
// (sql.ErrNoRows is found false, not an error). Every error but
// dialect.ErrBadWait goes through Describe(d, op, err). On Postgres a failed
// read aborts tx, where the reset would fail too, so the reset is skipped and
// tx must be rolled back.
func LockRead(ctx context.Context, tx Tx, d dialect.Dialect, wait time.Duration, op string, read func(suffix string) error) (found bool, err error) {
	if wait == LockWait {
		if ov := lockWaitOverride.Load(); ov > 0 {
			wait = time.Duration(ov)
		}
	}
	setup, suffix, reset, err := d.ForUpdate(wait)
	if err != nil {
		return false, err
	}
	if setup != "" {
		if _, err := tx.ExecContext(ctx, setup); err != nil {
			return false, Describe(d, op, err)
		}
	}
	rerr := read(suffix)
	if rerr != nil && !errors.Is(rerr, sql.ErrNoRows) {
		return false, Describe(d, op, rerr)
	}
	if reset != "" {
		if _, err := tx.ExecContext(ctx, reset); err != nil {
			return false, Describe(d, op, err)
		}
	}
	return rerr == nil, nil
}
