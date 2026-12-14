package oauth

import (
	"context"
	"crypto/subtle"
	"errors"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

const (
	authMethodSecret = "client_secret_basic" //nolint:gosec // OAuth 2.0 auth method name, not a secret
)

// dummySecretHashBytes is a fixed 64-byte lowercase hex SHA-256 digest used so
// unknown clients, retired identities, revoked credentials, and method
// mismatches perform the same constant-time comparison as a wrong secret.
var dummySecretHashBytes = []byte(credential.Hash("agentmesh-dummy-client-secret-placeholder"))

// ErrClient is the single error returned for every client authentication
// failure (unknown client, wrong secret, retired identity, revoked credential,
// server identity, method mismatch, or disallowed Authorization scheme).
var ErrClient = errors.New("oauth: client authentication failed")

// ClientStore loads a client and its active credential in one statement.
// Implemented by *identities.Store.
type ClientStore interface {
	LookupClient(ctx context.Context, q dialect.Queryer, name string) (access.IdentityView, identities.Credential, bool, error)
}

// Client is a client authenticated at the token or revocation endpoint.
type Client struct {
	View         access.IdentityView
	CredentialID int64
	Method       string
}

// Authenticator authenticates OAuth clients at the token and revocation
// endpoints (identity-21, identity-08, api-32).
type Authenticator struct {
	db       *store.DB
	creds    ClientStore
	attempts *Attempts
	issuer   string
	queryer  func() dialect.Queryer
}

// NewAuthenticator builds an Authenticator backed by db, creds, and attempts.
func NewAuthenticator(db *store.DB, creds ClientStore, attempts *Attempts, issuer string) *Authenticator {
	a := &Authenticator{
		db:       db,
		creds:    creds,
		attempts: attempts,
		issuer:   issuer,
	}
	if db != nil {
		a.queryer = func() dialect.Queryer { return db.SQL() }
	}
	return a
}

func (a *Authenticator) fail(clientID, addr string) {
	if a.attempts != nil && addr != "" {
		a.attempts.Fail(clientID, addr)
	}
}

func (a *Authenticator) checkBlocked(clientID, addr string) *Error {
	if a.attempts == nil || addr == "" {
		return nil
	}
	if ra, blocked := a.attempts.Blocked(clientID, addr); blocked {
		return TooManyRequests(ra)
	}
	return nil
}

// Client authenticates the request's client by its credential's method.
//
// Every HTTP Basic authentication failure performs one single-statement joined
// lookup and one constant-time hash comparison, returns ErrClient, and records
// a failed attempt against (client_id, addr). Bearer credentials and missing
// credentials fail with ErrClient before any store lookup and record a failed
// attempt. Combining HTTP Basic with any body client credential parameter
// (client_id — even when equal to the Basic username — client_assertion, or
// client_assertion_type) is refused strictly as 400 invalid_request per
// RFC 6749 sections 2.3 and 5.2 before any store lookup. A rate limit refusal
// returns *Error (429 temporarily_unavailable with Retry-After). Store errors
// pass through without counting as a failed attempt.
func (a *Authenticator) Client(ctx context.Context, form map[string]string, addr string) (Client, error) {
	presented := From(ctx)

	// Bearer credentials are never accepted on issueToken or revokeToken.
	if !presented.Bearer.IsZero() {
		if oerr := a.checkBlocked("", addr); oerr != nil {
			return Client{}, oerr
		}
		a.fail("", addr)
		return Client{}, ErrClient
	}

	if !presented.Basic {
		clientID := form["client_id"]
		if oerr := a.checkBlocked(clientID, addr); oerr != nil {
			return Client{}, oerr
		}
		// Task A.7 adds the private_key_jwt assertion branch here.
		a.fail(clientID, addr)
		return Client{}, ErrClient
	}

	clientID := presented.ClientID
	if oerr := a.checkBlocked(clientID, addr); oerr != nil {
		return Client{}, oerr
	}

	// RFC 6749 sections 2.3 and 5.2: strictly refuse combining HTTP Basic with
	// any body credential parameter (client_id, even if matching the Basic
	// username, client_assertion, or client_assertion_type).
	_, hasFormClientID := form["client_id"]
	_, hasAssertion := form["client_assertion"]
	_, hasAssertionType := form["client_assertion_type"]
	if hasFormClientID || hasAssertion || hasAssertionType {
		return Client{}, InvalidRequest()
	}

	if a.creds == nil || a.queryer == nil {
		return Client{}, errors.New("oauth: authenticator is not wired to a store")
	}

	presentedHash := []byte(credential.Hash(presented.Secret.Reveal()))

	v, cred, hasCred, err := a.creds.LookupClient(ctx, a.queryer(), clientID)
	if err != nil {
		if errors.Is(err, ports.ErrNotFound) {
			_ = subtle.ConstantTimeCompare(presentedHash, dummySecretHashBytes)
			a.fail(clientID, addr)
			return Client{}, ErrClient
		}
		return Client{}, err
	}

	// Only live agent identities with an active client_secret_basic credential
	// may authenticate via HTTP Basic (identity-04, identity-08, identity-21).
	if v.Retired() || v.Kind() != access.Agent || !hasCred ||
		cred.Kind != authMethodSecret || len(cred.SecretHash) != len(dummySecretHashBytes) {
		_ = subtle.ConstantTimeCompare(presentedHash, dummySecretHashBytes)
		a.fail(clientID, addr)
		return Client{}, ErrClient
	}

	if subtle.ConstantTimeCompare(presentedHash, []byte(cred.SecretHash)) != 1 {
		a.fail(clientID, addr)
		return Client{}, ErrClient
	}

	return Client{
		View:         v,
		CredentialID: cred.ID,
		Method:       cred.Kind,
	}, nil
}
