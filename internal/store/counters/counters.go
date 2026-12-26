// Package counters is the gapless counters, one row each in the table
// counters: the server-wide ones, seeded with the schema, and the dependency
// counter of each scope. Names come from this package; a missing row is an
// error. A bump locks its row until the transaction ends, so a
// caller bumps a counter last in its transaction, with as few round trips
// after it as it can.
package counters

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// The counters' names.
const (
	CommitOrder = "commit_order"
	Watch       = "watch"
)

// TaskGraph names the counter that orders new blocked_by edges among the lists
// of scope, or among the lists outside every scope when scope is 0 (task-21).
func TaskGraph(scope int64) string {
	if scope == 0 {
		return "task_graph"
	}
	return "task_graph/" + strconv.FormatInt(scope, 10)
}

// Create inserts the counter name at 0, with last_created_at d.Now(). A scope's is inserted with the scope.
func Create(ctx context.Context, tx *sql.Tx, d dialect.Dialect, name string) error {
	stmt := "INSERT INTO counters (name, value, last_created_at) VALUES (" + d.Placeholder(1) + ", 0, " + d.Now() + ")" //nolint:gosec // dialect text only; the name is bound
	if _, err := tx.ExecContext(ctx, stmt, name); err != nil {
		return store.Describe(d, "counters: create", err)
	}
	return nil
}

// Bump adds one to the counter name in tx and returns its new value. It
// locks the row first with ForUpdate(wait) (the caller's choice: no default
// exists), so a held row answers class LockTimeout once the wait ends rather
// than waiting forever (a plain UPDATE on Oracle has no bound); on Postgres
// that error aborts tx, which must then be rolled back. The row stays
// locked until tx ends. A wait of zero or less, or over dialect.MaxWait, is
// dialect.ErrBadWait, returned before any statement.
func Bump(ctx context.Context, tx *sql.Tx, d dialect.Dialect, name string, wait time.Duration) (int64, error) {
	v, err := lock(ctx, tx, d, name, wait)
	if err != nil {
		return 0, err
	}
	p := d.Placeholder(1)
	res, err := tx.ExecContext(ctx, "UPDATE counters SET value = value + 1 WHERE name = "+p, name) //nolint:gosec // a dialect placeholder only; the name is bound
	if err != nil {
		return 0, store.Describe(d, "counters: bump", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, store.Describe(d, "counters: bump", err)
	}
	if n != 1 {
		return 0, errors.New("counters: the " + name + " update changed no row")
	}
	return v + 1, nil
}

// Value returns the counter's value as q sees it, without locking the row.
func Value(ctx context.Context, q dialect.Queryer, d dialect.Dialect, name string) (int64, error) {
	var v int64
	if err := q.QueryRowContext(ctx, "SELECT value FROM counters WHERE name = "+d.Placeholder(1), name).Scan(&v); err != nil {
		return 0, store.Describe(d, "counters: value", err)
	}
	return v, nil
}

// lock locks the counter's row with ForUpdate(wait) and returns its value.
func lock(ctx context.Context, tx *sql.Tx, d dialect.Dialect, name string, wait time.Duration) (int64, error) {
	var v int64
	found, err := store.LockRead(ctx, tx, d, wait, "counters: bump", func(suffix string) error {
		return tx.QueryRowContext(ctx, "SELECT value FROM counters WHERE name = "+d.Placeholder(1)+suffix, name).Scan(&v)
	})
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, errors.New("counters: the " + name + " row is missing")
	}
	return v, nil
}

// NextSeq takes n consecutive seqs (n >= 1) from commit_order and returns the
// first, with the created_at they share.
// created_at is the greater of the database clock and last_created_at;
// NextSeq stores it and returns it as stored, at millisecond precision. The
// row is locked first (as Bump does, with ForUpdate(wait)) and stays locked
// until tx ends. On Postgres the UPDATE returns both values. On Oracle the
// UPDATE is followed by a read of the row under the same lock: go-ora's
// RETURNING INTO a time.Time out bind may lose the fraction, and the read is
// the stored value by construction, at the cost of one more round trip while
// the row is held.
func NextSeq(ctx context.Context, tx *sql.Tx, d dialect.Dialect, n int, wait time.Duration) (first int64, createdAt time.Time, err error) {
	if n < 1 {
		return 0, time.Time{}, errors.New("counters: next seq: n is less than 1")
	}
	if _, err := lock(ctx, tx, d, CommitOrder, wait); err != nil {
		return 0, time.Time{}, err
	}
	upd := "UPDATE counters SET value = value + " + d.Placeholder(1) + ", last_created_at = GREATEST(" + d.Now() + ", last_created_at) WHERE name = " + d.Placeholder(2) //nolint:gosec // dialect text only; values are bound
	var last int64
	if d.Engine() == dialect.Oracle {
		if _, err := tx.ExecContext(ctx, upd, n, CommitOrder); err != nil {
			return 0, time.Time{}, store.Describe(d, "counters: next seq", err)
		}
		err = tx.QueryRowContext(ctx, "SELECT value, last_created_at FROM counters WHERE name = "+d.Placeholder(1), CommitOrder).Scan(&last, &createdAt)
	} else {
		err = tx.QueryRowContext(ctx, upd+" RETURNING value, last_created_at", n, CommitOrder).Scan(&last, &createdAt)
	}
	if err != nil {
		return 0, time.Time{}, store.Describe(d, "counters: next seq", err)
	}
	return last - int64(n) + 1, createdAt.UTC(), nil
}

// Read returns commit_order's and watch's values visible to q, in one query:
// read through a transaction, that includes its own uncommitted bumps.
func Read(ctx context.Context, q dialect.Queryer, d dialect.Dialect) (commitOrder, watch int64, err error) {
	var c, w sql.NullInt64
	err = q.QueryRowContext(ctx,
		"SELECT MAX(CASE WHEN name = '"+CommitOrder+"' THEN value END), MAX(CASE WHEN name = '"+Watch+"' THEN value END) FROM counters").
		Scan(&c, &w)
	if err != nil {
		return 0, 0, store.Describe(d, "counters: read", err)
	}
	if !c.Valid || !w.Valid {
		return 0, 0, errors.New("counters: a counter row is missing")
	}
	return c.Int64, w.Int64, nil
}
