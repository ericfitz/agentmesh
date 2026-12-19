package delivery

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// FormatSessionID returns the opaque API identifier of a session row.
func FormatSessionID(id int64) string { return strconv.FormatInt(id, 10) }

// ParseSessionID accepts just the canonical positive decimal representation.
func ParseSessionID(s string) (int64, bool) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 || FormatSessionID(id) != s {
		return 0, false
	}
	return id, true
}

// OpenParams describes the caller and, for a new session, its initial position.
type OpenParams struct {
	Identity        access.IdentityView
	Hint            string
	ResumeToken     secret.String
	Backlog         string
	CatchupMessages int
}

// Opened holds the new token only for the response that issues it.
type Opened struct {
	View           access.SessionView
	ResumeToken    secret.String
	LeaseExpiresAt time.Time
	Resumed        bool
}

func (s *Store) checkLease() error {
	if s.opts.SessionLease < 5*time.Second || s.opts.SessionLease > time.Hour || s.opts.SessionRetention < time.Hour || s.opts.SessionRetention > 720*time.Hour {
		return errors.New("delivery: invalid session lease or retention")
	}
	return nil
}

// Open requires the live caller's identity lock. It serializes display-name
// allocation, subscription changes and token rotation for that identity.
func (s *Store) Open(ctx context.Context, tx *sql.Tx, params OpenParams) (Opened, error) {
	if err := s.checkLease(); err != nil {
		return Opened{}, err
	}
	if params.Identity.ID() <= 0 || params.Identity.Retired() {
		return Opened{}, ports.ErrRetired
	}
	token, hash, err := credential.New(credential.ResumeToken)
	if err != nil {
		return Opened{}, err
	}
	who := params.Identity.ID()
	if !params.ResumeToken.IsZero() {
		resumed, err := s.rotate(ctx, tx, who, credential.Hash(params.ResumeToken.Reveal()), hash)
		if err != nil {
			return Opened{}, err
		}
		if resumed {
			return s.opened(ctx, tx, who, hash, token, true)
		}
	}
	base := params.Identity.Name()
	var hint any
	if params.Hint != "" {
		base += "/" + params.Hint
		hint = params.Hint
	}
	display, err := s.displayName(ctx, tx, who, base)
	if err != nil {
		return Opened{}, err
	}
	d := s.db.Dialect()
	p := d.Placeholder
	hook.Reach(ctx, "delivery.open.before_insert")
	stmt := "INSERT INTO sessions (identity_id,display_name,hint,resume_hash,opened_at,lease_expires_at,next_batch_no,last_acked_batch,watch_generation) VALUES (" +
		p(1) + "," + p(2) + "," + p(3) + "," + p(4) + "," + d.Now() + "," + d.NowPlusMillis(p(5)) + ",1,0,0)"
	id, err := d.InsertReturningID(ctx, tx, stmt, who, display, hint, hash, s.opts.SessionLease.Milliseconds())
	if err != nil {
		return Opened{}, err
	}
	if err := s.seedCursors(ctx, tx, id, params); err != nil {
		return Opened{}, err
	}
	return s.opened(ctx, tx, who, hash, token, false)
}

// A missed token, including one that another open already rotated, falls
// through to a fresh session. Never look up a token across identities.
func (s *Store) rotate(ctx context.Context, tx *sql.Tx, who int64, oldHash, newHash string) (bool, error) {
	d := s.db.Dialect()
	p := d.Placeholder
	stmt := "UPDATE sessions SET resume_hash=" + p(1) + ",lease_expires_at=GREATEST(lease_expires_at," + d.NowPlusMillis(p(2)) + ")" +
		" WHERE identity_id=" + p(3) + " AND resume_hash=" + p(4) + " AND closed_at IS NULL AND lease_expires_at>" + d.NowPlusMillis(p(5))
	return s.changeSession(ctx, tx, stmt, newHash, s.opts.SessionLease.Milliseconds(), who, oldHash, -(store.SessionGrace + s.opts.SessionRetention).Milliseconds())
}

// Both inserts and rotations install a unique hash. Read back the exact
// expiry stored by this engine, including its timestamp precision.
func (s *Store) opened(ctx context.Context, tx *sql.Tx, who int64, hash string, token secret.String, resumed bool) (Opened, error) {
	p := s.db.Dialect().Placeholder
	var id int64
	var name string
	var lease time.Time
	if err := tx.QueryRowContext(ctx, "SELECT id,display_name,lease_expires_at FROM sessions WHERE identity_id="+p(1)+" AND resume_hash="+p(2), who, hash).Scan(&id, &name, &lease); err != nil {
		return Opened{}, s.db.Describe("delivery: opened session", err)
	}
	return Opened{View: access.NewSessionView(id, who, name, access.SessionLive), LeaseExpiresAt: lease.UTC(), ResumeToken: token, Resumed: resumed}, nil
}

