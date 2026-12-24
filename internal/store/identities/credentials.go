package identities

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

const (
	credentialKindSecret = "client_secret_basic"
	credentialKindKeys   = "private_key_jwt" //nolint:gosec // OAuth token_endpoint_auth_method name, not a secret
)

// Credential is an agent identity's valid credential (identity-20).
type Credential struct {
	ID         int64
	Kind       string // "client_secret_basic" or "private_key_jwt"
	SecretHash string
}

// checkLiveAgent verifies inside tx that identityID names an existing, live
// agent identity. Refuses server (identity-08, #58) and non-agent kinds with
// ErrBadInput, missing rows with ports.ErrNotFound, and retired rows with
// ports.ErrRetired. The caller already holds the identity's row lock.
func (s *Store) checkLiveAgent(ctx context.Context, tx *sql.Tx, identityID int64) error {
	p := s.db.Dialect().Placeholder
	var kind string
	var retiredAt sql.NullTime
	err := tx.QueryRowContext(ctx,
		"SELECT kind, retired_at FROM identities WHERE id = "+p(1), identityID).Scan(&kind, &retiredAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ports.ErrNotFound
	}
	if err != nil {
		return s.db.Describe("identities: check live agent", err)
	}
	if kind != string(access.Agent) {
		return ErrBadInput
	}
	if retiredAt.Valid {
		return ports.ErrRetired
	}
	return nil
}

// SetSecret revokes any currently valid credential for identityID and inserts
// a client_secret_basic credential holding hash (64 lowercase hex SHA-256).
// The caller must hold the identity's row lock in tx; a unique violation on
// live_identity_id is returned as an error and never retried.
//
// SetSecret replaces only the credentials row: it leaves server tokens and the
// registration access token intact and permits switching from private_key_jwt
// (needed by reset_credential, identity-52). Callers implementing client-update
// rotation (identity-25) must enforce that the method is unchanged and revoke
// server tokens and rotate the registration token in the same transaction.
func (s *Store) SetSecret(ctx context.Context, tx *sql.Tx, identityID int64, hash string) error {
	if identityID <= 0 {
		return ErrBadInput
	}
	// The server computed the hash, so a bad one is its fault, not bad input.
	if !credential.ValidHash(hash) {
		return errors.New("identities: secret hash is not a lowercase hex SHA-256")
	}
	if err := s.checkLiveAgent(ctx, tx, identityID); err != nil {
		return err
	}
	d := s.db.Dialect()
	p := d.Placeholder
	if _, err := tx.ExecContext(ctx,
		"UPDATE credentials SET live_identity_id = NULL, revoked_at = "+d.Now()+" WHERE live_identity_id = "+p(1), //nolint:gosec // dialect text and placeholder only; id is bound
		identityID); err != nil {
		return s.db.Describe("identities: revoke prior credential", err)
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO credentials (identity_id, kind, secret_hash, created_at, live_identity_id)"+ //nolint:gosec // dialect text and placeholders only; values are bound
			" VALUES ("+p(1)+", '"+credentialKindSecret+"', "+p(2)+", "+d.Now()+", "+p(3)+")",
		identityID, hash, identityID); err != nil {
		return s.db.Describe("identities: insert secret credential", err)
	}
	return nil
}

