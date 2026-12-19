package identities

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// ErrTokenInvalid is returned when an enrollment token is unknown, malformed,
// spent, expired by the database clock, or revoked (identity-13).
var ErrTokenInvalid = errors.New("identities: enrollment token is not valid")

// Enrollment-token lifetime bounds and default (ADR 0005 Decision 31).
const (
	MinEnrollLifetime     = time.Second
	MaxEnrollLifetime     = 7 * 24 * time.Hour
	DefaultEnrollLifetime = 5 * time.Minute
)

const (
	enrollTokenPrefix = "amenr_"
	enrollTokenMinLen = len(enrollTokenPrefix) + 43
	enrollTokenMaxLen = 256
	maxEnrollUses     = 1000
	maxEnrollLimit    = 200
)

// EnrollToken is a stored enrollment token without its secret (identity-15, identity-54).
type EnrollToken struct {
	ID           int64
	Label        string
	IdentityName string
	IdentityID   *int64 // set on a reset token
	ScopeID      *int64
	UsesLeft     int
	ExpiresAt    time.Time
	CreatedAt    time.Time
	Replaces     bool
	RevokedAt    *time.Time
}

// NewEnrollToken describes an enrollment token to issue.
type NewEnrollToken struct {
	Value        secret.String // zero: generated; set only by the bootstrap file (never from HTTP handlers)
	Label        string
	IdentityName string
	IdentityID   *int64
	ScopeID      *int64
	Uses         int           // 1 to 1000
	Lifetime     time.Duration // MinEnrollLifetime (1s) to MaxEnrollLifetime (7d), computed on the DB clock
	Replaces     bool
}

