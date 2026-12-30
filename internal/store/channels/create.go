package channels

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Errors from CreateChannel. Its caller rolls back on any error.
var (
	ErrNameTaken    = errors.New("channels: name already in use")
	ErrBadName      = errors.New("channels: invalid channel name")
	ErrScopeName    = errors.New("channels: channel name and scope disagree")
	ErrScopeNotOpen = errors.New("channels: scope is not open")
	ErrACL          = errors.New("channels: invalid ACL")
	// ErrACLIdentity distinguishes an unavailable grantee from a malformed grant.
	ErrACLIdentity = fmt.Errorf("%w: identity unavailable", ErrACL)
	// ErrACLDuplicate, ErrACLRetired and ErrACLTooLarge distinguish the three
	// ChangeACL validation refusals while remaining ErrACL.
	ErrACLDuplicate = fmt.Errorf("%w: principal named more than once", ErrACL)
	ErrACLRetired   = fmt.Errorf("%w: retired identity cannot be granted permissions", ErrACL)
	ErrACLTooLarge  = fmt.Errorf("%w: exceeds 1000 entries", ErrACL)
)

func component(n string) (string, error) {
	first, _, _ := strings.Cut(n, "/")
	if first == "dm" || !name.ValidChannel(n) {
		return "", ErrBadName
	}
	return first, nil
}

// LockPrefixes takes the "bootstrap" lock row, which every scope creator and
// every channel create under an unclaimed prefix holds until commit
// (access-33). Global lock order: before any scope or identity row.
func LockPrefixes(ctx context.Context, tx *sql.Tx, db *store.DB) error {
	return locks.Acquire(ctx, tx, db.Dialect(), "bootstrap", store.LockWait)
}

// CreateScope creates an open scope unless its name is the first component of
// a live channel (ports.ErrPrefixInUse) or taken by a scope (identities.ErrNameTaken).
// The caller holds LockPrefixes.
func (s *Store) CreateScope(ctx context.Context, tx *sql.Tx, scopeName string) (int64, error) {
	used, err := s.HasFirstComponent(ctx, tx, scopeName)
	if err != nil {
		return 0, err
	}
	if used {
		return 0, ports.ErrPrefixInUse
	}
	id, err := identities.NewStore(s.db, identities.Seams{}).CreateScope(ctx, tx, scopeName)
	if err != nil {
		return 0, err
	}
	hook.Reach(ctx, "channels.create_scope.after_insert")
	return id, nil
}

