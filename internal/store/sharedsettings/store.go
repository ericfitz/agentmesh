// Package sharedsettings records the settings the replicas of one deployment
// share (identity-10, ADR 0005 Decision 19) in the shared_settings table, so
// a replica that starts with a different value can say so.
package sharedsettings

import (
	"context"
	"database/sql"
	"errors"
	"sort"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// Mismatch is a setting whose recorded value differed from this replica's.
type Mismatch struct{ Name, Recorded, Mine string }

// ErrBadInput is returned for a name or value the table cannot hold.
var ErrBadInput = errors.New("sharedsettings: a name is 1 to 63 bytes and a value 1 to 256 bytes")

// attempts is how many times Record runs its transaction after a unique
// violation: the loser of a race to insert a name finds the row next time.
const attempts = 3

// Record stores each value and reports the ones that differed from the
// recorded value, which it overwrites. Each name's row is locked while it is
// compared and written, so two replicas recording at once report one
// difference between them, in some order, and neither fails. Names are
// handled in sorted order, so two callers lock rows in one order.
//
// Only ctx bounds the wait of a losing INSERT for the winner's uncommitted
// key. That is acceptable: the winner is another replica's short start
// transaction.
func Record(ctx context.Context, db *store.DB, values map[string]string) ([]Mismatch, error) {
	names := make([]string, 0, len(values))
	for n, v := range values {
		if n == "" || len(n) > 63 || v == "" || len(v) > 256 {
			return nil, ErrBadInput
		}
		names = append(names, n)
	}
	sort.Strings(names)

	var out []Mismatch
	var err error
	for range attempts {
		out = nil
		err = db.InTx(ctx, func(tx *sql.Tx) error {
			out = nil // InTx may run fn again
			for _, n := range names {
				m, err := record(ctx, db, tx, n, values[n])
				if err != nil {
					return err
				}
				if m != nil {
					out = append(out, *m)
				}
			}
			return nil
		})
		if err == nil {
			return out, nil
		}
		// Two sessions inserting one new name: the second fails with a unique
		// violation (Postgres aborts its transaction), and finds the row now.
		if db.Class(err) != dialect.UniqueViolation || errors.Is(err, store.ErrNotRetried) {
			break
		}
	}
	return nil, err
}

func record(ctx context.Context, db *store.DB, tx *sql.Tx, name, value string) (*Mismatch, error) {
	d := db.Dialect()
	p := d.Placeholder
	setup, suffix, reset, err := d.ForUpdate(store.LockWait)
	if err != nil {
		return nil, err
	}
	if setup != "" {
		if _, err := tx.ExecContext(ctx, setup); err != nil {
			return nil, db.Describe("sharedsettings: lock", err)
		}
	}
	var recorded string
	serr := tx.QueryRowContext(ctx, "SELECT value FROM shared_settings WHERE name = "+p(1)+suffix, name).Scan(&recorded) //nolint:gosec // dialect placeholder and suffix only; the name is bound
	if serr != nil && !errors.Is(serr, sql.ErrNoRows) {
		return nil, db.Describe("sharedsettings: read", serr)
	}
	if reset != "" {
		if _, err := tx.ExecContext(ctx, reset); err != nil {
			return nil, db.Describe("sharedsettings: lock", err)
		}
	}
	switch {
	case errors.Is(serr, sql.ErrNoRows):
		// A plain insert: a concurrent insert of the name makes this a unique
		// violation, and Record runs the transaction again.
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO shared_settings (name, value, updated_at) VALUES ("+p(1)+", "+p(2)+", "+d.Now()+")", name, value); err != nil { //nolint:gosec // dialect text only; the values are bound
			return nil, db.Describe("sharedsettings: insert", err)
		}
		return nil, nil
	case recorded == value:
		return nil, nil
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE shared_settings SET value = "+p(1)+", updated_at = "+d.Now()+" WHERE name = "+p(2), value, name); err != nil { //nolint:gosec // dialect text only; the values are bound
		return nil, db.Describe("sharedsettings: update", err)
	}
	return &Mismatch{Name: name, Recorded: recorded, Mine: value}, nil
}
