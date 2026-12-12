package applier

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
)

// ErrLeaseLost is a renewal that changed no row, or a progress record whose
// fence found the lease not this run's live one: the lease expired or another
// run took it over. The run stops at once; its release is conditional on
// holder = this run, so it never touches another run's lease.
var ErrLeaseLost = errors.New("applier: the schema lease was lost (expired or taken over); no later statement ran")

// ErrTakeOverRefused is a take-over that changed no row: the lease is live,
// held by another holder than the one named, or free.
var ErrTakeOverRefused = errors.New("applier: take-over refused: the lease is not an expired lease of the named holder")

// LeaseHeldError is a plain run that found the lease held. Expired is judged
// by the database clock. The run changed nothing.
type LeaseHeldError struct {
	Holder    string
	ExpiresAt time.Time
	Expired   bool
}

func (e *LeaseHeldError) Error() string {
	if e.Expired {
		return fmt.Sprintf("applier: the schema lease is held by %q and expired at %s; "+
			"once that run has stopped, run again with --take-over %q",
			e.Holder, e.ExpiresAt.UTC().Format(time.RFC3339), e.Holder)
	}
	return fmt.Sprintf("applier: the schema lease is held by %q until %s; another apply is running",
		e.Holder, e.ExpiresAt.UTC().Format(time.RFC3339))
}

var holderPattern = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

// NewHolder returns a fresh lease holder name: "apply-" and 16 random hex
// digits, matching ^[a-z0-9-]{1,64}$.
func NewHolder() string {
	var b [8]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error
	return "apply-" + hex.EncodeToString(b[:])
}

// lockLease begins a transaction on the pinned session and locks the lease
// row by key, waiting at most the run's LockWait. It returns the row's
// holder, expiry and whether it has expired by the database clock.
func (r *run) lockLease(ctx context.Context) (tx *sql.Tx, holder sql.NullString, expiresAt time.Time, expired bool, err error) {
	tx, err = r.conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, holder, expiresAt, false, r.describe("lock the schema lease", err)
	}
	if holder, expiresAt, expired, err = r.lockLeaseIn(ctx, tx); err != nil {
		_ = tx.Rollback()
		return nil, holder, expiresAt, false, err
	}
	return tx, holder, expiresAt, expired, nil
}

// lockSQL is a ForUpdate's three parts.
type lockSQL struct{ setup, suffix, reset string }

func forUpdate(d interface {
	ForUpdate(time.Duration) (string, string, string, error)
}, wait time.Duration) (lockSQL, error) {
	var l lockSQL
	var err error
	l.setup, l.suffix, l.reset, err = d.ForUpdate(wait)
	return l, err
}

// lockLeaseIn locks the lease row by key in tx, waiting at most LockWait
// (the release's shorter wait while r.releasing).
func (r *run) lockLeaseIn(ctx context.Context, tx *sql.Tx) (holder sql.NullString, expiresAt time.Time, expired bool, err error) {
	lk := r.lk
	if r.releasing {
		lk = r.relLk
	}
	if lk.setup != "" {
		if _, err := tx.ExecContext(ctx, lk.setup); err != nil {
			return holder, expiresAt, false, r.describe("lock the schema lease", err)
		}
	}
	var exp int
	q := "SELECT holder, expires_at, CASE WHEN expires_at <= " + r.d.Now() + " THEN 1 ELSE 0 END FROM schema_lease WHERE id = 1" + lk.suffix
	serr := tx.QueryRowContext(ctx, q).Scan(&holder, &expiresAt, &exp)
	if serr != nil && !errors.Is(serr, sql.ErrNoRows) {
		// On Postgres tx is aborted and the reset would fail too.
		return holder, expiresAt, false, r.describe("lock the schema lease", serr)
	}
	if lk.reset != "" {
		if _, err := tx.ExecContext(ctx, lk.reset); err != nil {
			return holder, expiresAt, false, r.describe("lock the schema lease", err)
		}
	}
	if serr != nil {
		return holder, expiresAt, false, errors.New("applier: the schema_lease row is missing")
	}
	return holder, expiresAt, exp == 1, nil
}

