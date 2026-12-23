// Package tokens is the server tokens (identity-22, identity-23): storing only
// their hashes, and looking a bearer up as a principal.
package tokens

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// ErrNotFound is Lookup's answer for a hash that names no valid token: one
// that is unknown, expired by the database clock, or whose identity is
// retired. It is never a driver error.
var ErrNotFound = credential.ErrNotFound

// ErrBadHash is Insert's and Delete's answer for a hash not in credential.Hash's form;
// no statement runs.
var ErrBadHash = errors.New("tokens: the hash is not 64 lowercase hex characters")

// ErrNotIssuable is Insert's answer when the identity does not exist, is the
// server identity (identity-08) or is retired; no row is written.
var ErrNotIssuable = errors.New("tokens: no token can be issued for this identity")

// MaxLifetime is the longest lifetime Insert accepts (identity-24).
const MaxLifetime = 24 * time.Hour

// ErrBadInput is Insert's answer for an identity id below 1 or a lifetime
// under one millisecond or over MaxLifetime; no statement runs.
var ErrBadInput = errors.New("tokens: the identity id or lifetime is out of range")

// Store reads and writes server_tokens. Nothing is cached: every Lookup asks
// the database.
type Store struct{ db *store.DB }

// NewStore returns the token store over db.
func NewStore(db *store.DB) *Store { return &Store{db: db} }

// Insert stores hash for identityID in tx, expiring lifetime (whole
// milliseconds) after the database clock's now, and returns the row's id and
// expires_at (UTC). The caller holds the identity row's lock
// (idrow.LockLive or kit.LockCaller) in tx; Insert does not take it. An
// identity that does not exist, is of kind server
// (identity-08) or is retired is ErrNotIssuable and no row is written. The
// check and the INSERT run in tx; an identity retired concurrently after the
// check can get a row, which Lookup never accepts (it tests retirement too).
//
// A UniqueViolation (a repeated hash) aborts tx on Postgres and leaves it
// usable on Oracle: callers treat it as ending the transaction. With 256-bit
// tokens it is an internal error, never a conflict to report.
func (s *Store) Insert(ctx context.Context, tx *sql.Tx, identityID int64, hash string, lifetime time.Duration) (id int64, expiresAt time.Time, err error) {
	if !credential.ValidHash(hash) {
		return 0, time.Time{}, ErrBadHash
	}
	if identityID < 1 || lifetime < time.Millisecond || lifetime > MaxLifetime {
		return 0, time.Time{}, ErrBadInput
	}
	d := s.db.Dialect()
	p := d.Placeholder
	var n int64
	if err := tx.QueryRowContext(ctx,
		"SELECT count(*) FROM identities WHERE id = "+p(1)+" AND kind <> 'server' AND retired_at IS NULL", identityID).Scan(&n); err != nil {
		return 0, time.Time{}, s.db.Describe("tokens: insert", err)
	}
	if n != 1 {
		return 0, time.Time{}, ErrNotIssuable
	}
	id, err = d.InsertReturningID(ctx, tx,
		"INSERT INTO server_tokens (token_hash, identity_id, expires_at, created_at) VALUES ("+
			p(1)+", "+p(2)+", "+d.NowPlusMillis(p(3))+", "+d.Now()+")",
		hash, identityID, lifetime.Milliseconds())
	if err != nil {
		return 0, time.Time{}, err // already described
	}
	if err := tx.QueryRowContext(ctx, "SELECT expires_at FROM server_tokens WHERE id = "+p(1), id).Scan(&expiresAt); err != nil {
		return 0, time.Time{}, s.db.Describe("tokens: insert", err)
	}
	return id, expiresAt.UTC(), nil
}

