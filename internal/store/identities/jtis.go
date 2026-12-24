package identities

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

const maxAssertionJTIBytes = 256

// Assertion JTI replay protection errors (identity-28, api-33).
var (
	ErrReplay           = errors.New("identities: assertion replayed")
	ErrAssertionExpired = errors.New("identities: assertion expired before it was recorded")
)

// JTI purge bounds (Task A.7).
const (
	JTIPurgeBatch = 100
	JTIPurgeBound = time.Second
)

// jtiPurgeMargin is how long a row stays after it expired before a purge takes
// it, so that replicas or database instances whose clocks differ slightly never
// purge a row that RecordJTI elsewhere still counts as live.
const jtiPurgeMargin = 5 * time.Second

// RecordJTI inserts (identity_id, jti, expires_at) into assertion_jtis inside
// tx (after idrow.LockLive). A duplicate key returns ErrReplay.
//
// After the INSERT, RecordJTI reads the database clock in a separate statement
// on tx (Dialect.Now is wall-clock time on both engines, never transaction
// start) and returns ErrAssertionExpired when exp is not strictly after it,
// closing the race where a concurrent PurgeJTIs removed an expired row before a
// pre-verified replay inserted. On either error the caller rolls tx back.
func (s *Store) RecordJTI(ctx context.Context, tx *sql.Tx, identityID int64, jti string, exp time.Time) error {
	if identityID <= 0 || len(jti) == 0 || len(jti) > maxAssertionJTIBytes || exp.IsZero() {
		return ErrBadInput
	}
	d := s.db.Dialect()
	p := d.Placeholder
	expUTC := exp.UTC().Truncate(time.Millisecond)

	if _, err := tx.ExecContext(ctx,
		"INSERT INTO assertion_jtis (identity_id, jti, expires_at) VALUES ("+p(1)+", "+p(2)+", "+d.TimeParam(p(3))+")", //nolint:gosec // dialect placeholders only; values are bound
		identityID, jti, expUTC); err != nil {
		if s.db.Class(err) == dialect.UniqueViolation {
			return ErrReplay
		}
		return s.db.Describe("identities: record assertion jti", err)
	}

	nowQ := "SELECT " + d.Now()
	if d.Engine() == dialect.Oracle {
		nowQ += " FROM dual"
	}
	var dbNow time.Time
	if err := tx.QueryRowContext(ctx, nowQ).Scan(&dbNow); err != nil {
		return s.db.Describe("identities: read clock after jti record", err)
	}
	if !expUTC.After(dbNow.UTC()) {
		return ErrAssertionExpired
	}
	return nil
}

// PurgeJTIs deletes at most JTIPurgeBatch rows expired by more than
// jtiPurgeMargin from assertion_jtis in its own transaction bounded by JTIPurgeBound. Callers log any error with its
// dialect class and continue.
func (s *Store) PurgeJTIs(ctx context.Context) (deleted int64, err error) {
	pctx, cancel := context.WithTimeout(ctx, JTIPurgeBound)
	defer cancel()

	d := s.db.Dialect()
	p := d.Placeholder
	stmt := "DELETE FROM assertion_jtis" + //nolint:gosec // dialect SQL fragments only; limit is bound
		" WHERE (identity_id, jti) IN (" +
		"SELECT identity_id, jti FROM assertion_jtis" +
		" WHERE expires_at < " + d.NowPlusMillis(p(1)) +
		" ORDER BY expires_at" + d.Limit(p(2)) +
		")"

	err = s.db.InTx(pctx, func(tx *sql.Tx) error {
		res, derr := tx.ExecContext(pctx, stmt, -jtiPurgeMargin.Milliseconds(), JTIPurgeBatch)
		if derr != nil {
			return s.db.Describe("identities: purge assertion jtis", derr)
		}
		n, rerr := res.RowsAffected()
		if rerr != nil {
			return s.db.Describe("identities: purge jtis rows affected", rerr)
		}
		deleted = n
		hook.Reach(pctx, "identity.jti.purge.before_commit")
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}
