// Package identities stores identities, scopes and administrator grants.
package identities

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Seams holds the cross-stream dependencies of the identities store.
type Seams struct {
	Inbox  ports.InboxProvisioner
	Retire ports.Retirer
	Reset  ports.CredentialResetter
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
	var state string
	found, err := store.LockRead(ctx, tx, d, store.LockWait, "identities: lock scope", func(suffix string) error {
		return tx.QueryRowContext(ctx, "SELECT state FROM scopes WHERE id = "+d.Placeholder(1)+suffix, scopeID).Scan(&state) //nolint:gosec // dialect placeholder and suffix only; id is bound
	})
	if err != nil {
		return "", err
	}
	if !found {
		return "", ports.ErrNotFound
	}
	if err := checkScopeState(state); err != nil {
		return "", err
	}
	return state, nil
}

// checkScopeState refuses a stored state this server does not know.
func checkScopeState(state string) error {
	switch state {
	case "open", "done", "retired":
		return nil
	default:
		return errors.New("identities: unknown scope state")
	}
}

// CreateScope requires the bootstrap lock row and a negative HasFirstComponent
// check under it before claiming a prefix (access-33). It inserts an open
// scope named scopeName inside tx. It validates
// the name (glossary-03, glossary-11) before inserting and maps a duplicate
// name to ErrNameTaken. The scope's dependency counter (counters.TaskGraph)
// comes with it.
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
	if err := counters.Create(ctx, tx, d, counters.TaskGraph(id)); err != nil {
		return 0, err
	}
	return id, nil
}

// Scope is a scope's row.
type Scope struct {
	ID                int64
	Name, State       string
	CreatedAt         time.Time
	DoneAt, RetiredAt *time.Time
}

// ScopeByID returns a scope, or ports.ErrNotFound when absent.
func (s *Store) ScopeByID(ctx context.Context, q dialect.Queryer, id int64) (Scope, error) {
	out, err := scanScope(q.QueryRowContext(ctx, "SELECT "+scopeColumns+" FROM scopes WHERE id = "+s.db.Dialect().Placeholder(1), id).Scan) //nolint:gosec // constant columns and a dialect placeholder
	if errors.Is(err, sql.ErrNoRows) {
		return Scope{}, ports.ErrNotFound
	}
	if err != nil {
		return Scope{}, s.db.Describe("identities: scope by id", err)
	}
	out.ID = id
	return out, nil
}

const scopeColumns = "name, state, created_at, done_at, retired_at"

func scanScope(scan func(dest ...any) error) (Scope, error) {
	var out Scope
	var done, retired sql.NullTime
	if err := scan(&out.Name, &out.State, &out.CreatedAt, &done, &retired); err != nil {
		return Scope{}, err
	}
	if err := checkScopeState(out.State); err != nil {
		return Scope{}, err
	}
	if done.Valid {
		out.DoneAt = &done.Time
	}
	if retired.Valid {
		out.RetiredAt = &retired.Time
	}
	return out, nil
}

// ScopeByName returns a scope's id and state, or ports.ErrNotFound when absent.
func (s *Store) ScopeByName(ctx context.Context, q dialect.Queryer, scopeName string) (id int64, state string, err error) {
	if !name.ValidComponent(scopeName) {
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
	if err := checkScopeState(state); err != nil {
		return 0, "", err
	}
	return id, state, nil
}
