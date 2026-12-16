package identities

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Registration modes (identity-10).
const (
	ModeOpen       = "open"
	ModeEnrollment = "enrollment"
)

// Registration errors returned by Store.Register.
var (
	ErrNameReserved  = errors.New("identities: name is reserved")
	ErrTokenName     = errors.New("identities: name does not match enrollment token binding")
	ErrTokenRequired = errors.New("identities: enrollment token required")
	ErrMethodFixed   = errors.New("identities: credential method cannot be changed")
)

// Registration describes a dynamic client registration request (RFC 7591,
// identity-10 to identity-14, identity-52).
type Registration struct {
	Name   string
	Method string // "" defaults to "client_secret_basic"
	Keys   []credential.JWK
	Token  secret.String // the enrollment token presented; zero in open mode without one
}

// Registered is the outcome of Store.Register.
type Registered struct {
	Agent    CreatedAgent
	Replaced bool // true when a replaces token replaced an existing identity's credential
}

// Register performs the whole dynamic client registration inside tx
// (identity-10 to identity-14, identity-52, identity-67, access-34).
//
// Global lock order is preserved in every branch: enroll_tokens -> scopes ->
// identities. Any error leaves tx for the caller to roll back so a failed
// registration never consumes a token use.
func (s *Store) Register(ctx context.Context, tx *sql.Tx, r Registration, mode string) (Registered, error) {
	if mode != ModeOpen && mode != ModeEnrollment {
		return Registered{}, ErrBadInput
	}

	var (
		hasToken = !r.Token.IsZero()
		peeked   EnrollToken
		err      error
	)
	if !hasToken {
		if mode == ModeEnrollment {
			return Registered{}, ErrTokenRequired
		}
	} else {
		peeked, err = s.PeekEnrollToken(ctx, tx, r.Token.Reveal())
		if err != nil {
			return Registered{}, err
		}
	}

	method := r.Method
	if method == "" {
		method = credentialKindSecret
	}
	switch method {
	case credentialKindSecret:
		if r.Keys != nil {
			return Registered{}, ErrBadInput
		}
	case credentialKindKeys:
		if err := credential.CheckJWKS(r.Keys); err != nil {
			return Registered{}, err
		}
	default:
		return Registered{}, ErrBadInput
	}

	if hasToken && peeked.Replaces {
		return s.registerReplace(ctx, tx, r, method, peeked)
	}
	return s.registerNew(ctx, tx, r, method, hasToken, peeked)
}

func (s *Store) registerReplace(ctx context.Context, tx *sql.Tx, r Registration, method string, peeked EnrollToken) (Registered, error) {
	if peeked.IdentityID == nil || *peeked.IdentityID <= 0 {
		return Registered{}, ErrTokenInvalid
	}

	// Hook runs after PeekEnrollToken and before SpendEnrollToken (TestRule_identity_13).
	hook.Reach(ctx, "identity.register.before_spend")

	// Global lock order: lock the enroll_tokens row before locking the target
	// identity row so concurrent reset_credential / retire cannot deadlock.
	if err := s.LockEnrollToken(ctx, tx, peeked.ID); err != nil {
		return Registered{}, err
	}

	v, err := idrow.LockLive(ctx, tx, s.db.Dialect(), *peeked.IdentityID)
	if errors.Is(err, ports.ErrNotFound) || errors.Is(err, ports.ErrRetired) {
		return Registered{}, ErrTokenInvalid
	}
	if err != nil {
		return Registered{}, err
	}
	if v.Kind() != access.Agent {
		return Registered{}, ErrTokenInvalid
	}
	if r.Name != v.Name() {
		return Registered{}, ErrTokenName
	}
	if err := s.checkBootstrapBoundKind(ctx, tx, v.ID(), method); err != nil {
		return Registered{}, err
	}

	if _, err := s.SpendEnrollToken(ctx, tx, r.Token.Reveal()); err != nil {
		return Registered{}, err
	}
	if err := s.RevokeCredentials(ctx, tx, v.ID()); err != nil {
		return Registered{}, err
	}

	var rawSecret secret.String
	switch method {
	case credentialKindSecret:
		var hash string
		rawSecret, hash, err = credential.New(credential.Secret)
		if err != nil {
			return Registered{}, err
		}
		if err := s.SetSecret(ctx, tx, v.ID(), hash); err != nil {
			return Registered{}, err
		}
	case credentialKindKeys:
		if err := s.SetKeys(ctx, tx, v.ID(), r.Keys); err != nil {
			return Registered{}, err
		}
	}

	regToken, err := s.IssueRegToken(ctx, tx, v.ID())
	if err != nil {
		return Registered{}, err
	}

	var createdAt time.Time
	p := s.db.Dialect().Placeholder
	if err := tx.QueryRowContext(ctx,
		"SELECT created_at FROM identities WHERE id = "+p(1), v.ID()).Scan(&createdAt); err != nil {
		return Registered{}, s.db.Describe("identities: read replaced agent created_at", err)
	}

	return Registered{
		Agent: CreatedAgent{
			View:      v,
			CreatedAt: createdAt.UTC().Truncate(time.Millisecond),
			Secret:    rawSecret,
			RegToken:  regToken,
		},
		Replaced: true,
	}, nil
}

