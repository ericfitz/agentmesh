//go:build store || apitest

// Package fixture mints test identities, scopes, channels and sessions through
// the real store code instead of hand-written SQL.
package fixture

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

// Agent is a fixture agent identity with a valid raw server token.
type Agent struct {
	ID      int64
	Name    string
	Token   string // a raw server token, valid for an hour
	InboxID int64  // the inbox channel; fixtures always enable inboxes
}

type agentConfig struct {
	admin   bool
	human   bool
	scopeID *int64
	name    string
}

// AgentOption configures NewAgent.
type AgentOption func(*agentConfig)

// WithAdmin grants the agent administrator privileges through AddAdmin.
func WithAdmin() AgentOption {
	return func(c *agentConfig) { c.admin = true }
}

// WithHuman makes the identity a human, by hand: creating one is not built yet.
func WithHuman() AgentOption {
	return func(c *agentConfig) { c.human = true }
}

// WithScope places the agent inside scope id.
func WithScope(id int64) AgentOption {
	return func(c *agentConfig) {
		v := id
		c.scopeID = &v
	}
}

// WithName sets the agent's exact name (default: env.Unique("agent")).
func WithName(n string) AgentOption {
	return func(c *agentConfig) { c.name = n }
}

func newIdentitiesStore(db *store.DB) *identities.Store {
	ch := channels.NewStore(db)
	del := delivery.NewStore(db, ch, delivery.Options{Inboxes: true})
	return identities.NewStore(db, identities.Seams{Inbox: del})
}

// NewAgent creates an agent identity, provisions its inbox, optionally grants
// administrator privileges, and mints a one-hour server token through the real
// stores.
func NewAgent(t *testing.T, env *storetest.Env, opts ...AgentOption) Agent {
	t.Helper()
	var cfg agentConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	name := cfg.name
	if name == "" {
		name = env.Unique("agent")
	}

	raw, hash, err := credential.New(credential.ServerToken)
	if err != nil {
		t.Fatalf("fixture.NewAgent: mint token: %v", err)
	}

	// Bound fixture DB writes so a stuck duplicate-name wait fails fast rather
	// than hanging until go test -timeout.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
	defer cancel()
	ids := newIdentitiesStore(env.DB)
	tokStore := tokens.NewStore(env.DB)
	d := env.DB.Dialect()

	var (
		v       access.IdentityView
		inboxID int64
	)
	if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
		if cfg.admin {
			if err := locks.Acquire(ctx, tx, d, "admins", store.LockWait); err != nil {
				return err
			}
		}
		var err error
		v, inboxID, err = ids.Create(ctx, tx, identities.NewIdentity{
			Name:    name,
			Kind:    access.Agent,
			ScopeID: cfg.scopeID,
		})
		if err != nil {
			return err
		}
		if cfg.admin {
			if err := ids.AddAdmin(ctx, tx, v.ID()); err != nil {
				return err
			}
		} else {
			if _, err := idrow.LockLive(ctx, tx, d, v.ID()); err != nil {
				return err
			}
		}
		if _, _, err = tokStore.Insert(ctx, tx, v.ID(), hash, time.Hour); err != nil || !cfg.human {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE identities SET kind = 'human' WHERE id = "+d.Placeholder(1), v.ID()) //nolint:gosec // dialect placeholder only
		return err
	}); err != nil {
		t.Fatalf("fixture.NewAgent(%q): %v", name, env.DB.Describe("fixture: new agent", err))
	}

	return Agent{
		ID:      v.ID(),
		Name:    v.Name(),
		Token:   raw.Reveal(),
		InboxID: inboxID,
	}
}

// NewScope creates an open scope named name through channels.CreateScope.
func NewScope(t *testing.T, env *storetest.Env, name string) int64 {
	t.Helper()
	// Bound fixture DB writes so a stuck duplicate-name wait fails fast rather
	// than hanging until go test -timeout.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
	defer cancel()
	var id int64
	if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
		if err := channels.LockPrefixes(ctx, tx, env.DB); err != nil {
			return err
		}
		var err error
		id, err = channels.NewStore(env.DB).CreateScope(ctx, tx, name)
		return err
	}); err != nil {
		t.Fatalf("fixture.NewScope(%q): %v", name, env.DB.Describe("fixture: new scope", err))
	}
	return id
}

// NewChannel creates a chat in the creator's namespace. No ACL argument
// selects the default; a non-nil empty slice selects an empty ACL.
func NewChannel(t *testing.T, env *storetest.Env, creator Agent, acl ...access.Entry) int64 {
	t.Helper()
	return newChannel(t, env, creator, access.ChannelChat, acl)
}

// NewTaskList is NewChannel for a channel of kind tasks.
func NewTaskList(t *testing.T, env *storetest.Env, creator Agent, acl ...access.Entry) int64 {
	t.Helper()
	return newChannel(t, env, creator, access.ChannelTasks, acl)
}

// NewCleanedTaskList is NewTaskList for a store test that writes tasks: its
// task rows and messages are removed when the test ends.
func NewCleanedTaskList(t *testing.T, env *storetest.Env, creator Agent) int64 {
	t.Helper()
	ch := NewTaskList(t, env, creator)
	p := env.DB.Dialect().Placeholder(1)
	mine := " WHERE task_id IN (SELECT id FROM tasks WHERE channel_id = " + p + ")"
	cleanup(t, env, ch,
		"DELETE FROM search_items WHERE id IN (SELECT search_id FROM tasks WHERE channel_id = "+p+")",
		"DELETE FROM messages WHERE channel_id = "+p,
		"DELETE FROM task_revision_refs"+mine,
		"DELETE FROM task_revision_maps"+mine,
		"DELETE FROM task_revisions"+mine,
		"DELETE FROM tasks WHERE channel_id = "+p+" AND parent_id IS NOT NULL",
		"DELETE FROM tasks WHERE channel_id = "+p)
	return ch
}

