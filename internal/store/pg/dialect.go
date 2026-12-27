package pg

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/words"
)

var placeholderPattern = regexp.MustCompile(`^\$[1-9][0-9]{0,4}$`)

// Dialect is the Postgres dialect.
type Dialect struct{}

var _ dialect.Dialect = Dialect{}

// Engine returns dialect.Postgres.
func (Dialect) Engine() dialect.Engine { return dialect.Postgres }

// Placeholder returns $n.
func (Dialect) Placeholder(n int) string { return "$" + strconv.Itoa(n) }

// Now is clock_timestamp(), the wall clock at the moment of the call, as a
// scalar subquery: never now(), which is the transaction's start (issue #2),
// and a subquery so it can be an index condition.
func (Dialect) Now() string { return "(SELECT clock_timestamp())" }

// NoTable reports SQLSTATE 42P01. A table the login holds no grant on answers
// 42501 instead, which is not this.
func (Dialect) NoTable(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "42P01"
}

// SessionSetup sets the search path to the owner's schema alone.
func (Dialect) SessionSetup(owner string) string { return `SET search_path TO "` + owner + `"` }

// Bool returns b: the column is boolean.
func (Dialect) Bool(b bool) any { return b }

// Text returns s: the column is text. "" is nil (NULL).
func (Dialect) Text(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// WordsParam binds the tsvector literal. One without a word is bound as NULL
// and stored as the empty tsvector.
func (d Dialect) WordsParam(t words.Text, b *dialect.Binder) string {
	return "coalesce(" + b.Bind(d.Text(t.Postgres())) + "::text::tsvector, ''::tsvector)"
}

// WordsMatch is column @@ the tsquery.
func (d Dialect) WordsMatch(b *dialect.Binder, column string, q words.Query) string {
	return column + " @@ " + b.Bind(d.Text(q.Postgres())) + "::text::tsquery"
}

// WordsScore is ts_rank.
func (d Dialect) WordsScore(b *dialect.Binder, column string, q words.Query) string {
	return "ts_rank(" + column + ", " + b.Bind(d.Text(q.Postgres())) + "::text::tsquery)"
}

// TimeParam is the placeholder itself: pgx binds a time.Time as timestamptz.
func (Dialect) TimeParam(placeholder string) string {
	dialect.MustPlaceholder(placeholderPattern, placeholder)
	return placeholder
}

// NowPlusMillis is Now plus the bound number of milliseconds.
func (d Dialect) NowPlusMillis(placeholder string) string {
	dialect.MustPlaceholder(placeholderPattern, placeholder)
	return d.Now() + " + " + placeholder + "::double precision * interval '1 millisecond'"
}

// savedLockTimeout is the placeholder setting in which ForUpdate's setup
// keeps, transaction-locally, the lock_timeout it replaces.
const savedLockTimeout = "agentmesh.saved_lock_timeout"

// ForUpdate is FOR NO KEY UPDATE: no key column ever changes, and the weaker
// lock lets a foreign-key child be inserted while the row is held, as on
// Oracle. A DELETE of the row, or an UPDATE of a uniquely indexed column,
// under the lock upgrades it to a full lock on Postgres (Oracle does not),
// and that upgraded wait has no lock_timeout: the reset has already restored
// the earlier one, so only the context bounds it, and it can deadlock. It sets a transaction-local lock timeout of wait (rounded up to a
// whole millisecond: '0ms' would wait forever) before the SELECT, and its
// reset puts back the lock_timeout in effect before the setup (whether the
// session, the transaction or the server set it), so later row waits in the
// transaction keep their own bound (Oracle's WAIT covers one statement).
// The setup saves the old value and sets the new one in one round trip: the
// subquery's set_config runs first, as the WHERE needs its result. Both
// settings are transaction-local, so all three run inside one transaction.
func (Dialect) ForUpdate(wait time.Duration) (setup, suffix, reset string, err error) {
	if wait <= 0 || wait > dialect.MaxWait {
		return "", "", "", dialect.ErrBadWait
	}
	ms := wait / time.Millisecond
	if wait%time.Millisecond != 0 {
		ms++
	}
	return "SELECT set_config('lock_timeout', '" + strconv.FormatInt(int64(ms), 10) + "ms', true)" +
			" FROM (SELECT set_config('" + savedLockTimeout + "', current_setting('lock_timeout'), true) AS saved) s" +
			" WHERE s.saved IS NOT NULL",
		" FOR NO KEY UPDATE",
		"SELECT set_config('lock_timeout', current_setting('" + savedLockTimeout + "'), true)",
		nil
}

// SessionChildHint is empty on PostgreSQL.
func (Dialect) SessionChildHint(child dialect.SessionChild) string {
	if child >= dialect.SessionChildCount {
		panic("pg: unknown session child")
	}
	return ""
}

// Limit is LIMIT.
func (Dialect) Limit(placeholder string) string {
	dialect.MustPlaceholder(placeholderPattern, placeholder)
	return " LIMIT " + placeholder
}

// KeysetAfter is c1 >= p1a AND (c1 > p1b OR c2 > p2).
func (Dialect) KeysetAfter(c1, c2, p1a, p1b, p2 string) string {
	dialect.MustIdent(c1, c2)
	dialect.MustPlaceholder(placeholderPattern, p1a, p1b, p2)
	if p1a == p1b || p1a == p2 || p1b == p2 {
		panic("dialect: KeysetAfter needs three distinct placeholders")
	}
	return c1 + " >= " + p1a + " AND (" + c1 + " > " + p1b + " OR " + c2 + " > " + p2 + ")"
}

// InsertReturningID appends RETURNING id and scans it.
func (Dialect) InsertReturningID(ctx context.Context, q dialect.Execer, insert string, args ...any) (int64, error) {
	var id int64
	if err := q.QueryRowContext(ctx, insert+" RETURNING id", args...).Scan(&id); err != nil {
		return 0, Describe("store: insert returning id", err)
	}
	return id, nil
}

// Classify is Classify.
func (Dialect) Classify(err error) dialect.Class { return Classify(err) }
