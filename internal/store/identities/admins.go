package identities

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Administrator list errors.
var (
	ErrLastAdmin = errors.New("identities: cannot remove the last live administrator")
	ErrScoped    = errors.New("identities: scoped identity cannot be an administrator")
)

// AddAdmin adds an {identity} reference for identityID to admin_refs and sets
// identities.admin = true in tx (identity-40, identity-41, identity-42,
// access-04). It acquires the admins lock row first and then locks the
// identity row.
//
// Global lock order: lock_rows ("bootstrap" before "admins"), then
// enroll_tokens, scopes and identities. A caller takes the admins lock row
// while it holds no enroll_tokens or scopes lock; one that needs those too
// takes admins first, and the acquire here is then a no-op.
//
// Lock precondition: a handler that also locks identity rows via kit.LockCaller
// must acquire the admins lock row before kit.LockCaller so the global lock
// order is preserved (the second acquire inside AddAdmin is then a no-op).
//
// Returns ports.ErrNotFound if identityID does not exist, ports.ErrRetired if
// retired, ErrBadInput for the server identity, and ErrScoped for a scoped
// identity. If the reference is already present and the flag is set, nothing
// changes.
func (s *Store) AddAdmin(ctx context.Context, tx *sql.Tx, identityID int64) error {
	if identityID <= 0 {
		return ports.ErrNotFound
	}
	d := s.db.Dialect()
	if err := locks.Acquire(ctx, tx, d, "admins", store.LockWait); err != nil {
		return err
	}
	hook.Reach(ctx, "identities.admins.after_lock")

	v, err := idrow.LockLive(ctx, tx, d, identityID)
	if err != nil {
		return err
	}
	if v.Kind() == access.Server {
		return ErrBadInput
	}
	if _, scoped := v.ScopeID(); scoped {
		return ErrScoped
	}
	return s.grantAdmin(ctx, tx, v)
}

// grantAdmin inserts the admin_refs row (when absent) and sets identities.admin
// inside tx. Called only from AddAdmin while holding the admins lock row and
// the identity row lock.
func (s *Store) grantAdmin(ctx context.Context, tx *sql.Tx, v access.IdentityView) error {
	d := s.db.Dialect()
	p := d.Placeholder
	var n int64
	if err := tx.QueryRowContext(ctx,
		"SELECT count(*) FROM admin_refs WHERE identity_id = "+p(1), v.ID()).Scan(&n); err != nil {
		return s.db.Describe("identities: check admin ref", err)
	}
	if n > 0 && v.Admin() {
		return nil
	}
	if n == 0 {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO admin_refs (identity_id, created_at) VALUES ("+p(1)+", "+d.Now()+")", //nolint:gosec // dialect text and placeholder only; id is bound
			v.ID()); err != nil {
			return s.db.Describe("identities: insert admin ref", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE identities SET admin = "+p(1)+" WHERE id = "+p(2), //nolint:gosec // dialect placeholders only; values are bound
		d.Bool(true), v.ID()); err != nil {
		return s.db.Describe("identities: set admin flag", err)
	}
	return nil
}

// RemoveAdmin removes the {identity} reference for identityID from admin_refs
// and clears identities.admin in tx (identity-42, identity-43). It acquires
// the admins lock row first and then locks the identity row.
//
// Lock and isolation preconditions:
//   - The global lock order of AddAdmin applies: "bootstrap" before "admins",
//     and no enroll_tokens or scopes lock is held when "admins" is first
//     acquired.
//   - A handler that also locks identity rows via kit.LockCaller must acquire
//     the admins lock row before kit.LockCaller.
//   - Every other path that lowers the live-administrator count (retirement in
//     retire.go) must also acquire the admins lock row and enforce the guard
//     under it.
//   - Must run under READ COMMITTED (store.DB.InTx); a serializable snapshot
//     would not see concurrent committed admin removals after acquiring the lock.
//   - Only the host admin command (identity-60) may pass host = true; API
//     handlers must always pass host = false.
//
// Unless host is true, removing the last live administrator is refused with
// ErrLastAdmin (only live identities count). An absent reference changes
// nothing and returns nil.
func (s *Store) RemoveAdmin(ctx context.Context, tx *sql.Tx, identityID int64, host bool) error {
	if identityID <= 0 {
		return nil
	}
	d := s.db.Dialect()
	if err := locks.Acquire(ctx, tx, d, "admins", store.LockWait); err != nil {
		return err
	}
	hook.Reach(ctx, "identities.admins.after_lock")

	v, err := idrow.Lock(ctx, tx, d, identityID)
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}

	p := d.Placeholder
	var n int64
	if err := tx.QueryRowContext(ctx,
		"SELECT count(*) FROM admin_refs WHERE identity_id = "+p(1), identityID).Scan(&n); err != nil {
		return s.db.Describe("identities: check admin ref", err)
	}
	if n == 0 {
		return nil
	}

	if !host && !v.Retired() && v.Admin() {
		var others int64
		if err := tx.QueryRowContext(ctx,
			"SELECT count(*) FROM identities WHERE admin = "+p(1)+" AND retired_at IS NULL AND kind <> 'server' AND id <> "+p(2), //nolint:gosec // dialect placeholders only; values are bound
			d.Bool(true), identityID).Scan(&others); err != nil {
			return s.db.Describe("identities: count other live admins", err)
		}
		if others == 0 {
			return ErrLastAdmin
		}
	}

	if _, err := tx.ExecContext(ctx,
		"DELETE FROM admin_refs WHERE identity_id = "+p(1), //nolint:gosec // dialect placeholder only; id is bound
		identityID); err != nil {
		return s.db.Describe("identities: delete admin ref", err)
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE identities SET admin = "+p(1)+" WHERE id = "+p(2), //nolint:gosec // dialect placeholders only; values are bound
		d.Bool(false), identityID); err != nil {
		return s.db.Describe("identities: clear admin flag", err)
	}
	return nil
}

// LiveAdminCount returns the number of live (non-retired, non-server)
// identities whose administrator flag is set.
func (s *Store) LiveAdminCount(ctx context.Context, q dialect.Queryer) (int, error) {
	d := s.db.Dialect()
	var n int64
	if err := q.QueryRowContext(ctx,
		"SELECT count(*) FROM identities WHERE admin = "+d.Placeholder(1)+" AND retired_at IS NULL AND kind <> 'server'",
		d.Bool(true)).Scan(&n); err != nil {
		return 0, s.db.Describe("identities: live admin count", err)
	}
	return int(n), nil
}