// NewMemoryChannel is NewChannel for a channel of kind memory. Its memory rows
// and messages are removed when the test ends.
func NewMemoryChannel(t *testing.T, env *storetest.Env, creator Agent, acl ...access.Entry) int64 {
	t.Helper()
	ch := newChannel(t, env, creator, access.ChannelMemory, acl)
	p := env.DB.Dialect().Placeholder(1)
	mine := " WHERE memory_id IN (SELECT id FROM memories WHERE channel_id = " + p + ")"
	cleanup(t, env, ch,
		"DELETE FROM search_items WHERE id IN (SELECT search_id FROM memories WHERE channel_id = "+p+")",
		"DELETE FROM messages WHERE channel_id = "+p,
		"DELETE FROM memory_revision_tags"+mine,
		"DELETE FROM memory_revision_maps"+mine,
		"DELETE FROM memory_revisions"+mine,
		"DELETE FROM memories WHERE channel_id = "+p)
	return ch
}

// cleanup runs stmts, each bound to the channel, in one transaction when the
// test ends: the foreign key to a search row is checked at the commit.
func cleanup(t *testing.T, env *storetest.Env, ch int64, stmts ...string) {
	t.Helper()
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		tx, err := env.Owner.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(env.DB.Describe("fixture: channel cleanup", err))
		}
		defer func() { _ = tx.Rollback() }()
		for _, q := range stmts {
			if _, err := tx.ExecContext(ctx, q, ch); err != nil {
				t.Fatal(env.DB.Describe("fixture: channel cleanup", err))
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(env.DB.Describe("fixture: channel cleanup", err))
		}
	})
}

func newChannel(t *testing.T, env *storetest.Env, creator Agent, kind access.ChannelKind, acl []access.Entry) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	db := env.DB
	v, err := tokens.NewStore(db).Lookup(ctx, credential.Hash(creator.Token))
	if err != nil {
		t.Fatal(err)
	}
	if v.IdentityID() != creator.ID {
		t.Fatal("token does not name creator")
	}
	n := "general/" + env.Unique(string(kind))
	if sid, ok := v.ScopeID(); ok {
		var prefix string
		if err := db.SQL().QueryRowContext(ctx, "SELECT name FROM scopes WHERE id = "+db.Dialect().Placeholder(1), sid).Scan(&prefix); err != nil {
			t.Fatal(db.Describe("fixture: channel scope", err))
		}
		n = prefix + "/" + env.Unique(string(kind))
	}
	ids := []int64{creator.ID}
	for _, e := range acl {
		if e.IdentityID() > 0 {
			ids = append(ids, e.IdentityID())
		}
	}
	var id int64
	if err := db.InTx(ctx, func(tx *sql.Tx) error {
		if err := channels.LockScopes(ctx, tx, db, &v, n); err != nil {
			return err
		}
		if _, err := idrow.LockAll(ctx, tx, db.Dialect(), ids...); err != nil {
			return err
		}
		var err error
		id, err = channels.NewStore(db).CreateChannel(ctx, tx, ports.NewChannel{Name: n, Kind: kind, CreatorID: &creator.ID, DefaultACL: acl == nil, ACL: acl})
		return err
	}); err != nil {
		t.Fatalf("fixture: new %s channel: %v", kind, err)
	}
	return id
}

// OpenSession opens a new session with the default delivery settings.
func OpenSession(t *testing.T, env *storetest.Env, a Agent) string {
	t.Helper()
	db := env.DB
	s := delivery.NewStore(db, channels.NewStore(db), delivery.Options{
		Inboxes: true, SessionLease: time.Minute, SessionRetention: 24 * time.Hour, MaxSessionsPerIdentity: 10,
		CatchupMaxAge: 24 * time.Hour, CatchupMaxMessages: 100,
	})
	var out delivery.Opened
	if err := db.InTx(t.Context(), func(tx *sql.Tx) error {
		v, err := idrow.LockLive(t.Context(), tx, db.Dialect(), a.ID)
		if err != nil {
			return err
		}
		out, err = s.Open(t.Context(), tx, delivery.OpenParams{Identity: v})
		return err
	}); err != nil {
		t.Fatalf("fixture.OpenSession: %v", err)
	}
	return delivery.FormatSessionID(out.View.ID())
}

// MoveSessionLease sets the test session's expiry relative to the database clock.
func MoveSessionLease(t *testing.T, env *storetest.Env, id int64, offset time.Duration) {
	t.Helper()
	d := env.DB.Dialect()
	p := d.Placeholder
	//nolint:gosec // Only dialect expressions are composed. The offset and IDs are bound.
	if _, err := env.Owner.ExecContext(t.Context(), "UPDATE sessions SET lease_expires_at="+d.NowPlusMillis(p(1))+" WHERE id="+p(2), offset.Milliseconds(), id); err != nil {
		t.Fatal(err)
	}
}

// ReadSessionLease reads the stored expiry without renewing the lease.
func ReadSessionLease(t *testing.T, db *store.DB, id int64) time.Time {
	t.Helper()
	var v time.Time
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT lease_expires_at FROM sessions WHERE id="+db.Dialect().Placeholder(1), id).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}
