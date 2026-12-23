package delivery

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"

	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// BackfillInboxes provisions missing inboxes on startup (channel-06). Each
// owner and subscription commits together. A restart can resume after any
// committed owner, and a second replica selects only after acquiring the lock.
func (s *Store) BackfillInboxes(ctx context.Context) (created int, err error) {
	return s.BackfillInboxesWithLogger(ctx, slog.Default())
}

// BackfillInboxesWithLogger reports malformed owners to the server log.
// Never include names or raw database errors in this diagnostic.
func (s *Store) BackfillInboxesWithLogger(ctx context.Context, log *slog.Logger) (created int, err error) {
	if log == nil {
		log = slog.Default()
	}
	if !s.opts.Inboxes {
		return 0, nil
	}
	d := s.db.Dialect()
	stmt := "SELECT i.id FROM identities i WHERE i.retired_at IS NULL AND i.kind <> 'server' AND i.id > " + d.Placeholder(1) +
		" AND NOT EXISTS (SELECT 1 FROM channels c WHERE c.owner_id=i.id AND c.kind='inbox') ORDER BY i.id" + d.Limit(d.Placeholder(2))
	var after int64
	for {
		var id int64
		var made, invalid bool
		err = s.db.InTx(ctx, func(tx *sql.Tx) error {
			id, made, invalid = 0, false, false
			if err := locks.Acquire(ctx, tx, d, "bootstrap", locks.BootstrapWait); err != nil {
				return err
			}
			hook.Reach(ctx, "delivery.backfill.after_lock")
			err := tx.QueryRowContext(ctx, stmt, after, 1).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return s.db.Describe("delivery: find missing inbox", err)
			}
			owner, err := idrow.LockLive(ctx, tx, d, id)
			if errors.Is(err, ports.ErrRetired) {
				return nil
			}
			if err != nil {
				return err
			}
			_, err = s.ProvisionInbox(ctx, tx, owner)
			if errors.Is(err, channels.ErrInvalidInboxOwner) {
				// InsertInbox validates the owner before executing any SQL.
				invalid = true
				return nil
			}
			made = err == nil
			return err
		})
		if err != nil || id == 0 {
			return created, err
		}
		after = id
		if invalid {
			log.LogAttrs(ctx, slog.LevelError, "skipping invalid inbox owner", slog.Int64("identity_id", id))
		}
		if made {
			created++
		}
	}
}
