package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// LockRead runs one locking read in tx: ForUpdate's setup, read with the
// suffix its SELECT ends in, and the reset. It reports whether read found a row
// (sql.ErrNoRows is found false, not an error). Every error but
// dialect.ErrBadWait goes through Describe(d, op, err). On Postgres a failed
// read aborts tx, where the reset would fail too, so the reset is skipped and
// tx must be rolled back.
func LockRead(ctx context.Context, tx dialect.Execer, d dialect.Dialect, wait time.Duration, op string, read func(suffix string) error) (found bool, err error) {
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
