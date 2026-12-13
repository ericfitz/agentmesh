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
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

// Agent is a fixture agent identity with a valid raw server token.
type Agent struct {
	ID      int64
	Name    string
	Token   string // a raw server token, valid for an hour
	InboxID int64  // 0 when inboxes are disabled
}

type agentConfig struct {
	admin   bool
	scopeID *int64
	name    string
}

// AgentOption configures NewAgent.
type AgentOption func(*agentConfig)

// WithAdmin grants the agent administrator privileges through GrantAdmin.
func WithAdmin() AgentOption {
	return func(c *agentConfig) { c.admin = true }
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

	raw, hash, err := tokens.New()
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
			if err := ids.GrantAdmin(ctx, tx, v.ID()); err != nil {
				return err
			}
		} else {
			if _, err := idrow.LockLive(ctx, tx, d, v.ID()); err != nil {
				return err
			}
		}
		_, _, err = tokStore.Insert(ctx, tx, v.ID(), hash, time.Hour)
		return err
	}); err != nil {
		t.Fatalf("fixture.NewAgent(%q): %v", name, env.DB.Describe("fixture: new agent", err))
	}

	return Agent{
		ID:      v.ID(),
		Name:    v.Name(),
		Token:   raw,
		InboxID: inboxID,
	}
}

// NewScope creates an open scope named name through identities.CreateScope.
func NewScope(t *testing.T, env *storetest.Env, name string) int64 {
	t.Helper()
	// Bound fixture DB writes so a stuck duplicate-name wait fails fast rather
	// than hanging until go test -timeout.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
	defer cancel()
	ids := newIdentitiesStore(env.DB)
	var id int64
	if err := env.DB.InTx(ctx, func(tx *sql.Tx) error {
		var err error
		id, err = ids.CreateScope(ctx, tx, name)
		return err
	}); err != nil {
		t.Fatalf("fixture.NewScope(%q): %v", name, env.DB.Describe("fixture: new scope", err))
	}
	return id
}

// NewChannel creates a channel; body lands in Task B.1.
func NewChannel(t *testing.T, _ *storetest.Env, _ Agent, _ ...access.Entry) int64 {
	t.Helper()
	t.Fatal("fixture.NewChannel is not wired until Task B.1")
	return 0
}

// OpenSession opens a delivery session; body lands in Task B.6.
func OpenSession(t *testing.T, _ *storetest.Env, _ Agent) (sessionID string) {
	t.Helper()
	t.Fatal("fixture.OpenSession is not wired until Task B.6")
	return ""
}
