package tasks

import (
	"context"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// The maintenance lease is the one row of maintenance_lease. Each change is one
// statement that commits at once, holds no other lock, and is timed by the
// database clock.

// TakeLease takes or renews the maintenance lease (health-05): holder, until
// ttl from now, when the lease is holder's or its expires_at has passed. It
// reports whether holder has it.
func (s *Store) TakeLease(ctx context.Context, holder string, ttl time.Duration) (bool, error) {
	q := &dialect.Binder{D: s.db.Dialect()}
	// The values are bound in the order of the text.
	stmt := "UPDATE maintenance_lease SET holder = " + q.Bind(holder)
	stmt += ", expires_at = " + q.D.NowPlusMillis(q.Bind(ttl.Milliseconds()))
	stmt += " WHERE holder = " + q.Bind(holder) + " OR expires_at <= " + q.D.Now()
	res, err := s.db.SQL().ExecContext(ctx, stmt, q.Args...)
	if err != nil {
		return false, s.db.Describe("tasks: take the maintenance lease", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, s.db.Describe("tasks: take the maintenance lease", err)
	}
	return n == 1, nil
}

// ReleaseLease frees the lease when holder has it, so that another can take it
// at once. Another holder's lease is left as it is.
func (s *Store) ReleaseLease(ctx context.Context, holder string) error {
	q := &dialect.Binder{D: s.db.Dialect()}
	// 1 ms back: the column rounds to milliseconds, and may round up past a
	// take that follows at once.
	stmt := "UPDATE maintenance_lease SET holder = NULL, expires_at = " + q.D.NowPlusMillis(q.Bind(int64(-1)))
	stmt += " WHERE holder = " + q.Bind(holder)
	if _, err := s.db.SQL().ExecContext(ctx, stmt, q.Args...); err != nil {
		return s.db.Describe("tasks: release the maintenance lease", err)
	}
	return nil
}
