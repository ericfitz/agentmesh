package identities

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Record is the identity record returned by retireIdentity (api.Identity).
type Record struct {
	View      access.IdentityView
	CreatedAt time.Time
	RetiredAt *time.Time
}

// LockForRetire acquires the locks required before locking identity rows for
// Retire, preserving global lock order:
// lock_rows("admins") -> bound unspent enroll_tokens -> identities ->
// credentials/tokens -> sessions -> subscriptions -> channels -> watch counter.
//
// Holding lock_rows("admins") serializes concurrent retirements, credential
// resets, enrollment-token issuances, and administrator removals so the
// last-administrator guard runs under READ COMMITTED and multi-row Oracle
// FOR UPDATE locking has no cycle.
//
// If targetID <= 0 or no row exists for targetID at the time LockForRetire
// runs, LockForRetire returns found=false (after acquiring "admins" for
// targetID > 0) without leaking existence before caller revalidation. Under
// READ COMMITTED, callers MUST honor found=false and NEVER lock or retire a
// target that appears later in the same transaction without prelocking its
// bound tokens (otherwise a concurrent RevokeEnrollToken can deadlock).
func (s *Store) LockForRetire(ctx context.Context, tx *sql.Tx, targetID int64) (found bool, err error) {
	if targetID <= 0 {
		return false, nil
	}
	d := s.db.Dialect()
	p := d.Placeholder
	if err := locks.Acquire(ctx, tx, d, "admins", store.LockWait); err != nil {
		return false, err
	}
	// Identity names are immutable, so an unlocked PK lookup safely fetches
	// targetName before locking both identity_id-bound and identity_name-bound
	// unspent enrollment tokens ahead of identities.
	var targetName string
	err = tx.QueryRowContext(ctx,
		"SELECT name FROM identities WHERE id = "+p(1), //nolint:gosec // dialect placeholder only; targetID is bound
		targetID).Scan(&targetName)
	if errors.Is(err, sql.ErrNoRows) {
		hook.Reach(ctx, "identities.retire.after_lock_for_retire")
		return false, nil
	}
	if err != nil {
		return false, s.db.Describe("identities: lookup target name for retire", err)
	}
	if err := s.lockBoundTokens(ctx, tx, targetID, targetName, false); err != nil {
		return false, err
	}
	hook.Reach(ctx, "identities.retire.after_lock_for_retire")
	return true, nil
}

// Retire performs the retirement transaction inside tx (identity-51,
// identity-55 to identity-59, identity-69, identity-70, identity-43,
// identity-07, ADR 0005 Decision 56).
//
// Preconditions:
//   - Caller acquired LockForRetire and verified found == true, followed by
//     locking target's identity row (and caller's row in ascending id order
//     when called from an API handler). Callers (including the host admin
//     command) must never lock or retire a target when LockForRetire returned
//     found == false.
//   - Must run under READ COMMITTED (store.DB.InTx); never InSerializableTx,
//     whose snapshot could miss a concurrent committed administrator retirement.
//   - Only the host admin command (identity-60) may pass host = true; API
//     handlers must always pass host = false.
//
// Retiring an already-retired identity succeeds with changed = false and
// performs no writes. Retiring the server identity returns ErrReserved.
// Retiring the last live administrator with host = false returns ErrLastAdmin.
func (s *Store) Retire(ctx context.Context, tx *sql.Tx, target access.IdentityView, host bool) (v access.IdentityView, changed bool, err error) {
	if target.ID() <= 0 {
		return access.IdentityView{}, false, ports.ErrNotFound
	}
	if target.Kind() == access.Server {
		return access.IdentityView{}, false, ErrReserved
	}
	if target.Retired() {
		return target, false, nil
	}
	if s.seams.Retire == nil {
		return access.IdentityView{}, false, errors.New("identities: retirement seam not configured")
	}

	d := s.db.Dialect()
	p := d.Placeholder
	if !host && target.Admin() {
		n, cerr := s.LiveAdminCount(ctx, tx)
		if cerr != nil {
			return access.IdentityView{}, false, cerr
		}
		if n < 2 {
			return access.IdentityView{}, false, ErrLastAdmin
		}
		hook.Reach(ctx, "identities.retire.after_admin_count")
	}

	// Step 3 (identity-51, identity-55): set retired_at and clear the
	// administrator flag; admin_refs and ACL entries stay stored as history.
	if _, err := tx.ExecContext(ctx,
		"UPDATE identities SET retired_at = "+d.Now()+", admin = "+p(1)+" WHERE id = "+p(2), //nolint:gosec // dialect text and placeholders only; values are bound
		d.Bool(false), target.ID()); err != nil {
		return access.IdentityView{}, false, s.db.Describe("identities: mark retired", err)
	}

	// Step 4: set-based credential, registration token (current + grace),
	// server token, and bound enrollment token revocations (identity-57).
	if err := s.RevokeCredentials(ctx, tx, target.ID()); err != nil {
		return access.IdentityView{}, false, err
	}
	if _, err := s.RevokeBoundTokens(ctx, tx, target.ID(), target.Name(), false); err != nil {
		return access.IdentityView{}, false, err
	}

	// Steps 5-8: Stream B closes sessions, deletes subscriptions, hides inbox,
	// and bumps the watch counter last (Joint 1).
	if err := s.seams.Retire.OnRetire(ctx, tx, target.ID()); err != nil {
		return access.IdentityView{}, false, err
	}

	var scopePtr *int64
	if sc, ok := target.ScopeID(); ok {
		scopePtr = &sc
	}
	return access.NewIdentityView(target.ID(), target.Name(), target.Kind(), false, scopePtr, true), true, nil
}

// RecordByID reads the full identity record by id inside q (a transaction or
// pool). Returns ports.ErrNotFound when absent.
func (s *Store) RecordByID(ctx context.Context, q dialect.Queryer, identityID int64) (Record, error) {
	if identityID <= 0 {
		return Record{}, ports.ErrNotFound
	}
	d := s.db.Dialect()
	p := d.Placeholder
	var (
		id        int64
		name      string
		kindStr   string
		adminFlag int
		scopeID   sql.NullInt64
		createdAt time.Time
		retiredAt sql.NullTime
	)
	err := q.QueryRowContext(ctx,
		"SELECT id, name, kind, CASE WHEN admin = "+p(1)+" THEN 1 ELSE 0 END, scope_id, created_at, retired_at"+ //nolint:gosec // dialect placeholders only; values are bound
			" FROM identities WHERE id = "+p(2),
		d.Bool(true), identityID).Scan(
		&id, &name, &kindStr, &adminFlag, &scopeID, &createdAt, &retiredAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, ports.ErrNotFound
	}
	if err != nil {
		return Record{}, s.db.Describe("identities: read identity record", err)
	}
	kind := access.Kind(kindStr)
	if kind != access.Agent && kind != access.Human && kind != access.Server {
		return Record{}, errors.New("identities: unknown identity kind")
	}
	var scopePtr *int64
	if scopeID.Valid {
		sc := scopeID.Int64
		scopePtr = &sc
	}
	var retPtr *time.Time
	if retiredAt.Valid {
		rt := retiredAt.Time.UTC().Truncate(time.Millisecond)
		retPtr = &rt
	}
	return Record{
		View:      access.NewIdentityView(id, name, kind, adminFlag == 1, scopePtr, retiredAt.Valid),
		CreatedAt: createdAt.UTC().Truncate(time.Millisecond),
		RetiredAt: retPtr,
	}, nil
}
