package delivery

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
)

// ErrOwnInbox is the channel-09 refusal, after the access decision.
var ErrOwnInbox = errors.New("delivery: the owner cannot unsubscribe from its inbox")

// ErrAgentMemory is the delivery-12 refusal even for an agent with read.
var ErrAgentMemory = errors.New("delivery: agents cannot subscribe to memory channels")

// ErrSubscriptionLimit refuses a new subscription at the identity's limit (delivery-45).
var ErrSubscriptionLimit = errors.New("delivery: subscription limit reached")

// Subscription is the identity's start and acknowledgement position.
type Subscription struct {
	ID, IdentityID, ChannelID int64
	CreatedAt                 time.Time
	StartSeq                  int64
	AckedSeq                  *int64
}

// IsSubscribed returns membership even when the caller has since lost read.
func (s *Store) IsSubscribed(ctx context.Context, q dialect.Queryer, identityID, channelID int64) (bool, error) {
	return s.channels.IsSubscribed(ctx, q, identityID, channelID)
}

// LockedSubscription binds a change to the same identity, channel and
// transaction as the final access check. The identity lock serializes all
// subscription and cursor writes, including the absent-row case.
type LockedSubscription struct {
	s          *Store
	tx         *sql.Tx
	channel    access.ChannelView
	identityID int64
	existing   Subscription
}

// Channel is the channel locked for this change.
func (l LockedSubscription) Channel() access.ChannelView { return l.channel }

// Exists reports whether the locked identity was already subscribed.
func (l LockedSubscription) Exists() bool { return l.existing.ID != 0 }

// LockSubscription requires the caller's identity row lock and, for writes
// relying on inbox owner state, the owner's row lock, both before the channel.
// The result is valid only until tx ends.
func (s *Store) LockSubscription(ctx context.Context, tx *sql.Tx, identityID, channelID int64) (LockedSubscription, error) {
	ch, err := s.channels.LockLive(ctx, tx, channelID)
	if err != nil {
		return LockedSubscription{}, err
	}
	l := LockedSubscription{s: s, tx: tx, channel: ch.View, identityID: identityID}
	p := s.db.Dialect().Placeholder
	var sub Subscription
	var ack sql.NullInt64
	err = tx.QueryRowContext(ctx, "SELECT id,created_at,start_seq,acked_seq FROM subscriptions WHERE identity_id="+p(1)+" AND channel_id="+p(2), identityID, channelID).Scan(&sub.ID, &sub.CreatedAt, &sub.StartSeq, &ack)
	if errors.Is(err, sql.ErrNoRows) {
		return l, nil
	}
	if err != nil {
		return LockedSubscription{}, s.db.Describe("delivery: load subscription", err)
	}
	sub.IdentityID, sub.ChannelID = identityID, channelID
	sub.CreatedAt = sub.CreatedAt.UTC()
	if ack.Valid {
		sub.AckedSeq = &ack.Int64
	}
	l.existing = sub
	return l, nil
}

// Subscribe requires the identity lock. A repeat preserves the existing row
// and all session positions, regardless of the requested starting point.
func (s *Store) Subscribe(ctx context.Context, tx *sql.Tx, identityID, channelID int64, fromOldest bool) (Subscription, bool, error) {
	hook.Reach(ctx, "delivery.subscribe.before_channel_lock")
	l, err := s.LockSubscription(ctx, tx, identityID, channelID)
	if err != nil {
		return Subscription{}, false, err
	}
	return l.Subscribe(ctx, fromOldest)
}

// checkLimit runs only for a new, authorized subscription. The identity lock
// serializes this count with every insert and delete for this identity.
// Use READ COMMITTED and count after acquiring the identity lock. Never
// use InSerializableTx here. Oracle's snapshot could predate the lock wait
// and let two subscriptions claim the same last slot.
// Hide releases the slot immediately, before maintenance removes the
// subscription (channel-12). Count a live channel even after a lost read.
// Only the caller's own inbox is exempt, whether or not inboxes are enabled.
func (l LockedSubscription) checkLimit(ctx context.Context) error {
	if owner, ok := l.channel.Owner(); ok && owner.ID() == l.identityID {
		return nil
	}
	limit := l.s.opts.MaxSubscriptionsPerIdentity
	if limit < 1 || limit > 100 {
		return errors.New("delivery: invalid subscription limit")
	}
	p := l.s.db.Dialect().Placeholder
	//nolint:gosec // Only a dialect placeholder is interpolated.
	stmt := "SELECT COUNT(*) FROM subscriptions s JOIN channels c ON c.id=s.channel_id" +
		" WHERE s.identity_id=" + p(1) + " AND c.live_name IS NOT NULL" +
		" AND (c.owner_id IS NULL OR c.owner_id<>s.identity_id)"
	var n int
	if err := l.tx.QueryRowContext(ctx, stmt, l.identityID).Scan(&n); err != nil {
		return l.s.db.Describe("delivery: count subscriptions", err)
	}
	if n >= limit {
		return ErrSubscriptionLimit
	}
	return nil
}

