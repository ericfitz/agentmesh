// Package identities stores identities, scopes and administrator grants.
// Foundation 4 provides the create path, scope helpers and GrantAdmin; Stream
// A adds the remaining identity operations.
package identities

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Seams holds the cross-stream dependencies of the identities store.
type Seams struct {
	Inbox  ports.InboxProvisioner
	Retire ports.Retirer // nil until Joint 2
}

// Store reads and writes identities, scopes and admin_refs.
type Store struct {
	db    *store.DB
	seams Seams
}

// NewStore returns the identities store over db and s.
func NewStore(db *store.DB, s Seams) *Store { return &Store{db: db, seams: s} }

// NewIdentity describes a new identity to insert.
type NewIdentity struct {
	Name    string
	Kind    access.Kind // agent only; anything else is ErrBadInput
	ScopeID *int64
}

// Store errors returned by the identities store.
var (
	ErrNameTaken    = errors.New("identities: name is already taken")
	ErrBadInput     = errors.New("identities: invalid input")
	ErrScopeNotOpen = errors.New("identities: scope is not open")
)

// Create inserts the identity and provisions its inbox inside tx. It validates
// the name (glossary-03, glossary-11), kind (agent only), and optional scope
// existence and state (access-34) before inserting.
//
// When ScopeID is set, Create locks the scopes row with Dialect.ForUpdate
// (store.LockWait) before inserting the identity, following the global lock
// order: lock_rows, then scopes, then identities. Future scope done and retire
// paths must lock the scopes row the same way so a concurrent Create cannot
// insert a live identity into a retiring scope.
//
// A unique violation on name returns ErrNameTaken and the caller rolls back.
func (s *Store) Create(ctx context.Context, tx *sql.Tx, n NewIdentity) (v access.IdentityView, inboxID int64, err error) {
	if n.Kind != access.Agent || !name.Valid(n.Name) {
		return access.IdentityView{}, 0, ErrBadInput
	}
	if s.seams.Inbox == nil {
		return access.IdentityView{}, 0, errors.New("identities: inbox provisioner is nil")
	}

	d := s.db.Dialect()
	p := d.Placeholder
	var scopeArg sql.NullInt64
	var scopeCopy *int64
	if n.ScopeID != nil {
		sid := *n.ScopeID
		if sid <= 0 {
			return access.IdentityView{}, 0, ports.ErrNotFound
		}
		state, err := s.lockScopeState(ctx, tx, sid)
		if err != nil {
			return access.IdentityView{}, 0, err
		}
		if state != "open" {
			return access.IdentityView{}, 0, ErrScopeNotOpen
		}
		scopeArg = sql.NullInt64{Int64: sid, Valid: true}
		scopeCopy = &sid
	}

	id, err := d.InsertReturningID(ctx, tx,
		"INSERT INTO identities (name, kind, admin, scope_id, created_at)"+
			" VALUES ("+p(1)+", "+p(2)+", "+p(3)+", "+p(4)+", "+d.Now()+")",
		n.Name, string(access.Agent), d.Bool(false), scopeArg)
	if err != nil {
		if s.db.Class(err) == dialect.UniqueViolation {
			return access.IdentityView{}, 0, ErrNameTaken
		}
		return access.IdentityView{}, 0, err // already described
	}

	hook.Reach(ctx, "identities.create.after_insert")

	v = access.NewIdentityView(id, n.Name, access.Agent, false, scopeCopy, false)
	inboxID, err = s.seams.Inbox.ProvisionInbox(ctx, tx, v)
	if err != nil {
		return access.IdentityView{}, 0, err
	}
	return v, inboxID, nil
}