// Lookup returns the principal whose valid token has hash, in one statement
// that tests expiry against the database clock and the identity's
// retirement, and excludes the server identity (identity-08). A malformed
// hash is ErrNotFound without a statement: to a caller it is a bearer that
// names no token.
func (s *Store) Lookup(ctx context.Context, hash string) (access.Principal, error) {
	if !credential.ValidHash(hash) {
		return access.Principal{}, ErrNotFound
	}
	d := s.db.Dialect()
	p := d.Placeholder
	var (
		id      int64
		nm      string
		kind    string
		admin   int64
		scope   sql.NullInt64
		expires time.Time
	)
	err := s.db.SQL().QueryRowContext(ctx,
		"SELECT i.id, i.name, i.kind, CASE WHEN i.admin = "+p(1)+" THEN 1 ELSE 0 END, i.scope_id, t.expires_at"+
			" FROM server_tokens t JOIN identities i ON i.id = t.identity_id"+
			" WHERE t.token_hash = "+p(2)+" AND t.expires_at > "+d.Now()+" AND i.kind <> 'server' AND i.retired_at IS NULL",
		d.Bool(true), hash).Scan(&id, &nm, &kind, &admin, &scope, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return access.Principal{}, ErrNotFound
	}
	if err != nil {
		return access.Principal{}, s.db.Describe("tokens: lookup", err)
	}
	k := access.Kind(kind)
	if k != access.Agent && k != access.Human {
		return access.Principal{}, errors.New("tokens: the identity's kind is not agent or human")
	}
	var scopeID *int64
	if scope.Valid {
		scopeID = &scope.Int64
	}
	return access.NewPrincipal(id, nm, k, admin == 1, scopeID, expires.UTC()), nil
}

// View looks a server token up for revocation (identity-26): returns Found
// only for a stored, unexpired token of a live non-server identity by the
// database clock. A malformed hash returns the zero ServerTokenView with no
// query.
func (s *Store) View(ctx context.Context, q dialect.Queryer, hash string) (access.ServerTokenView, error) {
	if !credential.ValidHash(hash) {
		return access.ServerTokenView{}, nil
	}
	d := s.db.Dialect()
	p := d.Placeholder
	var identityID int64
	err := q.QueryRowContext(ctx,
		"SELECT t.identity_id"+
			" FROM server_tokens t JOIN identities i ON i.id = t.identity_id"+
			" WHERE t.token_hash = "+p(1)+" AND t.expires_at > "+d.Now()+
			" AND i.kind <> 'server' AND i.retired_at IS NULL",
		hash).Scan(&identityID)
	if errors.Is(err, sql.ErrNoRows) {
		return access.ServerTokenView{}, nil
	}
	if err != nil {
		return access.ServerTokenView{}, s.db.Describe("tokens: view", err)
	}
	return access.NewServerTokenView(identityID, true), nil
}

// Delete removes the token with hash in tx and reports whether one existed;
// an unknown hash is not an error. A malformed hash is ErrBadHash, unlike
// Lookup's ErrNotFound: Delete's caller hashed the token itself, so a
// malformed hash is a programming error, not an unknown token.
func (s *Store) Delete(ctx context.Context, tx *sql.Tx, hash string) (deleted bool, err error) {
	if !credential.ValidHash(hash) {
		return false, ErrBadHash
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM server_tokens WHERE token_hash = "+s.db.Dialect().Placeholder(1), hash) //nolint:gosec // a dialect placeholder only; the hash is bound
	if err != nil {
		return false, s.db.Describe("tokens: delete", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, s.db.Describe("tokens: delete", err)
	}
	return n > 0, nil
}

// DeleteByIdentity removes every token of identityID in tx and returns how
// many there were; none is not an error. The caller holds the identity row's
// lock (idrow.LockLive or kit.LockCaller) in tx, and takes it first: the
// DELETE's wait on a locked token row is bounded only by the context.
func (s *Store) DeleteByIdentity(ctx context.Context, tx *sql.Tx, identityID int64) (deleted int64, err error) {
	res, err := tx.ExecContext(ctx, "DELETE FROM server_tokens WHERE identity_id = "+s.db.Dialect().Placeholder(1), identityID) //nolint:gosec // a dialect placeholder only; the id is bound
	if err != nil {
		return 0, s.db.Describe("tokens: delete by identity", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, s.db.Describe("tokens: delete by identity", err)
	}
	return n, nil
}
