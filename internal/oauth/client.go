package oauth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

const (
	authMethodSecret = "client_secret_basic" //nolint:gosec // OAuth 2.0 auth method name, not a secret
)

// dummySecretHashBytes is a fixed 64-byte lowercase hex SHA-256 digest used so
// unknown clients, retired identities, revoked credentials, and method
// mismatches perform the same constant-time comparison as a wrong secret.
var dummySecretHashBytes = []byte(credential.Hash("agentmesh-dummy-client-secret-placeholder"))

// dummyKeys stands in for the keys of a client that has none, so its assertion
// goes through a verification too. The private halves were discarded, and the
// caller refuses the client whatever the verification says.
var dummyKeys = []credential.JWK{
	{Kty: "OKP", Crv: "Ed25519", Alg: "EdDSA", X: "LI_aq7D18o3O1LHl7-eEO3y9q1vTdUgkDL5wLmpR-Rk"},
	{Kty: "EC", Crv: "P-256", Alg: "ES256", X: "tPu85T_GTbj-BVZp3oHOW1_ejdD87tP1rI_4Fg_Utdg", Y: "BM1w3zPojaxR1sOXgc-WoG1SIaTJo-Af4USS4OmZqAU"},
}

// ErrClient is the single error returned for every client authentication
// failure (unknown client, wrong secret, retired identity, revoked credential,
// server identity, method mismatch, bad assertion, replay, or disallowed
// Authorization scheme).
var ErrClient = errors.New("oauth: client authentication failed")

// ClientStore loads a client, its active credential/keys, and records spent
// assertion JTIs. Implemented by *identities.Store.
type ClientStore interface {
	LookupClient(ctx context.Context, q dialect.Queryer, name string) (access.IdentityView, identities.Credential, bool, error)
	CredentialKeys(ctx context.Context, q dialect.Queryer, credentialID int64) ([]credential.JWK, error)
	RecordJTI(ctx context.Context, tx *sql.Tx, identityID int64, jti string, exp time.Time) error
}

// Client is a client authenticated at the token or revocation endpoint.
type Client struct {
	View         access.IdentityView
	CredentialID int64
	Method       string
}

// Authenticator authenticates OAuth clients at the token and revocation
// endpoints (identity-21, identity-28, identity-08, api-32, api-33).
type Authenticator struct {
	db        *store.DB
	creds     ClientStore
	attempts  *Attempts
	issuer    string
	queryer   func() dialect.Queryer
	clockNow  func(ctx context.Context) (time.Time, error)
	recordJTI func(ctx context.Context, identityID int64, jti string, exp time.Time) error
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
		a.clockNow = db.Now
		a.recordJTI = func(ctx context.Context, identityID int64, jti string, exp time.Time) error {
			if !middleware.AcquireClient(ctx, identityID) {
				return TooManyRequests(time.Second)
			}
			return db.InTx(ctx, func(tx *sql.Tx) error {
				if _, err := idrow.LockLive(ctx, tx, db.Dialect(), identityID); err != nil {
					if errors.Is(err, ports.ErrNotFound) || errors.Is(err, ports.ErrRetired) {
						return ErrClient
					}
					return err
				}
				if err := creds.RecordJTI(ctx, tx, identityID, jti, exp); err != nil {
					if errors.Is(err, identities.ErrReplay) || errors.Is(err, identities.ErrAssertionExpired) {
						return ErrClient
					}
					return err
				}
				return nil
			})
		}
	}
	return a
}

func (a *Authenticator) fail(clientID, addr string) {
	if a.attempts != nil {
		a.attempts.Fail(clientID, addr)
	}
}

func (a *Authenticator) checkBlocked(clientID, addr string) *Error {
	if a.attempts == nil {
		return nil
	}
	if ra, blocked := a.attempts.Blocked(clientID, addr); blocked {
		return TooManyRequests(ra)
	}
	return nil
}