// leaseUpdate locks the lease row, runs update with args and commits. It
// returns the number of rows the update changed, and the row as locked.
func (r *run) leaseUpdate(ctx context.Context, op, update string, args ...any) (n int64, held LeaseHeldError, err error) {
	tx, holder, expiresAt, expired, err := r.lockLease(ctx)
	if err != nil {
		return 0, held, err
	}
	held = LeaseHeldError{Holder: holder.String, ExpiresAt: expiresAt, Expired: expired}
	res, err := tx.ExecContext(ctx, update, args...)
	if err == nil {
		n, err = res.RowsAffected()
	}
	if err != nil {
		_ = tx.Rollback()
		return 0, held, r.describe(op, err)
	}
	if n == 0 {
		return 0, held, r.describe(op, tx.Rollback())
	}
	if err := tx.Commit(); err != nil {
		// The update may or may not have committed (a take: the caller then
		// releases, as it may hold the lease).
		return 0, held, fmt.Errorf("%w: %w", store.ErrCommitUnknown, r.describe(op, err))
	}
	return n, held, nil
}

// take takes the lease: a free one on a plain run, or, with TakeOver, the
// named holder's expired one.
func (r *run) take(ctx context.Context) error {
	ms := r.o.Lease.Milliseconds()
	p := r.d.Placeholder
	if r.o.TakeOver != "" {
		n, _, err := r.leaseUpdate(ctx, "take over the schema lease",
			"UPDATE schema_lease SET holder = "+p(1)+", expires_at = "+r.d.NowPlusMillis(p(2))+
				" WHERE id = 1 AND holder = "+p(3)+" AND expires_at <= "+r.d.Now(),
			r.o.Holder, ms, r.o.TakeOver)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrTakeOverRefused
		}
		return nil
	}
	n, held, err := r.leaseUpdate(ctx, "take the schema lease",
		"UPDATE schema_lease SET holder = "+p(1)+", expires_at = "+r.d.NowPlusMillis(p(2))+
			" WHERE id = 1 AND holder IS NULL",
		r.o.Holder, ms)
	if err != nil {
		return err
	}
	if n == 0 {
		return &held
	}
	if r.o.failTakeCommit {
		return fmt.Errorf("%w: applier: take the schema lease (test seam)", store.ErrCommitUnknown)
	}
	return nil
}

// renew extends the run's own live lease; ErrLeaseLost when no row changed.
func (r *run) renew(ctx context.Context) error {
	p := r.d.Placeholder
	n, _, err := r.leaseUpdate(ctx, "renew the schema lease",
		"UPDATE schema_lease SET expires_at = "+r.d.NowPlusMillis(p(1))+
			" WHERE id = 1 AND holder = "+p(2)+" AND expires_at > "+r.d.Now(),
		r.o.Lease.Milliseconds(), r.o.Holder)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrLeaseLost
	}
	return nil
}

// releaseTimeout bounds the release, which runs on a context of its own.
const releaseTimeout = 5 * time.Second

// releaseLockWait caps the release's wait for the lease row below
// releaseTimeout, so that a held row answers LockTimeout first. That
// guarantee holds on the pinned-session path; on the fresh-session path the
// dial and session check share the same releaseTimeout, so a slow dial can
// leave the context to end first.
const releaseLockWait = 4 * time.Second

// release frees the run's lease, so that only a run that died leaves it
// held. ctx is the release's own bounded context (releaseTimeout, independent
// of the caller's cancellation), made by Apply: on the fresh-session path it
// also bounds acquiring and checking the session, so the whole path is one
// releaseTimeout.
func (r *run) release(ctx context.Context) error {
	r.releasing = true
	defer func() { r.releasing = false }()
	_, _, err := r.leaseUpdate(ctx, "release the schema lease",
		"UPDATE schema_lease SET holder = NULL WHERE id = 1 AND holder = "+r.d.Placeholder(1), r.o.Holder)
	return err
}
