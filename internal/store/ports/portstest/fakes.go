// Package portstest holds a recording fake of each ports interface, for unit
// tests of handlers only. A fake answers from its exported fields and records
// every call under a mutex.
package portstest

import (
	"context"
	"database/sql"
	"sync"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Inbox fakes ports.InboxProvisioner.
type Inbox struct {
	mu     sync.Mutex
	ID     int64
	Err    error
	Owners []access.IdentityView
}

// ProvisionInbox records owner and answers ID and Err.
func (f *Inbox) ProvisionInbox(_ context.Context, _ *sql.Tx, owner access.IdentityView) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Owners = append(f.Owners, owner)
	return f.ID, f.Err
}

// Retire fakes ports.Retirer.
type Retire struct {
	mu  sync.Mutex
	Err error
	IDs []int64
}

// OnRetire records identityID and answers Err.
func (f *Retire) OnRetire(_ context.Context, _ *sql.Tx, identityID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.IDs = append(f.IDs, identityID)
	return f.Err
}

// Reset fakes ports.CredentialResetter.
type Reset struct {
	mu  sync.Mutex
	Err error
	IDs []int64
}

// OnCredentialReset records identityID and answers Err.
func (f *Reset) OnCredentialReset(_ context.Context, _ *sql.Tx, identityID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.IDs = append(f.IDs, identityID)
	return f.Err
}

// ResolvedSession is one recorded ResolveSession call.
type ResolvedSession struct {
	IdentityID int64
	SessionID  string
}

// Sessions fakes ports.SessionResolver.
type Sessions struct {
	mu      sync.Mutex
	View    access.SessionView
	Err     error
	Resolve []ResolvedSession
	Check   []ResolvedSession
}

// CheckSession records the read separately from renewals.
func (f *Sessions) CheckSession(_ context.Context, id int64, header string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Check = append(f.Check, ResolvedSession{id, header})
	return f.Err
}

// ResolveSession records its arguments and answers View and Err.
func (f *Sessions) ResolveSession(_ context.Context, identityID int64, sessionID string) (access.SessionView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Resolve = append(f.Resolve, ResolvedSession{identityID, sessionID})
	return f.View, f.Err
}

// Channels fakes ports.ChannelCreator.
type Channels struct {
	mu        sync.Mutex
	ID        int64
	Name      string
	FirstSeen bool
	Err       error
	Created   []ports.NewChannel
	Firsts    []string
}

// CreateChannel records c and answers ID and Err.
func (f *Channels) CreateChannel(_ context.Context, _ *sql.Tx, c ports.NewChannel) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Created = append(f.Created, c)
	return f.ID, f.Err
}

// LiveName answers Name and Err.
func (f *Channels) LiveName(context.Context, dialect.Queryer, int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Name, f.Err
}

// HasFirstComponent records first and answers FirstSeen and Err.
func (f *Channels) HasFirstComponent(_ context.Context, _ dialect.Queryer, first string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Firsts = append(f.Firsts, first)
	return f.FirstSeen, f.Err
}

// Idem fakes ports.Idempotency: it calls authorize (twice for a replay), then do with a nil
// transaction, and answers what do answers; Replay and Err override.
type Idem struct {
	mu       sync.Mutex
	Result   ports.IdemResult // answered, with replayed true, when Replay is set
	Replay   bool
	Err      error
	Requests []ports.IdemRequest
}

// Run records r. With Replay set it answers Result without calling do.
func (f *Idem) Run(ctx context.Context, r ports.IdemRequest, authorize func(context.Context) error,
	do func(context.Context, *sql.Tx) (ports.IdemResult, error)) (ports.IdemResult, bool, error) {
	f.mu.Lock()
	f.Requests = append(f.Requests, r)
	replay, result, err := f.Replay, f.Result, f.Err
	f.mu.Unlock()
	if err != nil {
		return ports.IdemResult{}, false, err
	}
	if err := authorize(ctx); err != nil {
		return ports.IdemResult{}, false, err
	}
	if replay {
		if err := authorize(ctx); err != nil {
			return ports.IdemResult{}, false, err
		}
		return result, true, nil
	}
	res, err := do(ctx, nil)
	return res, false, err
}

var (
	_ ports.InboxProvisioner   = (*Inbox)(nil)
	_ ports.Retirer            = (*Retire)(nil)
	_ ports.CredentialResetter = (*Reset)(nil)
	_ ports.SessionResolver    = (*Sessions)(nil)
	_ ports.ChannelCreator     = (*Channels)(nil)
	_ ports.Idempotency        = (*Idem)(nil)
)