// SetKeys revokes any currently valid credential for identityID and inserts a
// private_key_jwt credential with keys stored in ordinal order (1..len(keys)).
// Validates keys with credential.CheckJWKS before running any SQL. The caller
// must hold the identity's row lock in tx; a unique violation on
// live_identity_id is returned as an error and never retried.
//
// SetKeys replaces only the credentials row: it leaves server tokens and the
// registration access token intact and permits switching from
// client_secret_basic (needed by reset_credential, identity-52). Callers
// implementing client-update rotation (identity-25) must enforce that the
// method is unchanged and revoke server tokens and rotate the registration
// token in the same transaction.
func (s *Store) SetKeys(ctx context.Context, tx *sql.Tx, identityID int64, keys []credential.JWK) error {
	if identityID <= 0 {
		return ErrBadInput
	}
	if err := credential.CheckJWKS(keys); err != nil {
		return err
	}
	if err := s.checkLiveAgent(ctx, tx, identityID); err != nil {
		return err
	}
	d := s.db.Dialect()
	p := d.Placeholder
	if _, err := tx.ExecContext(ctx,
		"UPDATE credentials SET live_identity_id = NULL, revoked_at = "+d.Now()+" WHERE live_identity_id = "+p(1), //nolint:gosec // dialect text and placeholder only; id is bound
		identityID); err != nil {
		return s.db.Describe("identities: revoke prior credential", err)
	}
	credID, err := d.InsertReturningID(ctx, tx,
		"INSERT INTO credentials (identity_id, kind, secret_hash, created_at, live_identity_id)"+
			" VALUES ("+p(1)+", '"+credentialKindKeys+"', NULL, "+d.Now()+", "+p(2)+")",
		identityID, identityID)
	if err != nil {
		return err // already described
	}
	insertKeySQL := "INSERT INTO credential_keys (credential_id, ordinal, kty, crv, alg, kid, x, y)" + //nolint:gosec // dialect placeholders only; values are bound
		" VALUES (" + p(1) + ", " + p(2) + ", " + p(3) + ", " + p(4) + ", " + p(5) + ", " + p(6) + ", " + p(7) + ", " + p(8) + ")"
	for i, k := range keys {
		kidArg := sql.NullString{String: k.Kid, Valid: k.Kid != ""}
		yArg := sql.NullString{String: k.Y, Valid: k.Y != ""}
		if _, err := tx.ExecContext(ctx, insertKeySQL,
			credID, int64(i+1), k.Kty, k.Crv, k.Alg, kidArg, k.X, yArg); err != nil {
			return s.db.Describe("identities: insert credential key", err)
		}
	}
	return nil
}

// ValidCredential returns the live credential of identityID, or
// ports.ErrNotFound when none exists or the identity is retired or not an
// agent. CredentialKeys reads the keys of a private_key_jwt credential.
func (s *Store) ValidCredential(ctx context.Context, q dialect.Queryer, identityID int64) (Credential, error) {
	if identityID <= 0 {
		return Credential{}, ports.ErrNotFound
	}
	p := s.db.Dialect().Placeholder
	var (
		id         int64
		kind       string
		secretHash sql.NullString
	)
	err := q.QueryRowContext(ctx,
		"SELECT c.id, c.kind, c.secret_hash"+
			" FROM credentials c JOIN identities i ON i.id = c.identity_id"+
			" WHERE c.live_identity_id = "+p(1)+" AND c.revoked_at IS NULL AND i.kind = 'agent' AND i.retired_at IS NULL",
		identityID).Scan(&id, &kind, &secretHash)
	if errors.Is(err, sql.ErrNoRows) {
		return Credential{}, ports.ErrNotFound
	}
	if err != nil {
		return Credential{}, s.db.Describe("identities: valid credential", err)
	}
	switch kind {
	case credentialKindSecret:
		if !secretHash.Valid || !credential.ValidHash(secretHash.String) {
			return Credential{}, errors.New("identities: stored secret hash is invalid")
		}
		return Credential{ID: id, Kind: kind, SecretHash: secretHash.String}, nil
	case credentialKindKeys:
		return Credential{ID: id, Kind: kind}, nil
	default:
		return Credential{}, errors.New("identities: unknown credential kind")
	}
}

