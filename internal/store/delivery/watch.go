package delivery

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// MaxWatchGroup also bounds padded IN lists to 1,000 entries (ORA-01795).
const MaxWatchGroup = 1000

// MaxWakeCount is the saturation threshold for delivery-31 (ADR 0005 Decision 51).
const MaxWakeCount = 100

// WatchQuery identifies one session. Its current principal and permissions
// are read from storage on every check.
type WatchQuery struct {
	IdentityID, SessionID int64
	After                 *int64
	Filter                []int64
}

// Wake summarizes the new messages a watch may report (delivery-31).
type Wake struct {
	Highest  int64
	Count    int
	Capped   bool
	Channels []int64
}

// armSession bumps the session's watch generation and preserves the armed
// lease (delivery-36). The session is locked, but its lease may have lapsed
// since lockBatch: zero rows then means lapsed (delivery-47).
func (s *Store) armSession(ctx context.Context, tx dialect.Execer, identityID, sessionID int64, timeout time.Duration) error {
	d := s.db.Dialect()
	p := d.Placeholder
	if _, err := s.lockBatch(ctx, tx, identityID, sessionID); err != nil {
		return err
	}
	// Even an early answer or a shorter replacement preserves the armed lease (delivery-36).
	stmt := "UPDATE sessions SET watch_generation=watch_generation+1,lease_expires_at=GREATEST(lease_expires_at," + d.NowPlusMillis(p(1)) + ") WHERE id=" + p(2) + " AND identity_id=" + p(3) + " AND closed_at IS NULL AND lease_expires_at>" + d.NowPlusMillis(p(4))
	ok, err := s.changeSession(ctx, tx, stmt, (timeout + s.opts.SessionLease).Milliseconds(), sessionID, identityID, -store.SessionGrace.Milliseconds())
	if err != nil {
		return err
	}
	if !ok {
		return ports.ErrSessionLapsed
	}
	return nil
}

// ArmWatch serializes arming with retirement, receive and resume. Bump
// the shared watch counter last, after all row locks and session writes.
func (s *Store) ArmWatch(ctx context.Context, identityID, sessionID int64, timeout time.Duration) (int64, error) {
	if err := s.checkLease(); err != nil {
		return 0, err
	}
	if timeout < time.Second || timeout > time.Hour {
		return 0, errors.New("delivery: invalid watch timeout")
	}
	d := s.db.Dialect()
	p := d.Placeholder
	var generation int64
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, d, identityID); err != nil {
			return err
		}
		if err := s.armSession(ctx, tx, identityID, sessionID, timeout); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, "SELECT watch_generation FROM sessions WHERE id="+p(1), sessionID).Scan(&generation); err != nil {
			return s.db.Describe("delivery: read watch generation", err)
		}
		// shortcut: every arm and resume serializes on this shared counter.
		// Revisit if simultaneous re-arms exhaust LockWait in #226.
		_, err := counters.Bump(ctx, tx, d, counters.Watch, store.LockWait)
		return err
	})
	if err != nil {
		return 0, err
	}
	return generation, nil
}

// A watch group counts sessions. Receive's 101-channel shortcut does
// not apply to these three statement widths (10, 100 and 1,000).
func watchWidth(n int) int { return max(10, decimalWidth(n)) }

func (q *receiveQuery) watchIDs(ids []int64) string {
	return q.paddedIDs(ids, watchWidth(len(ids)))
}

// Generations omits closed sessions and sessions beyond retention. A
// changed or missing generation ends the previous watch on every replica.
// A nil queryer uses the store pool.
func (s *Store) Generations(ctx context.Context, tx dialect.Queryer, ids []int64) (map[int64]int64, error) {
	if len(ids) > MaxWatchGroup {
		return nil, errors.New("delivery: watch group too large")
	}
	result := make(map[int64]int64, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	q := receiveQuery{dialect.Binder{D: s.db.Dialect()}}
	//nolint:gosec // Only fixed SQL and dialect placeholders.
	stmt := "SELECT id,watch_generation FROM sessions WHERE id IN " + q.watchIDs(ids) + " AND closed_at IS NULL AND lease_expires_at>" + q.D.NowPlusMillis(q.Bind(-(s.opts.SessionRetention + store.SessionGrace).Milliseconds()))
	if tx == nil {
		tx = s.db.SQL()
	}
	rows, err := tx.QueryContext(ctx, stmt, q.Args...)
	if err != nil {
		return nil, s.db.Describe("delivery: watch generations", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, g int64
		if err := rows.Scan(&id, &g); err != nil {
			return nil, s.db.Describe("delivery: scan watch generation", err)
		}
		result[id] = g
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("delivery: read watch generations", err)
	}
	return result, nil
}
