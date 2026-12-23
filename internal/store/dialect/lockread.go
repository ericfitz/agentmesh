package dialect

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// LockRead runs one locking read in tx: ForUpdate's setup, read with the
// suffix its SELECT ends in, and the reset. It reports whether read found a row
// (sql.ErrNoRows is found false, not an error). Every error but ErrBadWait
// goes through describe. On Postgres a failed read aborts tx, where the reset
// would fail too, so the reset is skipped and tx must be rolled back.
func LockRead(ctx context.Context, tx Execer, d Dialect, wait time.Duration, describe func(error) error, read func(suffix string) error) (found bool, err error) {
	setup, suffix, reset, err := d.ForUpdate(wait)
	if err != nil {
		return false, err
	}
	if setup != "" {
		if _, err := tx.ExecContext(ctx, setup); err != nil {
			return false, describe(err)
		}
	}
	rerr := read(suffix)
	if rerr != nil && !errors.Is(rerr, sql.ErrNoRows) {
		return false, describe(rerr)
	}
	if reset != "" {
		if _, err := tx.ExecContext(ctx, reset); err != nil {
			return false, describe(err)
		}
	}
	return rerr == nil, nil
}
