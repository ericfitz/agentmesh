// Package delivery stores sessions, subscriptions, cursors and batches.
package delivery

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Options configures the delivery store.
type Options struct {
	Inboxes            bool
	SessionRetention   time.Duration
	SessionLease       time.Duration
	CatchupMaxAge      time.Duration
	CatchupMaxMessages int
}

// Store reads and writes delivery tables.
type Store struct {
	db                 *store.DB
	channels           *channels.Store
	inboxes            bool
	sessionRetention   time.Duration
	sessionLease       time.Duration
	catchupMaxAge      time.Duration
	catchupMaxMessages int
}

var _ ports.InboxProvisioner = (*Store)(nil)
var _ ports.SessionResolver = (*Store)(nil)

// NewStore returns the delivery store over db and ch.
func NewStore(db *store.DB, ch *channels.Store, o Options) *Store {
	return &Store{
		db: db, channels: ch, inboxes: o.Inboxes,
		sessionRetention: o.SessionRetention, sessionLease: o.SessionLease,
		catchupMaxAge: o.CatchupMaxAge, catchupMaxMessages: o.CatchupMaxMessages,
	}
}

// ProvisionInbox creates owner's dm/<name> inbox and its owner subscription
// with start_seq 0 inside tx (channel-05, channel-19, delivery-14), returning
// 0 and nil when inboxes are disabled (channel-06).
func (s *Store) ProvisionInbox(ctx context.Context, tx *sql.Tx, owner access.IdentityView) (int64, error) {
	if !s.inboxes {
		return 0, nil
	}
	if s.channels == nil {
		return 0, errors.New("delivery: channel store is nil")
	}
	inboxID, err := s.channels.InsertInbox(ctx, tx, owner)
	if err != nil {
		return 0, err
	}
	d := s.db.Dialect()
	p := d.Placeholder
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO subscriptions (identity_id, channel_id, created_at, start_seq)"+ //nolint:gosec // dialect text only; values are bound
			" VALUES ("+p(1)+", "+p(2)+", "+d.Now()+", 0)",
		owner.ID(), inboxID); err != nil {
		return 0, s.db.Describe("delivery: provision inbox subscription", err)
	}
	return inboxID, nil
}
