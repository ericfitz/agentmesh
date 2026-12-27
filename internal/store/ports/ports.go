// Package ports holds the seams between the two streams of part 2: interfaces
// that one stream's store code implements and the other's calls, with the
// errors they share. Unwired.go gives the server a stand-in for each until
// the real implementation lands.
package ports

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// The errors the seams share.
var (
	ErrNotFound        = errors.New("ports: not found")
	ErrRetired         = errors.New("ports: the identity is retired")
	ErrSessionNotFound = errors.New("ports: no such session")
	ErrSessionLapsed   = errors.New("ports: the session has lapsed")
	ErrKeyInUse        = errors.New("ports: the key is in use")
	ErrKeyMismatch     = errors.New("ports: the key was used with another request")
	// ErrPrefixInUse refuses a scope named like a live channel's first component (access-33).
	ErrPrefixInUse = errors.New("ports: the name is the first component of a channel")
)

// InboxProvisioner creates an identity's inbox.
type InboxProvisioner interface {
	// ProvisionInbox creates dm/<name> and its owner's subscription inside tx,
	// and returns 0 and nil when inboxes are disabled. The caller holds the identity row's lock.
	ProvisionInbox(ctx context.Context, tx *sql.Tx, owner access.IdentityView) (inboxID int64, err error)
}

// Retirer is Stream B's half of an identity's retirement.
type Retirer interface {
	// OnRetire is the Stream B half of the retirement transaction (Joint 1).
	OnRetire(ctx context.Context, tx *sql.Tx, identityID int64) error
}

// CredentialResetter is the delivery half of a credential reset.
type CredentialResetter interface {
	// OnCredentialReset ends every unclosed session of the identity inside the
	// reset transaction. The caller holds the identity lock. It touches no
	// subscription and no inbox.
	OnCredentialReset(ctx context.Context, tx *sql.Tx, identityID int64) error
}

// ErrNoStore answers a request that needs the store on a server built over none.
var ErrNoStore = errors.New("ports: no store is wired")

// SessionResolver resolves the Agentmesh-Session header.
type SessionResolver interface {
	// CheckSession rejects a missing, foreign, closed or lapsed session without
	// renewing. A successful check never replaces the locked ResolveSession.
	CheckSession(ctx context.Context, identityID int64, sessionID string) error
	// ResolveSession checks an Agentmesh-Session value for the identity:
	// ErrSessionNotFound, ErrSessionLapsed, or the live session. After the
	// operation's access check it renews only a live session, before the write
	// transaction (delivery-08).
	ResolveSession(ctx context.Context, identityID int64, sessionID string) (access.SessionView, error)
}

// NewChannel is a channel to create.
type NewChannel struct {
	Name       string
	Kind       access.ChannelKind // chat, tasks or memory; the zero value means chat
	ScopeID    *int64
	CreatorID  *int64 // nil for general and for a bootstrap channel
	DefaultACL bool   // true: access-17's default; false: exactly ACL, which may be empty
	ACL        []access.Entry
}

// ChannelCreator creates channels and scopes, and answers the bootstrap apply's read.
type ChannelCreator interface {
	// CreateChannel requires namespace locks before identity locks. For scoped callers lock
	// only their own scope. Otherwise hold bootstrap for unclaimed prefixes, then matching
	// scopes in id order. Lock creator and ACL identities last (idrow.LockAll). A nil ScopeID
	// infers the scope from the first component.
	CreateChannel(ctx context.Context, tx *sql.Tx, c NewChannel) (id int64, err error)
	// LiveName returns the channel's live name: ErrNotFound for a hidden or missing channel.
	LiveName(ctx context.Context, q dialect.Queryer, id int64) (name string, err error)
	// CreateScope creates an open scope: ErrPrefixInUse when a live channel's
	// name has scopeName as its first component (access-33). The caller holds
	// the "bootstrap" lock row.
	CreateScope(ctx context.Context, tx *sql.Tx, scopeName string) (id int64, err error)
}

// IdemRequest identifies one idempotent request.
type IdemRequest struct {
	IdentityID  int64
	Operation   string // snake_case (api-06)
	Key         string // "" when the request carries none
	Fingerprint [32]byte
}

// IdemResult is the stored outcome of an idempotent request.
type IdemResult struct {
	Status       int   // the HTTP status of the first answer
	ID, Seq, Ref int64 // the object's id; a message's seq; a send's thread_root
	Time         time.Time
	Problem      *problem.Error // a completed non-retryable error (api-52)
}

// Idempotency runs a mutation once per key.
//
// authorize repeats the object decision (the scope gate and visibility), not
// only authentication, so a stored result is never replayed to a caller who can
// no longer see the object (api-51). Run never stores a not_found, forbidden or
// unauthenticated Problem (api-52, ADR 0005 Decision 32): such a result is rolled
// back and returned as an error, and the next request with the key runs again.
type Idempotency interface {
	// Run calls authorize first, and again before it returns a replay, since the receipt lookup can
	// wait: build it with kit.Authorizer, which re-reads the caller. A fresh run calls do in one
	// transaction; a result without a Problem commits with its receipt; a result with a Problem is rolled
	// back and its receipt stored apart. A replay returns the stored result and replayed true without
	// calling do. An error from do rolls back and stores nothing.
	Run(ctx context.Context, r IdemRequest, authorize func(ctx context.Context) error,
		do func(ctx context.Context, tx *sql.Tx) (IdemResult, error)) (res IdemResult, replayed bool, err error)
}
