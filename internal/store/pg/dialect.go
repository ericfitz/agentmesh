package pg

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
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

// SessionSetup sets the search path to the owner's schema alone.
func (Dialect) SessionSetup(owner string) string { return `SET search_path TO "` + owner + `"` }

// Bool returns b: the column is boolean.
func (Dialect) Bool(b bool) any { return b }

// NowPlusMillis is Now plus the bound number of milliseconds.
func (d Dialect) NowPlusMillis(placeholder string) string {
	dialect.MustPlaceholder(placeholderPattern, placeholder)
	return d.Now() + " + " + placeholder + "::double precision * interval '1 millisecond'"
}

// ForUpdate sets a transaction-local lock timeout of wait (rounded up to a
// whole millisecond: '0ms' would wait forever) before the SELECT, and resets
// it after the SELECT, so later row waits in the transaction are not bounded
// by it (Oracle's WAIT covers one statement). SET LOCAL lasts to the end of
// the transaction, so all three run inside one.
func (Dialect) ForUpdate(wait time.Duration) (setup, suffix, reset string, err error) {
	if wait <= 0 || wait > dialect.MaxWait {
		return "", "", "", dialect.ErrBadWait
	}
	ms := wait / time.Millisecond
	if wait%time.Millisecond != 0 {
		ms++
	}
	return "SET LOCAL lock_timeout = '" + strconv.FormatInt(int64(ms), 10) + "ms'",
		" FOR UPDATE",
		"SET LOCAL lock_timeout = DEFAULT",
		nil
}

// Upsert is INSERT ... ON CONFLICT (keyCols) DO UPDATE SET setCols (DO
// NOTHING when setCols is empty).
func (d Dialect) Upsert(table string, keyCols, setCols []string) string {
	dialect.MustIdent(table)
	dialect.MustIdent(keyCols...)
	dialect.MustIdent(setCols...)
	if len(keyCols) == 0 {
		panic("dialect: Upsert needs at least one key column")
	}
	cols := append(append([]string{}, keyCols...), setCols...)
	ph := make([]string, len(cols))
	for i := range cols {
		ph[i] = d.Placeholder(i + 1)
	}
	var b strings.Builder
	b.WriteString("INSERT INTO " + table + " (" + strings.Join(cols, ", ") + ") VALUES (" + strings.Join(ph, ", ") + ")")
	b.WriteString(" ON CONFLICT (" + strings.Join(keyCols, ", ") + ")")
	if len(setCols) == 0 {
		b.WriteString(" DO NOTHING")
		return b.String()
	}
	set := make([]string, len(setCols))
	for i, c := range setCols {
		set[i] = c + " = EXCLUDED." + c
	}
	b.WriteString(" DO UPDATE SET " + strings.Join(set, ", "))
	return b.String()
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
