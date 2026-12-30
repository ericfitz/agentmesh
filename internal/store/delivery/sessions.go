package delivery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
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

// shortcut: revisit this cap when team sizes are defined. At 100 subscriptions,
// 200 sessions plus one inbox per session allow 20,200 cursors (Decision 60).
const maxUnclosed = 200

// ErrSessionLimit means the request needs an unavailable live or unclosed slot.
var ErrSessionLimit = errors.New("delivery: session limit reached")

// ErrUnclosedSessionLimit is the ErrSessionLimit of the unclosed cap
// (delivery-46). A plain ErrSessionLimit is the live cap (delivery-47).
var ErrUnclosedSessionLimit = fmt.Errorf("%w: unclosed", ErrSessionLimit)

// Open requires the live caller's identity lock. It serializes display-name
// allocation, subscription changes and token rotation for that identity.
func (s *Store) Open(ctx context.Context, tx *sql.Tx, params OpenParams) (Opened, error) {
	if err := s.checkLease(); err != nil {
		return Opened{}, err
	}
	if params.Identity.ID() <= 0 || params.Identity.Retired() {
		return Opened{}, ports.ErrRetired
	}
	limit := s.opts.MaxSessionsPerIdentity
	if limit < 1 || limit > min(100, maxUnclosed) {
		return Opened{}, errors.New("delivery: invalid live session limit")
	}
	token, hash, err := credential.New(credential.ResumeToken)
	if err != nil {
		return Opened{}, err
	}
	who := params.Identity.ID()
	d := s.db.Dialect()
	p := d.Placeholder
	// Read the clock in this transaction. The identity lock serializes cleanup
	// and resume, which use complementary predicates at the same millisecond.
	var now time.Time
	if err := tx.QueryRowContext(ctx, "SELECT "+d.Now()+" FROM identities WHERE id="+p(1), who).Scan(&now); err != nil {
		return Opened{}, s.db.Describe("delivery: read session clock", err)
	}
	liveCutoff := now.UTC().Truncate(time.Millisecond).Add(-store.SessionGrace)
	cutoff := liveCutoff.Add(-s.opts.SessionRetention)
	// Decide even a missed-token refusal without issuing a write. The unique
	// resume hash can match at most one of the caller's unclosed sessions.
	var oldHash string
	if !params.ResumeToken.IsZero() {
		oldHash = credential.Hash(params.ResumeToken.Reveal())
	}
	var total, expired int64
	var live int
	var lease sql.NullTime
	//nolint:gosec // Only dialect placeholders and the UTC bind expression.
	counts := "SELECT COUNT(*),COUNT(CASE WHEN lease_expires_at<=" + d.TimeParam(p(1)) + " THEN 1 END),COUNT(CASE WHEN lease_expires_at>" + d.TimeParam(p(2)) + " THEN 1 END),MAX(CASE WHEN resume_hash=" + p(3) + " THEN lease_expires_at END) FROM sessions WHERE identity_id=" + p(4) + " AND closed_at IS NULL"
	if err := tx.QueryRowContext(ctx, counts, cutoff, liveCutoff, oldHash, who).Scan(&total, &expired, &live, &lease); err != nil {
		return Opened{}, s.db.Describe("delivery: count sessions", err)
	}
	if total > maxUnclosed {
		return Opened{}, s.sessionOverflow(ctx, who, total)
	}
	// A live resume reuses its slot even after the limit was lowered.
	resumeCutoff := cutoff
	if live >= limit {
		resumeCutoff = liveCutoff
	}
	resumed := oldHash != "" && lease.Valid && lease.Time.After(resumeCutoff)
	if resumed {
		ok, err := s.rotate(ctx, tx, who, oldHash, hash, resumeCutoff)
		if err != nil {
			return Opened{}, err
		}
		if !ok {
			return Opened{}, errors.New("delivery: locked session changed during resume")
		}
	} else if live >= limit {
		return Opened{}, ErrSessionLimit
	} else if total-expired >= maxUnclosed {
		return Opened{}, ErrUnclosedSessionLimit
	}
	// No expired session can hold a watch. No global wake is needed.
	if expired > 0 {
		if _, err := s.endSessions(ctx, tx, who, nil, &cutoff); err != nil {
			return Opened{}, err
		}
	}
	if resumed {
		// The rotation replaces every hold on this session (delivery-32).
		// Read the result before taking the shared counter lock last.
		// shortcut: revisit the shared watch counter if the re-arm burst
		// in #226 causes a lock timeout on a concurrent resume.
		out, err := s.opened(ctx, tx, who, hash, token, true)
		if err != nil {
			return Opened{}, err
		}
		if _, err := counters.Bump(ctx, tx, d, counters.Watch, store.LockWait); err != nil {
			return Opened{}, err
		}
		return out, nil
	}
	base := params.Identity.Name()
	var hint any
	if params.Hint != "" {
		base += "/" + params.Hint
		hint = params.Hint
	}
	display, err := s.displayName(ctx, tx, who, base, cutoff)
	if err != nil {
		return Opened{}, err
	}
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
	hook.Reach(ctx, "delivery.open.after_cursors")
	return s.opened(ctx, tx, who, hash, token, false)
}

