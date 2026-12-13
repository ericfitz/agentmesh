package identities

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
)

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