// checkBootstrapBoundKind enforces Decision 33: an identity bound by a
// bootstrap_bindings row keeps its existing credential kind across
// reset_credential (including admin-initiated resets). Caller holds the
// target identity's row lock in tx.
func (s *Store) checkBootstrapBoundKind(ctx context.Context, tx *sql.Tx, identityID int64, method string) error {
	d := s.db.Dialect()
	p := d.Placeholder
	var bound int
	err := tx.QueryRowContext(ctx,
		"SELECT 1 FROM bootstrap_bindings WHERE entry_kind = 'identity' AND object_id = "+p(1), //nolint:gosec // dialect placeholder only; values are bound
		identityID).Scan(&bound)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return s.db.Describe("identities: check bootstrap binding", err)
	}
	var currentKind string
	err = tx.QueryRowContext(ctx,
		"SELECT kind FROM credentials WHERE identity_id = "+p(1)+" ORDER BY created_at DESC, id DESC"+d.Limit(p(2)), //nolint:gosec // dialect text and placeholders only; values are bound
		identityID, 1).Scan(&currentKind)
	if errors.Is(err, sql.ErrNoRows) {
		// Deny by default if a bootstrap-bound identity has no prior credential row.
		return ErrMethodFixed
	}
	if err != nil {
		return s.db.Describe("identities: read prior credential kind", err)
	}
	if currentKind != method {
		return ErrMethodFixed
	}
	return nil
}

func (s *Store) registerNew(ctx context.Context, tx *sql.Tx, r Registration, method string, hasToken bool, peeked EnrollToken) (Registered, error) {
	if name.Reserved(r.Name) {
		return Registered{}, ErrNameReserved
	}
	if !name.ValidComponent(r.Name) {
		return Registered{}, ErrBadInput
	}

	var scopeID *int64
	if hasToken {
		if peeked.IdentityName != "" && r.Name != peeked.IdentityName {
			return Registered{}, ErrTokenName
		}
		hook.Reach(ctx, "identity.register.before_spend")
		spent, err := s.SpendEnrollToken(ctx, tx, r.Token.Reveal())
		if err != nil {
			return Registered{}, err
		}
		scopeID = spent.ScopeID
	}

	created, err := s.CreateAgent(ctx, tx, NewAgent{
		Name:     r.Name,
		ScopeID:  scopeID,
		Method:   method,
		Keys:     r.Keys,
		RegToken: true,
	})
	if err != nil {
		return Registered{}, err
	}
	return Registered{Agent: created, Replaced: false}, nil
}