func (s *Store) displayName(ctx context.Context, tx *sql.Tx, who int64, base string) (string, error) {
	d := s.db.Dialect()
	p := d.Placeholder
	//nolint:gosec // Only dialect expressions are composed. Both values are bound.
	rows, err := tx.QueryContext(ctx, "SELECT display_name FROM sessions WHERE identity_id="+p(1)+" AND closed_at IS NULL AND lease_expires_at>"+d.NowPlusMillis(p(2)), who, -(s.opts.SessionRetention + store.SessionGrace).Milliseconds())
	if err != nil {
		return "", s.db.Describe("delivery: session names", err)
	}
	defer func() { _ = rows.Close() }()
	taken := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", s.db.Describe("delivery: session name", err)
		}
		taken[name] = true
	}
	if err := rows.Err(); err != nil {
		return "", s.db.Describe("delivery: session names", err)
	}
	name := base
	for suffix := 2; taken[name]; suffix++ {
		name = base + "-" + strconv.Itoa(suffix)
	}
	return name, nil
}

// SessionView reads the caller's own stored row without renewal. A stored
// tombstone, unlike an unknown ID, still belongs to its caller on close.
func (s *Store) SessionView(ctx context.Context, q dialect.Queryer, identityID int64, sessionID string) (access.SessionView, error) {
	id, ok := ParseSessionID(sessionID)
	if !ok {
		return access.SessionView{}, ports.ErrSessionNotFound
	}
	v, _, err := s.readSession(ctx, q, identityID, id)
	return v, err
}

func (s *Store) readSession(ctx context.Context, q dialect.Queryer, who, id int64) (access.SessionView, time.Time, error) {
	d := s.db.Dialect()
	p := d.Placeholder
	var name string
	var now, lease time.Time
	var closed sql.NullTime
	err := q.QueryRowContext(ctx, "SELECT display_name,lease_expires_at,closed_at,"+d.Now()+" FROM sessions WHERE id="+p(1)+" AND identity_id="+p(2), id, who).Scan(&name, &lease, &closed, &now)
	if errors.Is(err, sql.ErrNoRows) {
		return access.SessionView{}, time.Time{}, ports.ErrSessionNotFound
	}
	if err != nil {
		return access.SessionView{}, time.Time{}, s.db.Describe("delivery: read session", err)
	}
	state := s.sessionState(lease, closed.Valid, now)
	return access.NewSessionView(id, who, name, state), lease.UTC(), nil
}

func (s *Store) sessionState(lease time.Time, closed bool, now time.Time) access.SessionState {
	if closed {
		return access.SessionGone
	}
	lapse := lease.Add(store.SessionGrace)
	switch {
	case now.Before(lapse):
		return access.SessionLive
	case now.Before(lapse.Add(s.opts.SessionRetention)):
		return access.SessionLapsed
	default:
		return access.SessionGone
	}
}

// Close requires the identity lock. A lapsed session stays resumable. A
// successful close discards only this session's delivery state (delivery-05).
func (s *Store) Close(ctx context.Context, tx *sql.Tx, identityID, sessionID int64) (bool, error) {
	n, err := s.endSessions(ctx, tx, identityID, &sessionID)
	if err != nil {
		return false, err
	}
	if n == 0 {
		_, _, err := s.readSession(ctx, tx, identityID, sessionID)
		return false, err
	}
	if _, err := counters.Bump(ctx, tx, s.db.Dialect(), counters.Watch, store.LockWait); err != nil {
		return false, err
	}
	return true, nil
}