func validEnrollForm(raw string) bool {
	if len(raw) < enrollTokenMinLen || len(raw) > enrollTokenMaxLen || !strings.HasPrefix(raw, enrollTokenPrefix) {
		return false
	}
	for i := len(enrollTokenPrefix); i < len(raw); i++ {
		c := raw[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func validSHA256Hex(h string) bool {
	if len(h) != 2*sha256.Size {
		return false
	}
	for i := range len(h) {
		c := h[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// LockScope acquires the row lock on scopes(id) inside tx (following global
// lock order: lock_rows -> enroll_tokens -> scopes -> identities). If id <= 0
// or no such scope exists, LockScope returns nil without error so callers can
// lock the scope before kit.LockCaller without leaking scope existence to a
// concurrently retired or demoted caller; IssueEnrollToken and Create then
// check the locked scope row and return ports.ErrNotFound or ErrScopeNotOpen.
func (s *Store) LockScope(ctx context.Context, tx *sql.Tx, scopeID int64) error {
	if scopeID <= 0 {
		return nil
	}
	_, err := s.lockScopeState(ctx, tx, scopeID)
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	return err
}

// LockEnrollToken acquires the row lock on enroll_tokens(id) inside tx
// (following global lock order: lock_rows -> enroll_tokens -> scopes ->
// identities). If id <= 0 or no such row exists, LockEnrollToken returns nil
// without error so handlers can lock the token row before kit.LockCaller
// without leaking token existence before caller revalidation.
func (s *Store) LockEnrollToken(ctx context.Context, tx *sql.Tx, id int64) error {
	if id <= 0 {
		return nil
	}
	d := s.db.Dialect()
	p := d.Placeholder
	setup, suffix, reset, err := d.ForUpdate(store.LockWait)
	if err != nil {
		return err
	}
	if setup != "" {
		if _, err := tx.ExecContext(ctx, setup); err != nil {
			return s.db.Describe("identities: lock enroll token setup", err)
		}
	}
	var found int64
	serr := tx.QueryRowContext(ctx,
		"SELECT id FROM enroll_tokens WHERE id = "+p(1)+suffix, //nolint:gosec // dialect text and placeholder only; id is bound
		id).Scan(&found)
	if serr != nil && !errors.Is(serr, sql.ErrNoRows) {
		return s.db.Describe("identities: lock enroll token", serr)
	}
	if reset != "" {
		if _, err := tx.ExecContext(ctx, reset); err != nil {
			return s.db.Describe("identities: lock enroll token reset", err)
		}
	}
	return nil
}

// IssueEnrollToken validates n (including 1s <= Lifetime <= 7d per ADR 0005
// Decision 31, with no exemptions), verifies any ScopeID names an open scope
// (access-34) and any IdentityID names a live agent (refusing server, #58),
// computes expires_at on the database clock via Dialect.NowPlusMillis, stores
// only the SHA-256 hash, and returns the created token and its raw secret once
// (identity-15).
//
// Lock preconditions:
//   - Callers that also lock identities rows in tx (such as handlers calling
//     kit.LockCaller) must call LockScope before locking identities so global
//     lock order (scopes before identities) is preserved.
//   - When n.IdentityID is non-nil (reset-token issuance, Task A.9), the caller
//     must already hold that target identity's row lock in tx (for example via
//     kit.LockCaller's others parameter) so concurrent retirement cannot race
//     the check.
func (s *Store) IssueEnrollToken(ctx context.Context, tx *sql.Tx, n NewEnrollToken) (EnrollToken, secret.String, error) {
	if n.Uses < 1 || n.Uses > maxEnrollUses || n.Lifetime < MinEnrollLifetime || n.Lifetime > MaxEnrollLifetime {
		return EnrollToken{}, secret.String{}, ErrBadInput
	}
	if n.Label != "" && !name.ValidComponent(n.Label) {
		return EnrollToken{}, secret.String{}, ErrBadInput
	}
	if n.IdentityName != "" && !name.Valid(n.IdentityName) {
		return EnrollToken{}, secret.String{}, ErrBadInput
	}

	var (
		raw  secret.String
		hash string
		err  error
	)
	if n.Value.IsZero() {
		raw, hash, err = credential.New(credential.EnrollmentToken)
		if err != nil {
			return EnrollToken{}, secret.String{}, err
		}
	} else {
		v := n.Value.Reveal()
		if !validEnrollForm(v) {
			return EnrollToken{}, secret.String{}, ErrBadInput
		}
		raw = n.Value
		hash = credential.Hash(v)
	}
	if !validSHA256Hex(hash) {
		return EnrollToken{}, secret.String{}, ErrBadInput
	}

	d := s.db.Dialect()
	p := d.Placeholder

	var scopeArg sql.NullInt64
	var scopeCopy *int64
	if n.ScopeID != nil {
		sid := *n.ScopeID
		if sid <= 0 {
			return EnrollToken{}, secret.String{}, ports.ErrNotFound
		}
		state, err := s.lockScopeState(ctx, tx, sid)
		if err != nil {
			return EnrollToken{}, secret.String{}, err
		}
		if state != "open" {
			return EnrollToken{}, secret.String{}, ErrScopeNotOpen
		}
		scopeArg = sql.NullInt64{Int64: sid, Valid: true}
		scopeCopy = &sid
	}

	var idArg sql.NullInt64
	var idCopy *int64
	if n.IdentityID != nil {
		iid := *n.IdentityID
		if iid <= 0 {
			return EnrollToken{}, secret.String{}, ports.ErrNotFound
		}
		var kind string
		var retiredAt sql.NullTime
		err := tx.QueryRowContext(ctx,
			"SELECT kind, retired_at FROM identities WHERE id = "+p(1), iid).Scan(&kind, &retiredAt)
		if errors.Is(err, sql.ErrNoRows) {
			return EnrollToken{}, secret.String{}, ports.ErrNotFound
		}
		if err != nil {
			return EnrollToken{}, secret.String{}, s.db.Describe("identities: check enroll target identity", err)
		}
		if kind != string(access.Agent) {
			return EnrollToken{}, secret.String{}, ErrBadInput
		}
		if retiredAt.Valid {
			return EnrollToken{}, secret.String{}, ports.ErrRetired
		}
		idArg = sql.NullInt64{Int64: iid, Valid: true}
		idCopy = &iid
	}

	labelArg := sql.NullString{String: n.Label, Valid: n.Label != ""}
	nameArg := sql.NullString{String: n.IdentityName, Valid: n.IdentityName != ""}

	id, err := d.InsertReturningID(ctx, tx,
		"INSERT INTO enroll_tokens (token_hash, label, identity_name, identity_id, scope_id, uses_left, expires_at, created_at, replaces)"+
			" VALUES ("+p(1)+", "+p(2)+", "+p(3)+", "+p(4)+", "+p(5)+", "+p(6)+", "+d.NowPlusMillis(p(7))+", "+d.Now()+", "+p(8)+")",
		hash, labelArg, nameArg, idArg, scopeArg, n.Uses, n.Lifetime.Milliseconds(), d.Bool(n.Replaces))
	if err != nil {
		return EnrollToken{}, secret.String{}, err // already described
	}

	var expiresAt, createdAt time.Time
	if err := tx.QueryRowContext(ctx,
		"SELECT expires_at, created_at FROM enroll_tokens WHERE id = "+p(1), id).Scan(&expiresAt, &createdAt); err != nil {
		return EnrollToken{}, secret.String{}, s.db.Describe("identities: read enroll token timestamps", err)
	}

	return EnrollToken{
		ID:           id,
		Label:        n.Label,
		IdentityName: n.IdentityName,
		IdentityID:   idCopy,
		ScopeID:      scopeCopy,
		UsesLeft:     n.Uses,
		ExpiresAt:    expiresAt.UTC().Truncate(time.Millisecond),
		CreatedAt:    createdAt.UTC().Truncate(time.Millisecond),
		Replaces:     n.Replaces,
	}, raw, nil
}

func (s *Store) enrollSelectColumns() string {
	d := s.db.Dialect()
	return "id, label, identity_name, identity_id, scope_id, uses_left, expires_at, created_at, CASE WHEN replaces = " + d.Placeholder(1) + " THEN 1 ELSE 0 END, revoked_at"
}

func scanEnrollToken(scan func(dest ...any) error) (EnrollToken, error) {
	var (
		tok       EnrollToken
		label     sql.NullString
		identName sql.NullString
		identID   sql.NullInt64
		scopeID   sql.NullInt64
		replaces  int64
		revokedAt sql.NullTime
	)
	if err := scan(&tok.ID, &label, &identName, &identID, &scopeID, &tok.UsesLeft, &tok.ExpiresAt, &tok.CreatedAt, &replaces, &revokedAt); err != nil {
		return EnrollToken{}, err
	}
	if label.Valid {
		tok.Label = label.String
	}
	if identName.Valid {
		tok.IdentityName = identName.String
	}
	if identID.Valid {
		v := identID.Int64
		tok.IdentityID = &v
	}
	if scopeID.Valid {
		v := scopeID.Int64
		tok.ScopeID = &v
	}
	tok.ExpiresAt = tok.ExpiresAt.UTC().Truncate(time.Millisecond)
	tok.CreatedAt = tok.CreatedAt.UTC().Truncate(time.Millisecond)
	tok.Replaces = replaces == 1
	if revokedAt.Valid {
		t := revokedAt.Time.UTC().Truncate(time.Millisecond)
		tok.RevokedAt = &t
	}
	return tok, nil
}

// EnrollTokenByID returns the enrollment token with id, or ports.ErrNotFound.
func (s *Store) EnrollTokenByID(ctx context.Context, q dialect.Queryer, id int64) (EnrollToken, error) {
	if id <= 0 {
		return EnrollToken{}, ports.ErrNotFound
	}
	d := s.db.Dialect()
	p := d.Placeholder
	row := q.QueryRowContext(ctx,
		"SELECT "+s.enrollSelectColumns()+" FROM enroll_tokens WHERE id = "+p(2),
		d.Bool(true), id)
	tok, err := scanEnrollToken(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return EnrollToken{}, ports.ErrNotFound
	}
	if err != nil {
		return EnrollToken{}, s.db.Describe("identities: enroll token by id", err)
	}
	return tok, nil
}

// ListEnrollTokens returns up to limit enrollment tokens ordered by id ascending,
// starting strictly after after.ID when after is non-nil (identity-54, api-40).
func (s *Store) ListEnrollTokens(ctx context.Context, q dialect.Queryer, after *cursor.Position, limit int) (items []EnrollToken, more bool, err error) {
	if limit < 1 || limit > maxEnrollLimit {
		return nil, false, ErrBadInput
	}
	d := s.db.Dialect()
	p := d.Placeholder
	var (
		query string
		args  []any
	)
	if after != nil {
		query = "SELECT " + s.enrollSelectColumns() + " FROM enroll_tokens WHERE id > " + p(2) + " ORDER BY id ASC" + d.Limit(p(3))
		args = []any{d.Bool(true), after.ID, limit + 1}
	} else {
		query = "SELECT " + s.enrollSelectColumns() + " FROM enroll_tokens ORDER BY id ASC" + d.Limit(p(2))
		args = []any{d.Bool(true), limit + 1}
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, s.db.Describe("identities: list enroll tokens", err)
	}
	defer func() { _ = rows.Close() }()

	items = make([]EnrollToken, 0, limit)
	for rows.Next() {
		tok, err := scanEnrollToken(rows.Scan)
		if err != nil {
			return nil, false, s.db.Describe("identities: scan enroll token", err)
		}
		if len(items) == limit {
			more = true
			break
		}
		items = append(items, tok)
	}
	if err := rows.Err(); err != nil {
		return nil, false, s.db.Describe("identities: iterate enroll tokens", err)
	}
	return items, more, nil
}

// RevokeEnrollToken locks the row for id, sets revoked_at when not already
// revoked, and returns the token (identity-54). A token already revoked is
// returned unchanged. Returns ports.ErrNotFound when id does not exist.
//
// Callers that also lock identities rows in tx (such as RevokeEnrollmentToken
// calling kit.LockCaller) must call LockEnrollToken before locking identities
// so global lock order (enroll_tokens before identities) is preserved.
func (s *Store) RevokeEnrollToken(ctx context.Context, tx *sql.Tx, id int64) (EnrollToken, error) {
	if id <= 0 {
		return EnrollToken{}, ports.ErrNotFound
	}
	d := s.db.Dialect()
	p := d.Placeholder
	setup, suffix, reset, err := d.ForUpdate(store.LockWait)
	if err != nil {
		return EnrollToken{}, err
	}
	if setup != "" {
		if _, err := tx.ExecContext(ctx, setup); err != nil {
			return EnrollToken{}, s.db.Describe("identities: revoke enroll lock setup", err)
		}
	}
	row := tx.QueryRowContext(ctx,
		"SELECT "+s.enrollSelectColumns()+" FROM enroll_tokens WHERE id = "+p(2)+suffix, //nolint:gosec // dialect text and placeholders only; values are bound
		d.Bool(true), id)
	tok, serr := scanEnrollToken(row.Scan)
	if serr != nil && !errors.Is(serr, sql.ErrNoRows) {
		return EnrollToken{}, s.db.Describe("identities: lock enroll token", serr)
	}
	if reset != "" {
		if _, err := tx.ExecContext(ctx, reset); err != nil {
			return EnrollToken{}, s.db.Describe("identities: revoke enroll lock reset", err)
		}
	}
	if errors.Is(serr, sql.ErrNoRows) {
		return EnrollToken{}, ports.ErrNotFound
	}
	if tok.RevokedAt != nil {
		return tok, nil
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE enroll_tokens SET revoked_at = "+d.Now()+" WHERE id = "+p(1), //nolint:gosec // dialect text and placeholder only; id is bound
		id); err != nil {
		return EnrollToken{}, s.db.Describe("identities: revoke enroll token", err)
	}
	var revokedAt time.Time
	if err := tx.QueryRowContext(ctx, "SELECT revoked_at FROM enroll_tokens WHERE id = "+p(1), id).Scan(&revokedAt); err != nil {
		return EnrollToken{}, s.db.Describe("identities: read revoked_at", err)
	}
	rt := revokedAt.UTC().Truncate(time.Millisecond)
	tok.RevokedAt = &rt
	return tok, nil
}

// PeekEnrollToken reads a valid (unspent, unrevoked, unexpired by the database
// clock) enrollment token by its raw secret without locking or modifying it.
// Returns ErrTokenInvalid for any invalid, unknown, spent, revoked, or expired token.
func (s *Store) PeekEnrollToken(ctx context.Context, q dialect.Queryer, raw string) (EnrollToken, error) {
	if !validEnrollForm(raw) {
		return EnrollToken{}, ErrTokenInvalid
	}
	hash := credential.Hash(raw)
	d := s.db.Dialect()
	p := d.Placeholder
	row := q.QueryRowContext(ctx,
		"SELECT "+s.enrollSelectColumns()+" FROM enroll_tokens"+
			" WHERE token_hash = "+p(2)+" AND uses_left > 0 AND revoked_at IS NULL AND expires_at > "+d.Now(),
		d.Bool(true), hash)
	tok, err := scanEnrollToken(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return EnrollToken{}, ErrTokenInvalid
	}
	if err != nil {
		return EnrollToken{}, s.db.Describe("identities: peek enroll token", err)
	}
	return tok, nil
}

// SpendEnrollToken atomically consumes one use of raw inside tx by running an
// UPDATE gated on uses_left > 0 AND revoked_at IS NULL AND expires_at > now
// and checking RowsAffected (identity-13). Returns ErrTokenInvalid for an
// unknown, malformed, spent, expired, or revoked token.
func (s *Store) SpendEnrollToken(ctx context.Context, tx *sql.Tx, raw string) (EnrollToken, error) {
	if !validEnrollForm(raw) {
		return EnrollToken{}, ErrTokenInvalid
	}
	hash := credential.Hash(raw)
	d := s.db.Dialect()
	p := d.Placeholder
	res, err := tx.ExecContext(ctx,
		"UPDATE enroll_tokens SET uses_left = uses_left - 1"+ //nolint:gosec // dialect text and placeholder only; hash is bound
			" WHERE token_hash = "+p(1)+" AND uses_left > 0 AND revoked_at IS NULL AND expires_at > "+d.Now(),
		hash)
	if err != nil {
		return EnrollToken{}, s.db.Describe("identities: spend enroll token", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return EnrollToken{}, s.db.Describe("identities: spend enroll token rows", err)
	}
	if n == 0 {
		return EnrollToken{}, ErrTokenInvalid
	}
	hook.Reach(ctx, "identities.enroll.after_spend")

	row := tx.QueryRowContext(ctx,
		"SELECT "+s.enrollSelectColumns()+" FROM enroll_tokens WHERE token_hash = "+p(2), //nolint:gosec // dialect text and placeholders only; values are bound
		d.Bool(true), hash)
	tok, err := scanEnrollToken(row.Scan)
	if err != nil {
		return EnrollToken{}, s.db.Describe("identities: read spent enroll token", err)
	}
	return tok, nil
}

// LockForIssue acquires lock_rows("admins") unconditionally before any scope,
// identity, or enroll_tokens lock on every transaction that calls
// IssueEnrollToken. Serializing enrollment-token issuance behind "admins"
// closes any race where a bound token is inserted after LockForReset or
// LockForRetire scans enroll_tokens (before locking identities), preventing
// lock-order cycles on both PostgreSQL and Oracle.
func (s *Store) LockForIssue(ctx context.Context, tx *sql.Tx, wait time.Duration) error {
	return locks.Acquire(ctx, tx, s.db.Dialect(), "admins", wait)
}

func (s *Store) boundTokenWhere(identityID int64, identityName string, replacesOnly bool) (where string, args []any) {
	d := s.db.Dialect()
	p := d.Placeholder
	switch {
	case identityID > 0 && identityName != "":
		where = "(identity_id = " + p(1) + " OR identity_name = " + p(2) + ")"
		args = []any{identityID, identityName}
	case identityID > 0:
		where = "identity_id = " + p(1)
		args = []any{identityID}
	default:
		where = "identity_name = " + p(1)
		args = []any{identityName}
	}
	where += " AND uses_left > 0 AND revoked_at IS NULL"
	if replacesOnly {
		where += " AND replaces = " + p(len(args)+1)
		args = append(args, d.Bool(true))
	}
	return where, args
}

// lockBoundTokens locks all unspent, unrevoked enrollment tokens bound to
// identityID or identityName in tx before locking identities. Callers MUST
// hold lock_rows("admins") first: PostgreSQL honors ORDER BY id, while Oracle
// FOR UPDATE locks rows in access-path order rather than ORDER BY id, so this
// multi-row prelock is deadlock-free strictly because "admins" serializes
// every multi-row token locker (LockForReset and LockForRetire).
func (s *Store) lockBoundTokens(ctx context.Context, tx *sql.Tx, identityID int64, identityName string, replacesOnly bool) error {
	if identityID <= 0 && identityName == "" {
		return nil
	}
	d := s.db.Dialect()
	setup, suffix, reset, err := d.ForUpdate(store.LockWait)
	if err != nil {
		return err
	}
	if setup != "" {
		if _, err := tx.ExecContext(ctx, setup); err != nil {
			return s.db.Describe("identities: lock bound enroll tokens setup", err)
		}
	}
	where, args := s.boundTokenWhere(identityID, identityName, replacesOnly)
	query := "SELECT id FROM enroll_tokens WHERE " + where + " ORDER BY id" + suffix //nolint:gosec // dialect text and placeholders only; values are bound
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return s.db.Describe("identities: lock bound enroll tokens", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return s.db.Describe("identities: scan locked bound enroll token", err)
		}
	}
	if err := rows.Err(); err != nil {
		return s.db.Describe("identities: lock bound enroll tokens rows", err)
	}
	if err := rows.Close(); err != nil {
		return s.db.Describe("identities: close locked bound enroll tokens", err)
	}
	if reset != "" {
		if _, err := tx.ExecContext(ctx, reset); err != nil {
			return s.db.Describe("identities: lock bound enroll tokens reset", err)
		}
	}
	return nil
}

// RevokeBoundTokens revokes all unspent, unrevoked enrollment tokens bound to
// identityID or identityName inside tx. When replacesOnly is true, only reset
// tokens (replaces = true) are revoked. Spent tokens are left untouched.
//
// Lock precondition: global lock order places enroll_tokens before identities;
// callers that also hold identity row locks (reset_credential and retirement)
// must lock bound enroll_tokens rows before locking identities so concurrent
// SpendEnrollToken calls cannot deadlock.
func (s *Store) RevokeBoundTokens(ctx context.Context, tx *sql.Tx, identityID int64, identityName string, replacesOnly bool) (int64, error) {
	if identityID <= 0 && identityName == "" {
		return 0, nil
	}
	d := s.db.Dialect()
	where, args := s.boundTokenWhere(identityID, identityName, replacesOnly)
	query := "UPDATE enroll_tokens SET revoked_at = " + d.Now() + " WHERE " + where //nolint:gosec // dialect text and placeholders only; values are bound

	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, s.db.Describe("identities: revoke bound enroll tokens", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, s.db.Describe("identities: revoke bound enroll tokens rows", err)
	}
	return n, nil
}