func (s *Store) lockScopeState(ctx context.Context, tx *sql.Tx, scopeID int64) (string, error) {
	d := s.db.Dialect()
	setup, suffix, reset, err := d.ForUpdate(store.LockWait)
	if err != nil {
		return "", err
	}
	if setup != "" {
		if _, err := tx.ExecContext(ctx, setup); err != nil {
			return "", s.db.Describe("identities: lock scope", err)
		}
	}
	var state string
	serr := tx.QueryRowContext(ctx, "SELECT state FROM scopes WHERE id = "+d.Placeholder(1)+suffix, scopeID).Scan(&state) //nolint:gosec // dialect placeholder and suffix only; id is bound
	if serr != nil && !errors.Is(serr, sql.ErrNoRows) {
		// On Postgres tx is aborted and reset would fail too.
		return "", s.db.Describe("identities: lock scope", serr)
	}
	if reset != "" {
		if _, err := tx.ExecContext(ctx, reset); err != nil {
			return "", s.db.Describe("identities: lock scope", err)
		}
	}
	if errors.Is(serr, sql.ErrNoRows) {
		return "", ports.ErrNotFound
	}
	switch state {
	case "open", "done", "retired":
		return state, nil
	default:
		return "", errors.New("identities: unknown scope state")
	}
}

// CreateScope requires the bootstrap lock row and a negative HasFirstComponent
// check under it before claiming a prefix (access-33). It inserts an open
// scope named scopeName inside tx. It validates
// the name (glossary-03, glossary-11) before inserting and maps a duplicate
// name to ErrNameTaken.
func (s *Store) CreateScope(ctx context.Context, tx *sql.Tx, scopeName string) (id int64, err error) {
	if !name.Valid(scopeName) {
		return 0, ErrBadInput
	}
	d := s.db.Dialect()
	p := d.Placeholder
	id, err = d.InsertReturningID(ctx, tx,
		"INSERT INTO scopes (name, state, created_at) VALUES ("+p(1)+", 'open', "+d.Now()+")",
		scopeName)
	if err != nil {
		if s.db.Class(err) == dialect.UniqueViolation {
			return 0, ErrNameTaken
		}
		return 0, err // already described
	}
	return id, nil
}

// ScopeByName returns a scope's id and state, or ports.ErrNotFound when absent.
func (s *Store) ScopeByName(ctx context.Context, q dialect.Queryer, scopeName string) (id int64, state string, err error) {
	if scopeName == "" {
		return 0, "", ports.ErrNotFound
	}
	p := s.db.Dialect().Placeholder
	err = q.QueryRowContext(ctx, "SELECT id, state FROM scopes WHERE name = "+p(1), scopeName).Scan(&id, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", ports.ErrNotFound
	}
	if err != nil {
		return 0, "", s.db.Describe("identities: scope by name", err)
	}
	switch state {
	case "open", "done", "retired":
		return id, state, nil
	default:
		return 0, "", errors.New("identities: unknown scope state")
	}
}

// GrantAdmin inserts the admin_refs row (if not already present) and sets the
// identity's administrator flag. The caller must hold the admins lock row in
// tx. Refuses retired, server, or scoped identities (access-04, identity-08).
func (s *Store) GrantAdmin(ctx context.Context, tx *sql.Tx, identityID int64) error {
	if identityID <= 0 {
		return ErrBadInput
	}
	d := s.db.Dialect()
	v, err := idrow.LockLive(ctx, tx, d, identityID)
	if err != nil {
		return err
	}
	if _, scoped := v.ScopeID(); v.Kind() == access.Server || scoped {
		return ErrBadInput
	}
	p := d.Placeholder
	// Count-then-insert is race-free even without the admins lock because
	// idrow.LockLive above serializes callers on the identity row first, and
	// a second call is idempotent; do not replace this with a MERGE.
	var n int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM admin_refs WHERE identity_id = "+p(1), identityID).Scan(&n); err != nil {
		return s.db.Describe("identities: check admin ref", err)
	}
	if n == 0 {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO admin_refs (identity_id, created_at) VALUES ("+p(1)+", "+d.Now()+")", //nolint:gosec // dialect text only; id is bound
			identityID); err != nil {
			return s.db.Describe("identities: insert admin ref", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE identities SET admin = "+p(1)+" WHERE id = "+p(2), //nolint:gosec // dialect placeholders only; values are bound
		d.Bool(true), identityID); err != nil {
		return s.db.Describe("identities: set admin flag", err)
	}
	return nil
}