// Client authenticates the request's client by its credential's method.
//
// Without HTTP Basic it takes the private_key_jwt branch: the keys are those of
// the form client_id, the client_assertion must verify under them for a live
// agent registered with that method, and its jti is recorded once. Every
// refusal there returns ErrClient and records a failed attempt.
//
// Every HTTP Basic authentication failure performs one single-statement joined
// lookup (none for a name no identity can have) and one constant-time hash
// comparison, returns ErrClient, and records a failed attempt against
// (client_id, addr). Bearer credentials and missing
// credentials fail with ErrClient before any store lookup and record a failed
// attempt. Combining HTTP Basic with any body client credential parameter
// (client_id — even when equal to the Basic username — client_assertion, or
// client_assertion_type) is refused strictly as 400 invalid_request per
// RFC 6749 sections 2.3 and 5.2 before any store lookup. A rate limit refusal
// returns *Error (429 temporarily_unavailable with Retry-After). Store errors
// pass through without counting as a failed attempt.
func (a *Authenticator) Client(ctx context.Context, form map[string]string, addr string) (Client, error) {
	// An empty address means AddressLimit is not in the chain: never
	// authenticate without the failed-attempt limit (api-32).
	if a.attempts != nil && addr == "" {
		return Client{}, errors.New("oauth: no source address for the attempt limit")
	}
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
		return a.clientAssertion(ctx, form, addr)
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

func (a *Authenticator) clientAssertion(ctx context.Context, form map[string]string, addr string) (Client, error) {
	// Per ADR 0006 condition 4 and OpenAPI TokenRequest, keys are loaded
	// strictly from the form client_id, never from an unverified iss claim.
	clientID := form["client_id"]
	if oerr := a.checkBlocked(clientID, addr); oerr != nil {
		return Client{}, oerr
	}

	assertType := form["client_assertion_type"]
	rawAssert := form["client_assertion"]
	if assertType != AssertionTypeJWTBearer || rawAssert == "" || !name.ValidComponent(clientID) {
		a.fail(clientID, addr)
		return Client{}, ErrClient
	}

	if a.creds == nil || a.queryer == nil || a.clockNow == nil || a.recordJTI == nil {
		return Client{}, errors.New("oauth: authenticator is not wired to a store")
	}

	// An unknown, retired or differently registered client takes the same
	// steps as a known one (the lookup, the key read, the clock, a
	// verification), so the time to a refusal does not tell them apart.
	v, cred, hasCred, err := a.creds.LookupClient(ctx, a.queryer(), clientID)
	if err != nil && !errors.Is(err, ports.ErrNotFound) {
		return Client{}, err
	}
	usable := err == nil && !v.Retired() && v.Kind() == access.Agent && hasCred && cred.Kind == authMethodJWT
	var credID int64 // 0 names no credential
	if usable {
		credID = cred.ID
	}
	keys, err := a.creds.CredentialKeys(ctx, a.queryer(), credID)
	if err != nil {
		return Client{}, err
	}
	if len(keys) == 0 {
		usable, keys = false, dummyKeys
	}

	now, err := a.clockNow(ctx)
	if err != nil {
		return Client{}, err
	}

	tokenEndpoint := ""
	if a.issuer != "" {
		tokenEndpoint = a.issuer + "/oauth/token"
	}
	claims, err := VerifyAssertion(secret.New(rawAssert), clientID, keys, now, a.issuer, tokenEndpoint)
	if err != nil || !usable {
		a.fail(clientID, addr)
		return Client{}, ErrClient
	}

	hook.Reach(ctx, "identity.assertion.before_record")

	if err := a.recordJTI(ctx, v.ID(), claims.Jti, claims.Exp); err != nil {
		if errors.Is(err, ErrClient) {
			a.fail(clientID, addr)
			return Client{}, ErrClient
		}
		return Client{}, err
	}

	return Client{
		View:         v,
		CredentialID: cred.ID,
		Method:       authMethodJWT,
	}, nil
}
