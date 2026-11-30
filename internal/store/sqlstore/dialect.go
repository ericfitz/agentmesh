package sqlstore

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/ericfitz/agentmesh/internal/search"
	"github.com/ericfitz/agentmesh/internal/store"
)

// Dialect holds the only engine-specific code (plan choice 3).
type Dialect interface {
	Name() store.Engine
	BindType() int              // sqlx.QUESTION or sqlx.DOLLAR
	IsRetryable(err error) bool // choice 5
	// IsReadOnlyViolation: Postgres SQLSTATE 25006 (a write reached the READ
	// ONLY transaction); SQLite: always false (a deferred begin upgrades to a
	// write silently, so the Go-side guard is the only one there).
	IsReadOnlyViolation(err error) bool
	// IsEmpty: no user tables.
	IsEmpty(ctx context.Context, db *sqlx.DB) (bool, error)
	// TableExists is the same catalog query for one table. Open asks for
	// "schema_meta" before selecting from it, so ErrNotAgentmesh never
	// depends on classifying an engine's error.
	TableExists(ctx context.Context, db *sqlx.DB, name string) (bool, error)
	// Columns maps each user table of the database (SQLite: the main schema;
	// Postgres: the current schema) to its column names, generated columns
	// included, in one catalog query. A table is present exactly when it
	// has a key.
	Columns(ctx context.Context, db *sqlx.DB) (map[string][]string, error)
	Stamp(ctx context.Context, db *sqlx.DB) error          // SQLite: PRAGMA application_id; Postgres: no-op
	CheckStamp(ctx context.Context, db *sqlx.DB) error     // SQLite: ErrNotAgentmesh on mismatch; Postgres: no-op
	LockMigrations(ctx context.Context, tx *sqlx.Tx) error // SQLite: no-op (immediate tx); Postgres: advisory lock
	LockAppend(ctx context.Context, tx *sqlx.Tx) error     // SQLite: no-op; Postgres: LOCK TABLE seq_counter (choice 4)
	// TextSearch (Task 10) returns a condition on alias m with ? placeholders.
	TextSearch(q search.Query) (cond string, args []any, err error)
	// NotifyAppend runs inside the append transaction: Postgres queues a NOTIFY
	// (delivered on commit, dropped on rollback; Decision 52), SQLite does nothing.
	NotifyAppend(ctx context.Context, tx *sqlx.Tx, channelID int64, seq int64) error
	// Usage and Reclaim back store.Space.
	Usage(ctx context.Context, db *sqlx.DB) (store.Usage, error)
	Reclaim(ctx context.Context, db *sqlx.DB) error
}

// Locker is the optional Postgres form of Locks. A dialect that implements
// it holds the lock on conn; one that does not gets the leases row.
type Locker interface {
	TryLock(ctx context.Context, conn *sql.Conn, name string) (bool, error)
	Unlock(ctx context.Context, conn *sql.Conn) error
}

// Backoffer is an optional Dialect extension: the wait before retry
// attempt+1 after attempt (counting from 1) failed with a retryable error
// (Decision 69's jittered backoff; Postgres only).
type Backoffer interface {
	Backoff(attempt int) time.Duration
}

// Migration is one schema step; Version is the version reached by running Up.
type Migration struct {
	Version int
	// Tables names the tables the step creates (CreatedTables of its SQL).
	// Open refuses a database at or past this version that lacks one of them
	// (issue #42); a step with no Tables is not checked.
	Tables []string
	// Columns maps each table the step creates with CREATE TABLE to its
	// column names (CreatedColumns of its SQL); Open refuses a table that
	// lacks one (issue #53). Columns come only from CREATE TABLE statements, so
	// a later step that adds a column with ALTER TABLE ADD COLUMN is not
	// checked unless its Columns say so. A virtual table has no entry.
	Columns map[string][]string
	Up      func(ctx context.Context, tx *sqlx.Tx) error
}

// Options configures Open.
type Options struct {
	Migrations []Migration  // nil: the engine's set; tests may pass the engine's set plus extra steps
	TxAttempts int          // 0: 1 here; the Postgres engine substitutes its own default (5) before calling Open
	Now        func() int64 // nil: time.Now().UnixMilli(); schema_meta.created_at only
	// Logger receives the error logged when a read finds an identity row
	// that is an administrator or a human holding a scope (spec 4.3, 4.5).
	// nil: slog.Default().
	Logger *slog.Logger
}
