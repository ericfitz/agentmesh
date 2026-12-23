package ora

import (
	"context"
	"database/sql"
	"regexp"
	"strconv"
	"strings"
	"time"

	goora "github.com/sijms/go-ora/v2"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

var placeholderPattern = regexp.MustCompile(`^:[1-9][0-9]{0,4}$`)

// Dialect is the Oracle dialect.
type Dialect struct{}

var _ dialect.Dialect = Dialect{}

// Engine returns dialect.Oracle.
func (Dialect) Engine() dialect.Engine { return dialect.Oracle }

// Placeholder returns :n.
func (Dialect) Placeholder(n int) string { return ":" + strconv.Itoa(n) }

// Now is the database clock in UTC.
func (Dialect) Now() string { return "SYS_EXTRACT_UTC(SYSTIMESTAMP)" }

// SessionSetup makes the owner (stored in upper case) the current schema and
// sets the session time zone to UTC and NLS_SORT and NLS_COMP to BINARY (byte
// order and byte comparison whatever the client's NLS settings), in one ALTER
// SESSION (its SET clause takes several parameter = value pairs).
func (Dialect) SessionSetup(owner string) string {
	return `ALTER SESSION SET CURRENT_SCHEMA = "` + strings.ToUpper(owner) + `" TIME_ZONE = '+00:00' NLS_SORT = BINARY NLS_COMP = BINARY`
}

// Bool returns 1 or 0: the column is NUMBER(1).
func (Dialect) Bool(b bool) any {
	if b {
		return 1
	}
	return 0
}

// Text returns go-ora's Clob holding s: the column is a CLOB, and go-ora does
// not bind a plain string over 32767 bytes to one. "" is nil (NULL), as Oracle
// stores it.
func (Dialect) Text(s string) any {
	if s == "" {
		return nil
	}
	return goora.Clob{String: s, Valid: true}
}

// TimeParam is SYS_EXTRACT_UTC(placeholder): go-ora binds a time.Time as
// TIMESTAMP WITH TIME ZONE, and this makes it a bare UTC TIMESTAMP, so the
// TIMESTAMP(3) column it meets stays bare and indexable.
func (Dialect) TimeParam(placeholder string) string {
	dialect.MustPlaceholder(placeholderPattern, placeholder)
	return "SYS_EXTRACT_UTC(" + placeholder + ")"
}

// NowPlusMillis is Now plus the bound number of milliseconds.
func (d Dialect) NowPlusMillis(placeholder string) string {
	dialect.MustPlaceholder(placeholderPattern, placeholder)
	return d.Now() + " + NUMTODSINTERVAL(" + placeholder + " / 1000, 'SECOND')"
}

// ForUpdate is FOR UPDATE WAIT n, n the wait in whole seconds rounded up and
// at least 1; the wait covers the one statement, so there is no setup or
// reset.
func (Dialect) ForUpdate(wait time.Duration) (setup, suffix, reset string, err error) {
	if wait <= 0 || wait > dialect.MaxWait {
		return "", "", "", dialect.ErrBadWait
	}
	s := wait / time.Second
	if wait%time.Second != 0 {
		s++
	}
	return "", " FOR UPDATE WAIT " + strconv.FormatInt(int64(s), 10), "", nil
}

// Upsert is MERGE INTO table USING (SELECT :1 AS k ... FROM dual): each
// placeholder appears once, so the arguments are the same as Postgres's.
// The key columns are never in the UPDATE SET.
func (d Dialect) Upsert(table string, keyCols, setCols []string) string {
	dialect.MustIdent(table)
	dialect.MustIdent(keyCols...)
	dialect.MustIdent(setCols...)
	if len(keyCols) == 0 {
		panic("dialect: Upsert needs at least one key column")
	}
	cols := append(append([]string{}, keyCols...), setCols...)
	sel := make([]string, len(cols))
	vals := make([]string, len(cols))
	for i, c := range cols {
		sel[i] = d.Placeholder(i+1) + " AS " + c
		vals[i] = "s." + c
	}
	on := make([]string, len(keyCols))
	for i, c := range keyCols {
		on[i] = "t." + c + " = s." + c
	}
	var b strings.Builder
	b.WriteString("MERGE INTO " + table + " t USING (SELECT " + strings.Join(sel, ", ") + " FROM dual) s")
	b.WriteString(" ON (" + strings.Join(on, " AND ") + ")")
	if len(setCols) > 0 {
		set := make([]string, len(setCols))
		for i, c := range setCols {
			set[i] = "t." + c + " = s." + c
		}
		b.WriteString(" WHEN MATCHED THEN UPDATE SET " + strings.Join(set, ", "))
	}
	b.WriteString(" WHEN NOT MATCHED THEN INSERT (" + strings.Join(cols, ", ") + ") VALUES (" + strings.Join(vals, ", ") + ")")
	return b.String()
}

// SessionChildHint keeps a large IN list from scanning unrelated owners' rows.
// The table and index must match the unaliased DELETE. The plan tests check
// the actual range scan because Oracle can silently ignore a hint.
func (Dialect) SessionChildHint(child dialect.SessionChild) string {
	return [...]string{
		dialect.SessionCursors:       "/*+ INDEX_RS_ASC(cursors curs_pk) */ ",
		dialect.SessionBatchItems:    "/*+ INDEX_RS_ASC(batch_items bitm_pk) */ ",
		dialect.SessionBatchChannels: "/*+ INDEX_RS_ASC(batch_channels bchn_pk) */ ",
	}[child]
}

// Limit is FETCH FIRST n ROWS ONLY.
func (Dialect) Limit(placeholder string) string {
	dialect.MustPlaceholder(placeholderPattern, placeholder)
	return " FETCH FIRST " + placeholder + " ROWS ONLY"
}

// KeysetAfter is c1 >= p1a AND (c1 > p1b OR c2 > p2): three distinct
// placeholders, because go-ora binds positional arguments by occurrence.
func (Dialect) KeysetAfter(c1, c2, p1a, p1b, p2 string) string {
	dialect.MustIdent(c1, c2)
	dialect.MustPlaceholder(placeholderPattern, p1a, p1b, p2)
	if p1a == p1b || p1a == p2 || p1b == p2 {
		panic("dialect: KeysetAfter needs three distinct placeholders")
	}
	return c1 + " >= " + p1a + " AND (" + c1 + " > " + p1b + " OR " + c2 + " > " + p2 + ")"
}

// InsertReturningID appends RETURNING id INTO an out bind after args.
func (d Dialect) InsertReturningID(ctx context.Context, q dialect.Execer, insert string, args ...any) (int64, error) {
	var id int64
	all := append(append([]any{}, args...), sql.Out{Dest: &id})
	if _, err := q.ExecContext(ctx, insert+" RETURNING id INTO "+d.Placeholder(len(args)+1), all...); err != nil {
		return 0, Describe("store: insert returning id", err)
	}
	return id, nil
}

// Classify is Classify.
func (Dialect) Classify(err error) dialect.Class { return Classify(err) }