// LockScopes takes the authenticated principal (nil for trusted setup only).
// A scoped caller locks only its own row, regardless of the supplied names.
// For an unscoped caller it locks matching scopes in id order before locking
// identities. If a prefix is unclaimed, serialize with the scope creators
// (LockPrefixes) and resolve it again under that lock. Otherwise a new scope
// and an unrelated channel could both claim the prefix (access-33).
// This serializes unclaimed-prefix creates until commit, including the
// identity-lock waits. Leave validation and disclosure of scope state to CreateChannel.
func LockScopes(ctx context.Context, tx *sql.Tx, db *store.DB, caller *access.Principal, names ...string) error {
	ids := identities.NewStore(db, identities.Seams{})
	if caller != nil {
		if caller.IdentityID() <= 0 {
			return access.ErrBadPrincipal
		}
		if scope, ok := caller.ScopeID(); ok {
			return ids.LockScope(ctx, tx, scope)
		}
	}
	var scopes []int64
	bootstrap := false
	for _, n := range names {
		first, err := component(n)
		if err != nil || name.Reserved(first) {
			continue
		}
		id, _, err := ids.ScopeByName(ctx, tx, first)
		if errors.Is(err, ports.ErrNotFound) && !bootstrap {
			// shortcut: every create under an unclaimed prefix takes this one
			// row, so they run one at a time; lock per prefix when creates queue.
			if err := LockPrefixes(ctx, tx, db); err != nil {
				return err
			}
			bootstrap = true
			id, _, err = ids.ScopeByName(ctx, tx, first)
		}
		if errors.Is(err, ports.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		scopes = append(scopes, id)
	}
	slices.Sort(scopes)
	for _, id := range slices.Compact(scopes) {
		if err := ids.LockScope(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// nameScope is the scope a channel name belongs to and its state (access-31),
// or none.
func (s *Store) nameScope(ctx context.Context, tx *sql.Tx, n string) (scope sql.NullInt64, state string, err error) {
	first, err := component(n)
	if err != nil || name.Reserved(first) {
		return scope, "", err
	}
	id, state, err := identities.NewStore(s.db, identities.Seams{}).ScopeByName(ctx, tx, first)
	if errors.Is(err, ports.ErrNotFound) {
		return scope, "", nil
	}
	if err != nil {
		return scope, "", err
	}
	if first == n {
		return scope, "", ErrScopeName
	}
	return sql.NullInt64{Int64: id, Valid: true}, state, nil
}

// scopeFor resolves the name even when the creator is unscoped. Check
// membership before revealing whether a matching namespace has closed.
func (s *Store) scopeFor(ctx context.Context, tx *sql.Tx, c ports.NewChannel) (sql.NullInt64, error) {
	scope, state, err := s.nameScope(ctx, tx, c.Name)
	if err != nil {
		return scope, err
	}
	if c.ScopeID != nil && (!scope.Valid || scope.Int64 != *c.ScopeID) {
		return scope, ErrScopeName
	}
	if c.CreatorID != nil {
		v, err := idrow.View(ctx, tx, s.db.Dialect(), *c.CreatorID)
		if err != nil {
			return scope, err
		}
		if v.Retired() {
			return scope, ports.ErrRetired
		}
		if v.Kind() == access.Server {
			return scope, ports.ErrNotFound
		}
		if sid, ok := v.ScopeID(); ok && (!scope.Valid || scope.Int64 != sid) {
			return scope, ErrScopeName
		}
	}
	if scope.Valid && state != "open" {
		return scope, ErrScopeNotOpen
	}
	return scope, nil
}

// CreateChannel creates a chat, task list or memory channel and its ACL
// atomically. Before calling,
// lock the namespace (LockScopes), then the creator and all named identities
// in ascending order. A nil ScopeID infers the scope from the channel name.
func (s *Store) CreateChannel(ctx context.Context, tx *sql.Tx, c ports.NewChannel) (int64, error) {
	kind := c.Kind
	switch kind {
	case "":
		kind = access.ChannelChat
	case access.ChannelChat, access.ChannelTasks, access.ChannelMemory:
	default:
		return 0, fmt.Errorf("channels: cannot create a channel of kind %q", kind)
	}
	scope, err := s.scopeFor(ctx, tx, c)
	if err != nil {
		return 0, err
	}
	acl := c.ACL
	var creator sql.NullInt64
	if c.CreatorID != nil {
		creator = sql.NullInt64{Int64: *c.CreatorID, Valid: true}
	}
	if c.DefaultACL {
		acl = []access.Entry{access.NewEntry(0, "everyone", access.Read|access.Write), access.NewEntry(0, "admins", access.Admin)}
		if creator.Valid {
			acl = append(acl, access.NewEntry(creator.Int64, "", access.Read|access.Write|access.Admin))
		}
	}
	if err := s.validateACL(ctx, tx, acl); err != nil {
		return 0, err
	}
	d := s.db.Dialect()
	p := d.Placeholder
	id, err := d.InsertReturningID(ctx, tx,
		"INSERT INTO channels (name,live_name,kind,scope_id,creator_id,created_at) VALUES ("+
			p(1)+", "+p(2)+", "+p(3)+", "+p(4)+", "+p(5)+", "+d.Now()+")", c.Name, c.Name, string(kind), scope, creator)
	if err != nil {
		if s.db.Class(err) == dialect.UniqueViolation {
			return 0, ErrNameTaken
		}
		return 0, err
	}
	hook.Reach(ctx, "channels.create.after_insert")
	if err := s.insertACL(ctx, tx, id, acl); err != nil {
		return 0, err
	}
	return id, nil
}