// LastCredentialKind is the kind of identityID's newest credential, live or
// revoked, or "" when it never had one.
func (s *Store) LastCredentialKind(ctx context.Context, q dialect.Queryer, identityID int64) (string, error) {
	d := s.db.Dialect()
	p := d.Placeholder
	var kind string
	err := q.QueryRowContext(ctx,
		"SELECT kind FROM credentials WHERE identity_id = "+p(1)+" ORDER BY created_at DESC, id DESC"+d.Limit(p(2)), //nolint:gosec // dialect text and placeholders only; values are bound
		identityID, 1).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", s.db.Describe("identities: read last credential kind", err)
	}
	return kind, nil
}

// CredentialKeys reads the public keys of a credential in their order, none
// for an id that names no private_key_jwt credential.
func (s *Store) CredentialKeys(ctx context.Context, q dialect.Queryer, credentialID int64) ([]credential.JWK, error) {
	rows, err := q.QueryContext(ctx,
		"SELECT kty, crv, alg, kid, x, y FROM credential_keys WHERE credential_id = "+s.db.Dialect().Placeholder(1)+" ORDER BY ordinal ASC",
		credentialID)
	if err != nil {
		return nil, s.db.Describe("identities: credential keys", err)
	}
	defer func() { _ = rows.Close() }()
	var keys []credential.JWK
	for rows.Next() {
		var (
			k      credential.JWK
			kid, y sql.NullString
		)
		if err := rows.Scan(&k.Kty, &k.Crv, &k.Alg, &kid, &k.X, &y); err != nil {
			return nil, s.db.Describe("identities: scan credential key", err)
		}
		k.Kid, k.Y = kid.String, y.String
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("identities: iterate credential keys", err)
	}
	return keys, nil
}

// RegTokenSource identifies whether a registration access token lookup
// matched the agent's current token or the superseded token inside its
// overlap window (ADR 0005 Decision 47, identity-72).
type RegTokenSource string

const (
	// RegTokenCurrent marks an update authorized by the agent's current
	// registration access token.
	RegTokenCurrent RegTokenSource = "current"
	// RegTokenGrace marks a repeat update authorized by the superseded
	// registration access token while its overlap window is open.
	RegTokenGrace RegTokenSource = "grace"
)

// IssueRegToken revokes any currently valid registration access token for
// identityID, inserts a new one (amreg_ + 256 random bits, stored only as its
// SHA-256 hex hash), and returns the raw secret once (identity-67).
//
// Writers' lock rule (identity-72): a transaction that inserts, updates or
// deletes a reg_tokens row must first take the owning agent's identities row
// lock (idrow.LockLive), and touch reg_tokens only after it (except when
// inserting a token for an identity created in the same transaction). On
// Oracle, an unguarded UPDATE or DELETE meeting a modified row waits without
// limit; the identity row lock is the one bounded wait (store.LockWait).
// A unique violation on live_identity_id is returned as an error and never
// retried.
func (s *Store) IssueRegToken(ctx context.Context, tx *sql.Tx, identityID int64) (secret.String, error) {
	if identityID <= 0 {
		return secret.String{}, ErrBadInput
	}
	if err := s.checkLiveAgent(ctx, tx, identityID); err != nil {
		return secret.String{}, err
	}
	raw, hash, err := credential.New(credential.RegistrationToken)
	if err != nil {
		return secret.String{}, err
	}
	d := s.db.Dialect()
	p := d.Placeholder
	if _, err := tx.ExecContext(ctx,
		"UPDATE reg_tokens SET live_identity_id = NULL, revoked_at = "+d.Now()+" WHERE live_identity_id = "+p(1), //nolint:gosec // dialect text and placeholder only; id is bound
		identityID); err != nil {
		return secret.String{}, s.db.Describe("identities: revoke prior reg token", err)
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO reg_tokens (identity_id, token_hash, created_at, live_identity_id)"+ //nolint:gosec // dialect text and placeholders only; values are bound
			" VALUES ("+p(1)+", "+p(2)+", "+d.Now()+", "+p(3)+")",
		identityID, hash, identityID); err != nil {
		return secret.String{}, s.db.Describe("identities: insert reg token", err)
	}
	return raw, nil
}