// A missed token, including one that another open already rotated, falls
// through to a fresh session. Never look up a token across identities.
func (s *Store) rotate(ctx context.Context, tx *sql.Tx, who int64, oldHash, newHash string, cutoff time.Time) (bool, error) {
	d := s.db.Dialect()
	p := d.Placeholder
	stmt := "UPDATE sessions SET watch_generation=watch_generation+1,resume_hash=" + p(1) + ",lease_expires_at=GREATEST(lease_expires_at," + d.NowPlusMillis(p(2)) + ")" +
		" WHERE identity_id=" + p(3) + " AND resume_hash=" + p(4) + " AND closed_at IS NULL AND lease_expires_at>" + d.TimeParam(p(5))
	return s.changeSession(ctx, tx, stmt, newHash, s.opts.SessionLease.Milliseconds(), who, oldHash, cutoff)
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

func (s *Store) displayName(ctx context.Context, tx *sql.Tx, who int64, base string, cutoff time.Time) (string, error) {
	d := s.db.Dialect()
	p := d.Placeholder
	//nolint:gosec // Only dialect expressions are composed. Both values are bound.
	rows, err := tx.QueryContext(ctx, "SELECT display_name FROM sessions WHERE identity_id="+p(1)+" AND closed_at IS NULL AND lease_expires_at>"+d.TimeParam(p(2)), who, cutoff)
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

// Close ends a live or lapsed session under the identity lock and discards
// only that session’s delivery state (delivery-05).
func (s *Store) Close(ctx context.Context, tx *sql.Tx, identityID, sessionID int64) (bool, error) {
	n, err := s.endSessions(ctx, tx, identityID, &sessionID, nil)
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

func (s *Store) sessionOverflow(ctx context.Context, who, n int64) error {
	const message = "delivery: session cleanup exceeds limit"
	if s.opts.Log != nil {
		s.opts.Log.LogAttrs(ctx, slog.LevelError, message, slog.Int64("identity_id", who), slog.Int64("count", n))
	}
	return errors.New(message)
}

// endSessions targets one owned session, expired sessions, or all unclosed
// sessions at retirement. Under the identity lock the same predicate selects
// the children and their parents until the last statement marks them closed.
// Every writer of delivery children, including Receive, must hold this
// identity lock before writing or it could repopulate a closed session.
func (s *Store) endSessions(ctx context.Context, tx *sql.Tx, who int64, only *int64, cutoff *time.Time) (int64, error) {
	d := s.db.Dialect()
	p := d.Placeholder
	where := " WHERE identity_id=" + p(1) + " AND closed_at IS NULL"
	args := []any{who}
	if only != nil {
		where += " AND id=" + p(2)
		args = append(args, *only)
	} else if cutoff != nil {
		where += " AND lease_expires_at<=" + d.TimeParam(p(2))
		args = append(args, *cutoff)
	}
	// Read one extra id to detect a broken cap before deleting children.
	//nolint:gosec // Fixed predicates and dialect placeholders.
	query := "SELECT id FROM sessions" + where + d.Limit(p(len(args)+1))
	rows, err := tx.QueryContext(ctx, query, append(args, maxUnclosed+1)...)
	if err != nil {
		return 0, s.db.Describe("delivery: select ending sessions", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, s.db.Describe("delivery: scan ending session", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, s.db.Describe("delivery: read ending sessions", err)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	if len(ids) > maxUnclosed {
		return 0, s.sessionOverflow(ctx, who, int64(len(ids)))
	}
	// Keep one statement shape per child table. Repeating the final
	// id fills a short IN list without matching any additional rows.
	const chunkSize = 100
	for chunk := range slices.Chunk(ids, chunkSize) {
		var padded [chunkSize]int64
		for i := range padded {
			padded[i] = chunk[min(i, len(chunk)-1)]
		}
		q := receiveQuery{dialect.Binder{D: d}}
		match := " IN " + q.ids(padded[:])
		for child := range dialect.SessionChildCount {
			//nolint:gosec // Closed set of hints and tables. All ids are bound.
			del := "DELETE " + d.SessionChildHint(child) + "FROM " + child.Table() + " WHERE session_id" + match
			if _, err := tx.ExecContext(ctx, del, q.Args...); err != nil {
				return 0, s.db.Describe("delivery: discard session data", err)
			}
		}
	}
	//nolint:gosec // Dialect clock and fixed predicates with bound values.
	stmt := "UPDATE sessions SET closed_at=" + d.Now() + ",pending_batch_no=NULL,watch_generation=watch_generation+1" + where
	result, err := tx.ExecContext(ctx, stmt, args...)
	if err != nil {
		return 0, s.db.Describe("delivery: close sessions", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, s.db.Describe("delivery: count closed sessions", err)
	}
	// A writer outside the lock protocol could violate the cap. Never
	// commit a truncated child cleanup with a complete parent update.
	if n > maxUnclosed {
		return 0, s.sessionOverflow(ctx, who, n)
	}
	if n != int64(len(ids)) {
		const message = "delivery: unexpected closed session count"
		if s.opts.Log != nil {
			s.opts.Log.LogAttrs(ctx, slog.LevelError, message, slog.Int64("identity_id", who), slog.Int64("count", n))
		}
		return 0, errors.New(message)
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
func (s *Store) changeSession(ctx context.Context, tx dialect.Execer, stmt string, args ...any) (bool, error) {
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
