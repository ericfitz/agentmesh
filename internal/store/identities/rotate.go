package identities

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// RotateCredential re-checks regToken under the caller-held identity row lock
// (idrow.LockLive), then replaces the agent's credential and registration
// access token and deletes all of its server tokens inside tx (identity-25,
// identity-67).
//
// When method is empty, the current credential's kind applies. Returns
// ErrTokenInvalid when regToken no longer matches a live registration access
// token for identityID, ErrMethodFixed when method differs from the current
// credential kind, and ErrBadInput or credential.ErrBadKeys for invalid
// credential metadata.
func (s *Store) RotateCredential(
	ctx context.Context,
	tx *sql.Tx,
	identityID int64,
	regToken secret.String,
	method string,
	keys []credential.JWK,
) (CreatedAgent, error) {
	if identityID <= 0 || regToken.IsZero() {
		return CreatedAgent{}, ErrTokenInvalid
	}

	regView, err := s.LookupRegToken(ctx, tx, regToken.Reveal())
	if err != nil {
		return CreatedAgent{}, err
	}
	if !regView.Valid() || regView.IdentityID() != identityID {
		return CreatedAgent{}, ErrTokenInvalid
	}

	cur, err := s.ValidCredential(ctx, tx, identityID)
	if errors.Is(err, ports.ErrNotFound) {
		return CreatedAgent{}, ErrTokenInvalid
	}
	if err != nil {
		return CreatedAgent{}, err
	}

	if method == "" {
		method = cur.Kind
	}
	if method != cur.Kind {
		return CreatedAgent{}, ErrMethodFixed
	}

	var (
		rawSecret  secret.String
		secretHash string
	)
	switch cur.Kind {
	case credentialKindSecret:
		if len(keys) > 0 {
			return CreatedAgent{}, ErrBadInput
		}
		rawSecret, secretHash, err = credential.New(credential.Secret)
		if err != nil {
			return CreatedAgent{}, err
		}
	case credentialKindKeys:
		if len(keys) == 0 {
			return CreatedAgent{}, credential.ErrBadKeys
		}
		if err := credential.CheckJWKS(keys); err != nil {
			return CreatedAgent{}, err
		}
	default:
		return CreatedAgent{}, ErrBadInput
	}

	if err := s.RevokeCredentials(ctx, tx, identityID); err != nil {
		return CreatedAgent{}, err
	}

	switch cur.Kind {
	case credentialKindSecret:
		if err := s.SetSecret(ctx, tx, identityID, secretHash); err != nil {
			return CreatedAgent{}, err
		}
	case credentialKindKeys:
		if err := s.SetKeys(ctx, tx, identityID, keys); err != nil {
			return CreatedAgent{}, err
		}
	}

	newRegToken, err := s.IssueRegToken(ctx, tx, identityID)
	if err != nil {
		return CreatedAgent{}, err
	}

	v, err := idrow.View(ctx, tx, s.db.Dialect(), identityID)
	if err != nil {
		return CreatedAgent{}, err
	}
	var createdAt time.Time
	p := s.db.Dialect().Placeholder
	if err := tx.QueryRowContext(ctx,
		"SELECT created_at FROM identities WHERE id = "+p(1), identityID).Scan(&createdAt); err != nil {
		return CreatedAgent{}, s.db.Describe("identities: read rotated agent created_at", err)
	}

	return CreatedAgent{
		View:      v,
		CreatedAt: createdAt.UTC().Truncate(time.Millisecond),
		Secret:    rawSecret,
		RegToken:  newRegToken,
	}, nil
}
