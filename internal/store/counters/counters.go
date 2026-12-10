// Package counters is the gapless server-wide counters, one row each in the
// table counters. A bump locks its row until the transaction ends, so a
// caller bumps a counter last in its transaction, with as few round trips
// after it as it can.
package counters

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
	"github.com/ericfitz/agentmesh/internal/store/pg"
)

// The counters' names.
const (
	CommitOrder = "commit_order"
	Watch       = "watch"
)

// ErrUnknownCounter is Bump's answer for a name that is not a counter; no
// statement runs.
var ErrUnknownCounter = errors.New("counters: unknown counter")

// Bump adds one to the counter name in tx and returns its new value. It
// locks the row first with ForUpdate(wait) (the caller's choice: no default
// exists), so a held row answers class LockTimeout once the wait ends rather
// than waiting forever (a plain UPDATE on Oracle has no bound); on Postgres
// that error aborts tx, which must then be rolled back. The row stays
// locked until tx ends. A wait of zero or less, or over dialect.MaxWait, is
// dialect.ErrBadWait, returned before any statement.
func Bump(ctx context.Context, tx *sql.Tx, d dialect.Dialect, name string, wait time.Duration) (int64, error) {
	if name != CommitOrder && name != Watch {
		return 0, ErrUnknownCounter
	}
	setup, suffix, reset, err := d.ForUpdate(wait)
	if err != nil {
		return 0, err
	}
	if setup != "" {
		if _, err := tx.ExecContext(ctx, setup); err != nil {
			return 0, describe(d, "bump", err)
		}
	}
	p := d.Placeholder(1)
	var v int64
	serr := tx.QueryRowContext(ctx, "SELECT value FROM counters WHERE name = "+p+suffix, name).Scan(&v)
	if serr != nil && !errors.Is(serr, sql.ErrNoRows) {
		// On Postgres tx is aborted and the reset would fail too.
		return 0, describe(d, "bump", serr)
	}
	if reset != "" {
		if _, err := tx.ExecContext(ctx, reset); err != nil {
			return 0, describe(d, "bump", err)
		}
	}
	if serr != nil {
		return 0, errors.New("counters: the " + name + " row is missing")
	}
	res, err := tx.ExecContext(ctx, "UPDATE counters SET value = value + 1 WHERE name = "+p, name) //nolint:gosec // a dialect placeholder only; the name is bound
	if err != nil {
		return 0, describe(d, "bump", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, describe(d, "bump", err)
	}
	if n != 1 {
		return 0, errors.New("counters: the " + name + " update changed no row")
	}
	return v + 1, nil
}

// Read returns both counters' values visible to q, in one query: read
// through a transaction, that includes its own uncommitted bumps.
func Read(ctx context.Context, q dialect.Queryer, d dialect.Dialect) (commitOrder, watch int64, err error) {
	var c, w sql.NullInt64
	err = q.QueryRowContext(ctx,
		"SELECT MAX(CASE WHEN name = '"+CommitOrder+"' THEN value END), MAX(CASE WHEN name = '"+Watch+"' THEN value END) FROM counters").
		Scan(&c, &w)
	if err != nil {
		return 0, 0, describe(d, "read", err)
	}
	if !c.Valid || !w.Valid {
		return 0, 0, errors.New("counters: a counter row is missing")
	}
	return c.Int64, w.Int64, nil
}

// describe labels err with op and its server code or class, never driver
// text; the cause stays reachable.
func describe(d dialect.Dialect, op string, err error) error {
	if d.Engine() == dialect.Oracle {
		return ora.Describe("counters: "+op, err)
	}
	return pg.Describe("counters: "+op, err)
}