// endSessions closes one live session, or every unclosed session when
// retiring an identity (only == nil). The caller holds the identity
// lock, which serializes all session writers. Discard the delivery rows
// in three set operations and leave the single watch bump to the caller.
func (s *Store) endSessions(ctx context.Context, tx *sql.Tx, who int64, only *int64) (int64, error) {
	d := s.db.Dialect()
	p := d.Placeholder
	//nolint:gosec // Dialect clock and placeholder only. All identifiers are fixed.
	stmt := "UPDATE sessions SET closed_at=" + d.Now() + ",pending_batch_no=NULL,watch_generation=watch_generation+1 WHERE identity_id=" + p(1) + " AND closed_at IS NULL"
	args := []any{who}
	match := " IN (SELECT id FROM sessions WHERE identity_id=" + p(1) + ")"
	target := who
	if only != nil {
		stmt += " AND id=" + p(2) + " AND lease_expires_at>" + d.NowPlusMillis(p(3))
		args = append(args, *only, -store.SessionGrace.Milliseconds())
		match = "=" + p(1)
		target = *only
	}
	result, err := tx.ExecContext(ctx, stmt, args...)
	if err != nil {
		return 0, s.db.Describe("delivery: close sessions", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, s.db.Describe("delivery: count closed sessions", err)
	}
	if n < 0 || only != nil && n > 1 {
		return 0, errors.New("delivery: unexpected closed session count")
	}
	if n == 0 {
		return 0, nil
	}
	for _, del := range []string{"DELETE FROM cursors WHERE session_id", "DELETE FROM batch_items WHERE session_id", "DELETE FROM batch_channels WHERE session_id"} {
		//nolint:gosec // Fixed statements and dialect placeholders. The id is bound.
		if _, err := tx.ExecContext(ctx, del+match, target); err != nil {
			return 0, s.db.Describe("delivery: discard session data", err)
		}
	}
	return n, nil
}

// CheckSession is a read-only preflight for operations with expensive
// preparation. A valid row still has to survive ResolveSession under lock.
func (s *Store) CheckSession(ctx context.Context, identityID int64, sessionID string) error {
	id, ok := ParseSessionID(sessionID)
	if !ok {
		return ports.ErrSessionNotFound
	}
	if err := s.checkLease(); err != nil {
		return err
	}
	// Match LockLive's error precedence if the caller retired since
	// authentication, even when the session belongs to somebody else.
	d := s.db.Dialect()
	p := d.Placeholder
	var retired, lease, closed sql.NullTime
	var now time.Time
	err := s.db.SQL().QueryRowContext(ctx, "SELECT i.retired_at,s.lease_expires_at,s.closed_at,"+d.Now()+
		" FROM identities i LEFT JOIN sessions s ON s.identity_id=i.id AND s.id="+p(1)+" WHERE i.id="+p(2), id, identityID).Scan(&retired, &lease, &closed, &now)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ports.ErrNotFound
	case err != nil:
		return s.db.Describe("delivery: check session", err)
	case retired.Valid:
		return ports.ErrRetired
	case !lease.Valid:
		return ports.ErrSessionNotFound
	}
	switch s.sessionState(lease.Time, closed.Valid, now) {
	case access.SessionLive:
		return nil
	case access.SessionLapsed:
		return ports.ErrSessionLapsed
	default:
		return ports.ErrSessionNotFound
	}
}

// ResolveSession renews a named write's session after authorization and
// before the mutation transaction. Another identity's session is invisible.
func (s *Store) ResolveSession(ctx context.Context, identityID int64, sessionID string) (access.SessionView, error) {
	hook.Reach(ctx, "delivery.resolve_session")
	id, ok := ParseSessionID(sessionID)
	if !ok {
		return access.SessionView{}, ports.ErrSessionNotFound
	}
	v, _, err := s.renew(ctx, identityID, id)
	return v, err
}

// Touch renews a live session and returns the stored expiry.
func (s *Store) Touch(ctx context.Context, identityID, sessionID int64) (time.Time, error) {
	_, lease, err := s.renew(ctx, identityID, sessionID)
	return lease, err
}

func (s *Store) renew(ctx context.Context, who, id int64) (access.SessionView, time.Time, error) {
	if err := s.checkLease(); err != nil {
		return access.SessionView{}, time.Time{}, err
	}
	var view access.SessionView
	var lease time.Time
	d := s.db.Dialect()
	p := d.Placeholder
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, d, who); err != nil {
			return err
		}
		// The end of an armed watch may be further away than one normal lease.
		stmt := "UPDATE sessions SET lease_expires_at=GREATEST(lease_expires_at," + d.NowPlusMillis(p(1)) + ")" +
			" WHERE id=" + p(2) + " AND identity_id=" + p(3) + " AND closed_at IS NULL AND lease_expires_at>" + d.NowPlusMillis(p(4))
		renewed, err := s.changeSession(ctx, tx, stmt, s.opts.SessionLease.Milliseconds(), id, who, -store.SessionGrace.Milliseconds())
		if err != nil {
			return err
		}
		view, lease, err = s.readSession(ctx, tx, who, id)
		if err != nil {
			return err
		}
		if !renewed {
			if view.State() == access.SessionLapsed {
				return ports.ErrSessionLapsed
			}
			return ports.ErrSessionNotFound
		}
		return nil
	})
	if err != nil {
		return access.SessionView{}, time.Time{}, err
	}
	return view, lease, nil
}

// changeSession applies a single-row conditional update. A failed statement
// ends the transaction; zero rows means only that the predicate missed.
func (s *Store) changeSession(ctx context.Context, tx *sql.Tx, stmt string, args ...any) (bool, error) {
	result, err := tx.ExecContext(ctx, stmt, args...)
	if err != nil {
		return false, s.db.Describe("delivery: update session", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, s.db.Describe("delivery: session count", err)
	}
	if n < 0 || n > 1 {
		return false, errors.New("delivery: unexpected session update count")
	}
	return n == 1, nil
}