// Subscribe applies the authorized change and seeds all open or resumable
// sessions in one statement. Closed and expired sessions have no new cursor.
func (l LockedSubscription) Subscribe(ctx context.Context, fromOldest bool) (Subscription, bool, error) {
	// The caller must hold the identity lock. This read adds no lock after
	// the channel. Only humans may subscribe here (delivery-12), even via
	// a direct store call. LockCaller already excludes the server on HTTP.
	if l.channel.Kind() == access.ChannelMemory {
		caller, err := idrow.View(ctx, l.tx, l.s.db.Dialect(), l.identityID)
		if err != nil {
			return Subscription{}, false, err
		}
		if caller.Kind() != access.Human {
			return Subscription{}, false, ErrAgentMemory
		}
	}
	if l.Exists() {
		return l.existing, false, nil
	}
	if err := l.checkLimit(ctx); err != nil {
		return Subscription{}, false, err
	}
	if l.s.opts.SessionRetention < time.Hour || l.s.opts.SessionRetention > 720*time.Hour {
		return Subscription{}, false, errors.New("delivery: invalid session retention")
	}
	d := l.s.db.Dialect()
	p := d.Placeholder
	sub := Subscription{IdentityID: l.identityID, ChannelID: l.channel.ID()}
	if !fromOldest {
		// No counter lock: all sequences up to the visible value are committed.
		seq, _, err := counters.Read(ctx, l.tx, d)
		if err != nil {
			return Subscription{}, false, err
		}
		sub.StartSeq = seq
	}
	id, err := d.InsertReturningID(ctx, l.tx, "INSERT INTO subscriptions (identity_id,channel_id,created_at,start_seq) VALUES ("+p(1)+","+p(2)+","+d.Now()+","+p(3)+")", sub.IdentityID, sub.ChannelID, sub.StartSeq)
	if err != nil {
		return Subscription{}, false, err
	}
	sub.ID = id
	if err := l.tx.QueryRowContext(ctx, "SELECT created_at FROM subscriptions WHERE id="+p(1), id).Scan(&sub.CreatedAt); err != nil {
		return Subscription{}, false, l.s.db.Describe("delivery: read subscription time", err)
	}
	sub.CreatedAt = sub.CreatedAt.UTC()
	cutoff := -(l.s.opts.SessionRetention + store.SessionGrace).Milliseconds()
	stmt := "INSERT INTO cursors (session_id,subscription_id,seq) SELECT id," + p(1) + "," + p(2) + " FROM sessions WHERE identity_id=" + p(3) + " AND closed_at IS NULL AND lease_expires_at > " + d.NowPlusMillis(p(4)) //nolint:gosec // Only dialect SQL is interpolated. All values are bound.
	if _, err := l.tx.ExecContext(ctx, stmt, id, sub.StartSeq, sub.IdentityID, cutoff); err != nil {
		return Subscription{}, false, l.s.db.Describe("delivery: seed cursors", err)
	}
	return sub, true, nil
}

// Unsubscribe requires the identity row lock. A missing subscription is a no-op.
func (s *Store) Unsubscribe(ctx context.Context, tx *sql.Tx, identityID, channelID int64) (bool, error) {
	l, err := s.LockSubscription(ctx, tx, identityID, channelID)
	if err != nil {
		return false, err
	}
	return l.Unsubscribe(ctx)
}

// Unsubscribe removes the session positions before the parent subscription.
func (l LockedSubscription) Unsubscribe(ctx context.Context) (bool, error) {
	if owner, ok := l.channel.Owner(); ok && owner.ID() == l.identityID {
		return false, ErrOwnInbox
	}
	if !l.Exists() {
		return false, nil
	}
	p := l.s.db.Dialect().Placeholder
	if _, err := l.tx.ExecContext(ctx, "DELETE FROM cursors WHERE subscription_id="+p(1), l.existing.ID); err != nil { //nolint:gosec // Only the dialect placeholder is interpolated.
		return false, l.s.db.Describe("delivery: remove cursors", err)
	}
	if _, err := l.tx.ExecContext(ctx, "DELETE FROM subscriptions WHERE id="+p(1), l.existing.ID); err != nil { //nolint:gosec // Only the dialect placeholder is interpolated.
		return false, l.s.db.Describe("delivery: unsubscribe", err)
	}
	return true, nil
}
