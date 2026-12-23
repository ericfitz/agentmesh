// Package locks is the transactional lock on a row of lock_rows: it is held
// from Acquire to the transaction's commit or rollback. (The committed
// lease is the applier's alone.)
package locks

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
	"github.com/ericfitz/agentmesh/internal/store/pg"
)

// ErrNoLockRow is Acquire's answer for a name with no lock row.
var ErrNoLockRow = errors.New("locks: no lock row of that name")

// BootstrapWait bounds how long a starting replica waits for the "bootstrap"
// row while another replica applies the bootstrap file or backfills inboxes: a
// first apply over a remote database can exceed store.LockWait, the bound of a
// request handler.
const BootstrapWait = 60 * time.Second

// Acquire locks the lock row name in tx, waiting at most wait (the caller's
// choice: no default exists). It must run inside a transaction: on go-ora a
// SELECT ... FOR UPDATE outside one leaks its lock into the pool. A held
// row answers class LockTimeout once the wait ends; on Postgres that error
// aborts tx, which must then be rolled back. A wait of zero or less, or over
// dialect.MaxWait, is dialect.ErrBadWait, returned before any statement.
func Acquire(ctx context.Context, tx *sql.Tx, d dialect.Dialect, name string, wait time.Duration) error {
	setup, suffix, reset, err := d.ForUpdate(wait)
	if err != nil {
		return err
	}
	if setup != "" {
		if _, err := tx.ExecContext(ctx, setup); err != nil {
			return describe(d, err)
		}
	}
	var got string
	serr := tx.QueryRowContext(ctx, "SELECT name FROM lock_rows WHERE name = "+d.Placeholder(1)+suffix, name).Scan(&got)
	if serr != nil && !errors.Is(serr, sql.ErrNoRows) {
		// On Postgres tx is aborted and the reset would fail too.
		return describe(d, serr)
	}
	if reset != "" {
		if _, err := tx.ExecContext(ctx, reset); err != nil {
			return describe(d, err)
		}
	}
	if serr != nil {
		return ErrNoLockRow
	}
	return nil
}

// describe labels err with its server code or class, never driver text; the
// cause stays reachable.
func describe(d dialect.Dialect, err error) error {
	if d.Engine() == dialect.Oracle {
		return ora.Describe("locks: acquire", err)
	}
	return pg.Describe("locks: acquire", err)
}
