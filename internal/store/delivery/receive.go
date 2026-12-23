package delivery

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// ReceiveParams selects a batch. Caller comes from the locked identity.
// Settings is the handler's current access configuration.
// A zero Count uses the default. A nil Filter includes all subscriptions.
type ReceiveParams struct {
	Caller     access.Principal
	Settings   access.Settings
	SessionID  int64
	Ack        string
	Count      int
	IncludeOwn bool
	Filter     []int64
}

// Gap reports the range skipped by this session when it opened.
type Gap struct {
	ChannelID, FromSeq, ToSeq int64
	Reason                    string
}

// Batch has a token whenever an acknowledgement is pending, even when
// the only progress was passing over this session's own messages.
type Batch struct {
	Token    string
	Messages []messages.Message
	Gaps     []Gap
}

// ErrBadAck refuses a malformed, foreign or not-yet-issued batch token.
var ErrBadAck = errors.New("delivery: the ack names no batch of this session")

type batchState struct {
	next, last int64
	pending    sql.NullInt64
}

func batchToken(session, number int64) string {
	return "b_" + FormatSessionID(session) + "." + strconv.FormatInt(number, 10)
}

// A pending token wins before the acknowledged high-water mark is tested.
// Issued numbers are contiguous, start at one and never change on resume.
func (state batchState) judge(session int64, ack string) (bool, error) {
	if ack == "" {
		return false, nil
	}
	_, part, ok := strings.Cut(ack, ".")
	n, err := strconv.ParseInt(part, 10, 64)
	if !ok || err != nil || n <= 0 || batchToken(session, n) != ack {
		return false, ErrBadAck
	}
	if state.pending.Valid && n == state.pending.Int64 {
		return true, nil
	}
	if n <= state.last {
		return false, nil
	}
	return false, ErrBadAck
}

// Receive requires the caller's live identity lock and a rollback on error.
// The session lock covers renewal, acknowledgement, selection and hand-out.
// A pending batch keeps its original selection regardless of new filters.
// Plain UPDATE and DELETE have no lock timeout on Oracle. All writers of
// subscriptions, cursors and batches must hold this same identity lock.
// Before writing the session we also hold its bounded row lock.
func (s *Store) Receive(ctx context.Context, tx *sql.Tx, p ReceiveParams) (Batch, error) {
	return s.receive(ctx, tx, p)
}

func (s *Store) receive(ctx context.Context, tx dialect.Execer, p ReceiveParams) (Batch, error) {
	if err := s.checkLease(); err != nil {
		return Batch{}, err
	}
	if p.Count == 0 {
		p.Count = 20
	}
	if p.Count < 1 || p.Count > 100 || len(p.Filter) > 100 {
		return Batch{}, errors.New("delivery: invalid receive bounds")
	}
	state, err := s.lockBatch(ctx, tx, p.Caller.IdentityID(), p.SessionID)
	if err != nil {
		return Batch{}, err
	}
	advance, err := state.judge(p.SessionID, p.Ack)
	if err != nil {
		return Batch{}, err
	}
	if advance {
		if err := s.acknowledge(ctx, tx, p); err != nil {
			return Batch{}, err
		}
		state.last = state.pending.Int64
		state.pending = sql.NullInt64{}
	}
	var out Batch
	if state.pending.Valid {
		out, err = s.pendingBatch(ctx, tx, p)
	} else {
		var moved bool
		out, moved, err = s.newBatch(ctx, tx, p)
		if err == nil && moved {
			state.pending = sql.NullInt64{Int64: state.next, Valid: true}
			state.next++
		}
	}
	if err != nil {
		return Batch{}, err
	}
	if state.pending.Valid {
		out.Token = batchToken(p.SessionID, state.pending.Int64)
	}
	if err := s.saveBatch(ctx, tx, p, state); err != nil {
		return Batch{}, err
	}
	return out, nil
}

func (s *Store) lockBatch(ctx context.Context, tx dialect.Execer, who, id int64) (batchState, error) {
	d := s.db.Dialect()
	setup, suffix, reset, err := d.ForUpdate(store.LockWait)
	if err != nil {
		return batchState{}, err
	}
	if setup != "" {
		if _, err := tx.ExecContext(ctx, setup); err != nil {
			return batchState{}, s.db.Describe("delivery: set receive lock timeout", err)
		}
	}
	p := d.Placeholder
	var state batchState
	stmt := "SELECT next_batch_no,last_acked_batch,pending_batch_no FROM sessions WHERE id=" + p(1) + " AND identity_id=" + p(2) + suffix
	err = tx.QueryRowContext(ctx, stmt, id, who).Scan(&state.next, &state.last, &state.pending)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return batchState{}, s.db.Describe("delivery: lock session", err)
	}
	if reset != "" {
		if _, e := tx.ExecContext(ctx, reset); e != nil {
			return batchState{}, s.db.Describe("delivery: reset receive lock timeout", e)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return batchState{}, ports.ErrSessionNotFound
	}
	// Read the clock after any wait, under the same lock as the batch numbers.
	v, _, err := s.readSession(ctx, tx, who, id)
	if err != nil {
		return batchState{}, err
	}
	switch v.State() {
	case access.SessionLive:
		return state, nil
	case access.SessionLapsed:
		return batchState{}, ports.ErrSessionLapsed
	default:
		return batchState{}, ports.ErrSessionNotFound
	}
}