// LookupRegToken returns the access.RegTokenView for raw, or the zero view
// when raw is malformed, unknown, past its overlap window, revoked with no
// open window, or belongs to a retired or non-agent identity (identity-67,
// identity-72). Current tokens and tokens inside their overlap window are
// equally valid; this exported helper intentionally omits which of the two
// matched so pre-lock callers cannot observe or log that fact.
func (s *Store) LookupRegToken(ctx context.Context, q dialect.Queryer, raw string) (access.RegTokenView, error) {
	v, _, err := s.lookupRegToken(ctx, q, raw)
	return v, err
}

// lookupRegToken returns the access.RegTokenView and whether the matched row
// is the current token or inside its overlap window, in one statement of one
// shape for every outcome (identity-21, identity-67, identity-72). Callers
// that record the source (ADR 0005 Decision 47) must call this under the
// identity row lock.
func (s *Store) lookupRegToken(ctx context.Context, q dialect.Queryer, raw string) (access.RegTokenView, RegTokenSource, error) {
	if !credential.WellFormed(credential.RegistrationToken, raw) {
		return access.RegTokenView{}, "", nil
	}
	hash := credential.Hash(raw)
	d := s.db.Dialect()
	p := d.Placeholder
	var (
		identityID int64
		isCurrent  int64 // Oracle CASE returns NUMBER; scan as int64, never bool.
	)
	err := q.QueryRowContext(ctx,
		"SELECT r.identity_id, CASE WHEN r.live_identity_id IS NOT NULL THEN 1 ELSE 0 END"+
			" FROM reg_tokens r JOIN identities i ON i.id = r.identity_id"+
			" WHERE r.token_hash = "+p(1)+
			" AND ((r.live_identity_id IS NOT NULL AND r.revoked_at IS NULL)"+
			" OR r.grace_until > "+d.Now()+")"+
			" AND i.kind = 'agent' AND i.retired_at IS NULL", //nolint:gosec // dialect text and placeholder only; hash is bound
		hash).Scan(&identityID, &isCurrent)
	if errors.Is(err, sql.ErrNoRows) {
		return access.RegTokenView{}, "", nil
	}
	if err != nil {
		return access.RegTokenView{}, "", s.db.Describe("identities: lookup reg token", err)
	}
	src := RegTokenGrace
	if isCurrent == 1 {
		src = RegTokenCurrent
	}
	return access.NewRegTokenView(identityID, true), src, nil
}

// EndRegTokenGrace clears every open registration access token overlap window
// of identityID in tx (identity-72). It never consults the server's grace
// setting and is idempotent when no window is open.
//
// Writers' lock rule (identity-72): a transaction that inserts, updates or
// deletes a reg_tokens row must first take the owning agent's identities row
// lock (idrow.LockLive), and touch reg_tokens only after it. On Oracle, an
// unguarded UPDATE or DELETE meeting a modified row waits without limit; the
// identity row lock is the one bounded wait (store.LockWait).
func (s *Store) EndRegTokenGrace(ctx context.Context, tx *sql.Tx, identityID int64) error {
	if identityID <= 0 {
		return ErrBadInput
	}
	p := s.db.Dialect().Placeholder
	if _, err := tx.ExecContext(ctx,
		"UPDATE reg_tokens SET grace_until = NULL WHERE identity_id = "+p(1)+" AND grace_until IS NOT NULL", //nolint:gosec // dialect placeholder only; id is bound
		identityID); err != nil {
		return s.db.Describe("identities: end reg token grace", err)
	}
	return nil
}

