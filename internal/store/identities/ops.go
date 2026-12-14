package identities

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// ErrReserved is returned when an operation targets the reserved server
// identity (ADR 0005 Decision 16, identity-08, identity-52).
var ErrReserved = errors.New("identities: the server identity")

// ResetTokenLifetime is the default lifetime of a credential-reset enrollment
// token (5 minutes by the database clock; ADR 0005 Decision 31, identity-52).
const ResetTokenLifetime = DefaultEnrollLifetime

const (
	agentSecretPrefix = "amsec_"
	agentSecretMinLen = len(agentSecretPrefix) + 43 // 256 bits in unpadded base64url
	agentSecretMaxLen = 256                         // matches bootstrapfile and enrollTokenMaxLen
)

// validAgentSecret reports whether raw carries the amsec_ prefix followed by
// 43 to (agentSecretMaxLen - len(prefix)) unpadded base64url characters.
func validAgentSecret(raw string) bool {
	if len(raw) < agentSecretMinLen || len(raw) > agentSecretMaxLen || !strings.HasPrefix(raw, agentSecretPrefix) {
		return false
	}
	for i := len(agentSecretPrefix); i < len(raw); i++ {
		c := raw[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// NewAgent describes a new agent identity, its initial credential, and whether
// to mint a registration access token (identity-50, identity-62, identity-67).
type NewAgent struct {
	Name     string
	ScopeID  *int64
	Method   string           // "client_secret_basic" or "private_key_jwt"
	Secret   secret.String    // set only by the bootstrap file; otherwise generated
	Keys     []credential.JWK // required for private_key_jwt; empty for client_secret_basic
	RegToken bool             // false for a bootstrap agent (identity-62)
}

// CreatedAgent is the result of CreateAgent.
type CreatedAgent struct {
	View      access.IdentityView
	CreatedAt time.Time
	InboxID   int64
	Secret    secret.String // zero for private_key_jwt
	RegToken  secret.String // zero when not asked for
}

// CreateAgent inserts an agent identity, provisions its inbox, installs its
// initial credential, and optionally mints a registration access token inside
// tx. It is the single store path shared by createIdentity, registerClient,
// bootstrap apply, and the host admin command (identity-61).
//
// Callers that also lock other rows (such as kit.LockCaller) must lock
// scopes before identities (global lock order: enroll_tokens -> scopes ->
// identities).
func (s *Store) CreateAgent(ctx context.Context, tx *sql.Tx, n NewAgent) (CreatedAgent, error) {
	var (
		rawSecret  secret.String
		secretHash string
	)
	switch n.Method {
	case credentialKindSecret:
		if len(n.Keys) > 0 {
			return CreatedAgent{}, ErrBadInput
		}
		if n.Secret.Reveal() != "" {
			if !validAgentSecret(n.Secret.Reveal()) {
				return CreatedAgent{}, ErrBadInput
			}
			rawSecret = n.Secret
			secretHash = credential.Hash(rawSecret.Reveal())
		} else {
			var err error
			rawSecret, secretHash, err = credential.New(credential.Secret)
			if err != nil {
				return CreatedAgent{}, err
			}
		}
		if !validHash(secretHash) {
			return CreatedAgent{}, ErrBadInput
		}
	case credentialKindKeys:
		if n.Secret.Reveal() != "" {
			return CreatedAgent{}, ErrBadInput
		}
		if err := credential.CheckJWKS(n.Keys); err != nil {
			return CreatedAgent{}, err
		}
	default:
		return CreatedAgent{}, ErrBadInput
	}

	v, inboxID, err := s.Create(ctx, tx, NewIdentity{
		Name:    n.Name,
		Kind:    access.Agent,
		ScopeID: n.ScopeID,
	})
	if err != nil {
		return CreatedAgent{}, err
	}

	switch n.Method {
	case credentialKindSecret:
		if err := s.SetSecret(ctx, tx, v.ID(), secretHash); err != nil {
			return CreatedAgent{}, err
		}
	case credentialKindKeys:
		if err := s.SetKeys(ctx, tx, v.ID(), n.Keys); err != nil {
			return CreatedAgent{}, err
		}
	}

	var regToken secret.String
	if n.RegToken {
		regToken, err = s.IssueRegToken(ctx, tx, v.ID())
		if err != nil {
			return CreatedAgent{}, err
		}
	}

	var createdAt time.Time
	p := s.db.Dialect().Placeholder
	if err := tx.QueryRowContext(ctx,
		"SELECT created_at FROM identities WHERE id = "+p(1), v.ID()).Scan(&createdAt); err != nil {
		return CreatedAgent{}, s.db.Describe("identities: read created_at", err)
	}

	return CreatedAgent{
		View:      v,
		CreatedAt: createdAt.UTC(),
		InboxID:   inboxID,
		Secret:    rawSecret,
		RegToken:  regToken,
	}, nil
}

// LockForReset acquires the locks required before locking identity rows for
// ResetCredential, preserving global lock order:
// lock_rows("admins") -> bound reset enroll_tokens -> identities ->
// credentials/tokens.
//
// Holding the "admins" lock row serializes multi-row lockers (concurrent
// resets and retirements) so Oracle's access-path lock order on FOR UPDATE
// cannot cycle and no new replaces=true row can be inserted between locking
// existing reset tokens and calling RevokeBoundTokens, preventing any deadlock
// with concurrent RegisterClient (LockEnrollToken -> idrow.LockLive)
// redemptions.
//
// If targetID <= 0 or no unspent reset tokens exist, LockForReset returns nil
// without leaking target existence before caller revalidation.
func (s *Store) LockForReset(ctx context.Context, tx *sql.Tx, targetID int64) error {
	if targetID <= 0 {
		return nil
	}
	d := s.db.Dialect()
	p := d.Placeholder
	if err := locks.Acquire(ctx, tx, d, "admins", store.LockWait); err != nil {
		return err
	}
	setup, suffix, reset, err := d.ForUpdate(store.LockWait)
	if err != nil {
		return err
	}
	if setup != "" {
		if _, err := tx.ExecContext(ctx, setup); err != nil {
			return s.db.Describe("identities: reset enroll lock setup", err)
		}
	}
	qerr := func() error {
		rows, err := tx.QueryContext(ctx,
			"SELECT id FROM enroll_tokens"+ //nolint:gosec // dialect text and placeholders only; values are bound
				" WHERE identity_id = "+p(1)+" AND uses_left > 0 AND revoked_at IS NULL AND replaces = "+p(2)+
				" ORDER BY id ASC"+suffix,
			targetID, d.Bool(true))
		if err != nil {
			return s.db.Describe("identities: lock bound reset tokens", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return s.db.Describe("identities: scan bound reset tokens", err)
			}
		}
		if err := rows.Err(); err != nil {
			return s.db.Describe("identities: scan bound reset tokens", err)
		}
		return nil
	}()
	if qerr != nil {
		return qerr
	}
	if reset != "" {
		if _, rerr := tx.ExecContext(ctx, reset); rerr != nil {
			return s.db.Describe("identities: reset enroll lock reset", rerr)
		}
	}
	return nil
}

// ResetCredential requires LockForReset followed by the target's identity row
// lock in tx. It revokes the target's credentials, registration access token,
// server tokens, and earlier unspent reset tokens, and issues a single-use
// reset enrollment token bound to the target (identity-52, identity-23).
func (s *Store) ResetCredential(ctx context.Context, tx *sql.Tx, target access.IdentityView) (EnrollToken, secret.String, error) {
	if target.ID() <= 0 {
		return EnrollToken{}, secret.String{}, ports.ErrNotFound
	}
	if target.Kind() == access.Server {
		return EnrollToken{}, secret.String{}, ErrReserved
	}
	if target.Retired() {
		return EnrollToken{}, secret.String{}, ports.ErrRetired
	}
	if target.Kind() != access.Agent {
		return EnrollToken{}, secret.String{}, ErrBadInput
	}

	hook.Reach(ctx, "identities.reset.after_lock")

	if err := s.RevokeCredentials(ctx, tx, target.ID()); err != nil {
		return EnrollToken{}, secret.String{}, err
	}
	if _, err := s.RevokeBoundTokens(ctx, tx, target.ID(), "", true); err != nil {
		return EnrollToken{}, secret.String{}, err
	}

	tid := target.ID()
	return s.IssueEnrollToken(ctx, tx, NewEnrollToken{
		IdentityName: target.Name(),
		IdentityID:   &tid,
		Uses:         1,
		Lifetime:     ResetTokenLifetime,
		Replaces:     true,
	})
}