// The session is locked, but its lease may have lapsed since lockBatch.
// One update publishes the new batch numbers and renews even an idle call.
// Preserve any armed lease. Receive never replaces a held watch.
func (s *Store) saveBatch(ctx context.Context, tx dialect.Execer, req ReceiveParams, b batchState) error {
	d := s.db.Dialect()
	p := d.Placeholder
	stmt := "UPDATE sessions SET next_batch_no=" + p(1) + ",last_acked_batch=" + p(2) + ",pending_batch_no=" + p(3) +
		",lease_expires_at=GREATEST(lease_expires_at," + d.NowPlusMillis(p(4)) + ") WHERE id=" + p(5) + " AND identity_id=" + p(6) +
		" AND closed_at IS NULL AND lease_expires_at>" + d.NowPlusMillis(p(7))
	res, err := tx.ExecContext(ctx, stmt, b.next, b.last, b.pending, s.opts.SessionLease.Milliseconds(), req.SessionID, req.Caller.IdentityID(), -store.SessionGrace.Milliseconds())
	if err != nil {
		return s.db.Describe("delivery: save batch", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return s.db.Describe("delivery: count updated sessions", err)
	}
	if n == 0 {
		return ports.ErrSessionLapsed
	}
	if n != 1 {
		return errors.New("delivery: unexpected session update count")
	}
	return nil
}

// Judge access again at acknowledgement, even without an intervening
// hand-out and even on a channel which only passed over own messages.
func (s *Store) acknowledge(ctx context.Context, tx dialect.Execer, req ReceiveParams) error {
	streams, err := s.readable(ctx, tx, req, 0, true)
	if err != nil {
		return err
	}
	for group := range slices.Chunk(streams, 1000) {
		ids := make([]int64, len(group))
		for i, v := range group {
			ids[i] = v.subscription
		}
		if err := s.advance(ctx, tx, req, ids); err != nil {
			return err
		}
	}
	for _, stmt := range []string{"DELETE FROM batch_items WHERE session_id=", "DELETE FROM batch_channels WHERE session_id="} {
		if _, err := tx.ExecContext(ctx, stmt+s.db.Dialect().Placeholder(1), req.SessionID); err != nil {
			return s.db.Describe("delivery: clear acknowledged batch", err)
		}
	}
	return nil
}

// ids are the readable original batch_channels subscription ids. An
// unsubscribe removes the matching cursor, and a new subscription to the
// same channel always has a different id. Neither position may go backward.
func (s *Store) advance(ctx context.Context, tx dialect.Execer, req ReceiveParams, ids []int64) error {
	const target = "CASE WHEN b.held_below_seq IS NULL THEN b.end_seq ELSE b.held_below_seq-1 END"
	q := receiveQuery{d: s.db.Dialect()}
	//nolint:gosec // Fixed SQL and dialect placeholders. All ids are bound.
	cursor := "UPDATE cursors c SET seq=GREATEST(c.seq,COALESCE((SELECT " + target + " FROM batch_channels b WHERE b.session_id=c.session_id AND b.subscription_id=c.subscription_id),c.seq)),gap_from_seq=NULL" +
		" WHERE c.session_id=" + q.bind(req.SessionID) + " AND c.subscription_id IN " + q.ids(ids)
	if _, err := tx.ExecContext(ctx, cursor, q.args...); err != nil {
		return s.db.Describe("delivery: advance cursors", err)
	}
	q.args = nil
	//nolint:gosec // Fixed SQL and dialect placeholders. All ids are bound.
	mark := "UPDATE subscriptions s SET acked_seq=GREATEST(COALESCE(s.acked_seq,0),COALESCE((SELECT " + target + " FROM batch_channels b WHERE b.session_id=" + q.bind(req.SessionID) + " AND b.subscription_id=s.id),s.acked_seq,0))" +
		" WHERE s.identity_id=" + q.bind(req.Caller.IdentityID()) + " AND s.id IN " + q.ids(ids) +
		" AND EXISTS (SELECT 1 FROM cursors c WHERE c.session_id=" + q.bind(req.SessionID) + " AND c.subscription_id=s.id)"
	if _, err := tx.ExecContext(ctx, mark, q.args...); err != nil {
		return s.db.Describe("delivery: advance acknowledged marks", err)
	}
	return nil
}