// RevokeCredentials revokes the valid credential and current registration
// access token of identityID, ends every open registration access token
// overlap window of identityID, and deletes all of its server tokens in tx
// (identity-25, identity-52, identity-67, identity-72). Idempotent when none
// exist.
//
// Writers' lock rule (identity-72): a transaction that inserts, updates or
// deletes a reg_tokens row must first take the owning agent's identities row
// lock (idrow.LockLive), and touch reg_tokens only after it. On Oracle, an
// unguarded UPDATE or DELETE meeting a modified row waits without limit; the
// identity row lock is the one bounded wait (store.LockWait).
func (s *Store) RevokeCredentials(ctx context.Context, tx *sql.Tx, identityID int64) error {
	if identityID <= 0 {
		return ErrBadInput
	}
	d := s.db.Dialect()
	p := d.Placeholder
	if _, err := tx.ExecContext(ctx,
		"UPDATE credentials SET live_identity_id = NULL, revoked_at = "+d.Now()+" WHERE live_identity_id = "+p(1), //nolint:gosec // dialect text and placeholder only; id is bound
		identityID); err != nil {
		return s.db.Describe("identities: revoke credentials", err)
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE reg_tokens SET live_identity_id = NULL, revoked_at = "+d.Now()+" WHERE live_identity_id = "+p(1), //nolint:gosec // dialect text and placeholder only; id is bound
		identityID); err != nil {
		return s.db.Describe("identities: revoke reg tokens", err)
	}
	if err := s.EndRegTokenGrace(ctx, tx, identityID); err != nil {
		return err
	}
	if _, err := tokens.NewStore(s.db).DeleteByIdentity(ctx, tx, identityID); err != nil {
		return err
	}
	return nil
}

// LookupClient reads an identity by name together with its currently valid
// credential (if any) in one LEFT JOIN statement so client authentication does
// the same database work whether the client is unknown, retired, revoked, uses
// another auth method, or presents a wrong secret (identity-21).
//
// Public keys for private_key_jwt credentials are not loaded here; the
// assertion branch loads them separately. Returns ports.ErrNotFound when no
// identity row matches name, an invalid name included.
func (s *Store) LookupClient(ctx context.Context, q dialect.Queryer, clientName string) (access.IdentityView, Credential, bool, error) {
	if !name.ValidComponent(clientName) {
		return access.IdentityView{}, Credential{}, false, ports.ErrNotFound
	}
	d := s.db.Dialect()
	p := d.Placeholder
	var (
		id         int64
		gotName    string
		kind       string
		admin      int64
		scope      sql.NullInt64
		retiredAt  sql.NullTime
		credID     sql.NullInt64
		credKind   sql.NullString
		secretHash sql.NullString
	)
	err := q.QueryRowContext(ctx,
		"SELECT i.id, i.name, i.kind, CASE WHEN i.admin = "+p(1)+" THEN 1 ELSE 0 END, i.scope_id, i.retired_at,"+
			" c.id, c.kind, c.secret_hash"+
			" FROM identities i LEFT JOIN credentials c ON c.live_identity_id = i.id AND c.revoked_at IS NULL"+
			" WHERE i.name = "+p(2),
		d.Bool(true), clientName).Scan(
		&id, &gotName, &kind, &admin, &scope, &retiredAt,
		&credID, &credKind, &secretHash,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return access.IdentityView{}, Credential{}, false, ports.ErrNotFound
	}
	if err != nil {
		return access.IdentityView{}, Credential{}, false, s.db.Describe("identities: lookup client", err)
	}
	k := access.Kind(kind)
	if k != access.Agent && k != access.Human && k != access.Server {
		return access.IdentityView{}, Credential{}, false, errors.New("identities: unknown identity kind")
	}
	var scopePtr *int64
	if scope.Valid {
		v := scope.Int64
		scopePtr = &v
	}
	view := access.NewIdentityView(id, gotName, k, admin == 1, scopePtr, retiredAt.Valid)
	if !credID.Valid {
		return view, Credential{}, false, nil
	}
	return view, Credential{
		ID:         credID.Int64,
		Kind:       credKind.String,
		SecretHash: secretHash.String,
	}, true, nil
}
