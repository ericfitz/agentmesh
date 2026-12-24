// Package locks is the transactional lock on a row of lock_rows: it is held
// from Acquire to the transaction's commit or rollback. (The committed
// lease is the applier's alone.)
package locks

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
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
	var got string
	found, err := store.LockRead(ctx, tx, d, wait, "locks: acquire", func(suffix string) error {
		return tx.QueryRowContext(ctx, "SELECT name FROM lock_rows WHERE name = "+d.Placeholder(1)+suffix, name).Scan(&got)
	})
	if err != nil {
		return err
	}
	if !found {
		return ErrNoLockRow
	}
	return nil
}
