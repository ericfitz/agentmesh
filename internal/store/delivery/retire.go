package delivery

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// retireDeadlineOverride, when positive, replaces bounded's deadline; only
// SetRetireDeadlineForTest sets it.
var retireDeadlineOverride atomic.Int64

var _ ports.Retirer = (*Store)(nil)

// OnRetire runs in the retirement transaction, after credential revocation.
// The caller holds the identity lock. Keep the order sessions, inbox, watch.
// Never write a message or take the commit-order lock here. The inbox and
// watch locks keep their native wait after cleanup.
func (s *Store) OnRetire(ctx context.Context, tx *sql.Tx, identityID int64) error {
	return bounded(ctx, func(ctx context.Context) error { return s.retire(ctx, tx, identityID) })
}

// bounded runs fn under the cleanup deadline. All session writers hold the
// identity first. Bound the whole operation even if an out-of-band writer
// holds a session row without its owner.
func bounded(ctx context.Context, fn func(context.Context) error) error {
	const workAllowance = 5 * time.Second
	d := store.LockWait + workAllowance
	if ov := retireDeadlineOverride.Load(); ov > 0 {
		d = time.Duration(ov)
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	err := fn(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (s *Store) retire(ctx context.Context, tx *sql.Tx, identityID int64) error {
	n, err := s.endSessions(ctx, tx, identityID, nil, nil)
	if err != nil {
		return err
	}
	d := s.db.Dialect()
	//nolint:gosec // Only the dialect placeholder is interpolated. The identity id is bound.
	if _, err := tx.ExecContext(ctx, "DELETE FROM subscriptions WHERE identity_id="+d.Placeholder(1), identityID); err != nil {
		return s.db.Describe("delivery: remove retired subscriptions", err)
	}
	if err := s.hideInbox(ctx, tx, identityID); err != nil {
		return err
	}
	// Only a session can have a watch. A repeated call, or a retirement
	// with no open sessions, changes no generation and wakes no replica.
	if n == 0 {
		return nil
	}
	_, err = counters.Bump(ctx, tx, d, counters.Watch, store.LockWait)
	return err
}

// An existing inbox must be hidden even if provisioning has since been
// disabled. The owner's identity lock serializes this with provisioning.
func (s *Store) hideInbox(ctx context.Context, tx *sql.Tx, who int64) error {
	var id int64
	err := tx.QueryRowContext(ctx, "SELECT id FROM channels WHERE owner_id="+s.db.Dialect().Placeholder(1)+" AND kind='inbox' AND live_name IS NOT NULL", who).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return s.db.Describe("delivery: find retired inbox", err)
	}
	if _, err := s.channels.LockLive(ctx, tx, id); err != nil {
		return err
	}
	return s.channels.Hide(ctx, tx, id)
}
