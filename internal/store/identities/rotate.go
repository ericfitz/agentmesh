package identities

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// MaxRegTokenGrace is the upper bound on the registration access token overlap
// window (ADR 0005 Decision 43, identity-72). Enforced here as well as in
// config so a wiring bug cannot store a longer deadline.
const MaxRegTokenGrace = 15 * time.Minute

// RotatedAgent is the result of RotateCredential, carrying the newly issued
// credentials alongside whether the current token or one inside its overlap
// window authorized the update (ADR 0005 Decision 47).
type RotatedAgent struct {
	CreatedAgent
	TokenSource RegTokenSource
}

// RotateCredential re-checks regToken under the caller-held identity row lock
// (idrow.LockLive), then replaces the agent's credential and registration
// access token, deletes all of its server tokens, and when grace > 0 opens an
// overlap window on the presented token inside tx (identity-25, identity-67,
// identity-72).
//
// Writers' lock rule (identity-72): a transaction that inserts, updates or
// deletes a reg_tokens row must first take the owning agent's identities row
// lock (idrow.LockLive), and touch reg_tokens only after it. On Oracle, an
// unguarded UPDATE or DELETE meeting a modified row waits without limit; the
// identity row lock is the one bounded wait (store.LockWait).
//
// When method is empty, the current credential's kind applies. Returns
// ErrTokenInvalid when regToken no longer matches a current or in-window
// registration access token for identityID, ErrMethodFixed when method differs
// from the current credential kind, and ErrBadInput or credential.ErrBadKeys
// for invalid credential metadata or a negative/sub-millisecond grace window.
func (s *Store) RotateCredential(
	ctx context.Context,
	tx *sql.Tx,
	identityID int64,
	regToken secret.String,
	method string,
	keys []credential.JWK,
	grace time.Duration,
) (RotatedAgent, error) {
	if grace < 0 || grace > MaxRegTokenGrace || (grace > 0 && grace.Milliseconds() <= 0) {
		return RotatedAgent{}, ErrBadInput
	}
	if identityID <= 0 || regToken.IsZero() {
		return RotatedAgent{}, ErrTokenInvalid
	}

	regView, tokenSource, err := s.lookupRegToken(ctx, tx, regToken.Reveal())
	if err != nil {
		return RotatedAgent{}, err
	}
	if !regView.Valid() || regView.IdentityID() != identityID {
		return RotatedAgent{}, ErrTokenInvalid
	}

	cur, err := s.ValidCredential(ctx, tx, identityID)
	if errors.Is(err, ports.ErrNotFound) {
		return RotatedAgent{}, ErrTokenInvalid
	}
	if err != nil {
		return RotatedAgent{}, err
	}

	if method == "" {
		method = cur.Kind
	}
	if method != cur.Kind {
		return RotatedAgent{}, ErrMethodFixed
	}

	var (
		rawSecret  secret.String
		secretHash string
	)
	switch cur.Kind {
	case credentialKindSecret:
		if len(keys) > 0 {
			return RotatedAgent{}, ErrBadInput
		}
		rawSecret, secretHash, err = credential.New(credential.Secret)
		if err != nil {
			return RotatedAgent{}, err
		}
	case credentialKindKeys:
		if len(keys) == 0 {
			return RotatedAgent{}, credential.ErrBadKeys
		}
		if err := credential.CheckJWKS(keys); err != nil {
			return RotatedAgent{}, err
		}
	default:
		return RotatedAgent{}, ErrBadInput
	}

	if err := s.RevokeCredentials(ctx, tx, identityID); err != nil {
		return RotatedAgent{}, err
	}

	switch cur.Kind {
	case credentialKindSecret:
		if err := s.SetSecret(ctx, tx, identityID, secretHash); err != nil {
			return RotatedAgent{}, err
		}
	case credentialKindKeys:
		if err := s.SetKeys(ctx, tx, identityID, keys); err != nil {
			return RotatedAgent{}, err
		}
	}

	newRegToken, err := s.IssueRegToken(ctx, tx, identityID)
	if err != nil {
		return RotatedAgent{}, err
	}

	d := s.db.Dialect()
	p := d.Placeholder
	if grace > 0 {
		res, err := tx.ExecContext(ctx,
			"UPDATE reg_tokens SET grace_until = "+d.NowPlusMillis(p(1))+ //nolint:gosec // dialect text and placeholders only; values are bound
				" WHERE token_hash = "+p(2)+" AND identity_id = "+p(3),
			grace.Milliseconds(), credential.Hash(regToken.Reveal()), identityID)
		if err != nil {
			return RotatedAgent{}, s.db.Describe("identities: open reg token grace window", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return RotatedAgent{}, s.db.Describe("identities: reg token grace rows affected", err)
		}
		if n != 1 {
			return RotatedAgent{}, fmt.Errorf("identities: open reg token grace updated %d rows, want 1", n)
		}
	}

	v, err := idrow.View(ctx, tx, d, identityID)
	if err != nil {
		return RotatedAgent{}, err
	}
	var createdAt time.Time
	if err := tx.QueryRowContext(ctx,
		"SELECT created_at FROM identities WHERE id = "+p(1), identityID).Scan(&createdAt); err != nil {
		return RotatedAgent{}, s.db.Describe("identities: read rotated agent created_at", err)
	}

	return RotatedAgent{
		CreatedAgent: CreatedAgent{
			View:      v,
			CreatedAt: createdAt.UTC().Truncate(time.Millisecond),
			Secret:    rawSecret,
			RegToken:  newRegToken,
		},
		TokenSource: tokenSource,
	}, nil
}
