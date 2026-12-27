package ora

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sijms/go-ora/v3/network"
	"github.com/sijms/go-ora/v3/types"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/words"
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

// NoTable reports ORA-00942, which also answers a table the login holds no
// grant on: a missing grant reads as absence.
func (Dialect) NoTable(err error) bool {
	var oe *network.OracleError
	return errors.As(err, &oe) && oe.ErrCode == 942
}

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

// Text returns s: the column is a CLOB, and go-ora v3 binds a plain string of
// any length to one. go-ora's Clob would leave a temporary LOB per value on
// the server until the session ends. "" is nil (NULL), as Oracle stores it.
func (Dialect) Text(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// WordsParam binds the words as a CLOB; they are never empty.
func (d Dialect) WordsParam(t words.Text, b *dialect.Binder) string {
	return b.Bind(d.Text(t.Oracle()))
}

// WordsMatch is CONTAINS with label 1, which WordsScore names.
func (d Dialect) WordsMatch(b *dialect.Binder, column string, q words.Query) string {
	return "CONTAINS(" + column + ", " + b.Bind(d.Text(q.Oracle())) + ", 1) > 0"
}

// WordsScore is the SCORE of WordsMatch; the query template sets the COUNT
// algorithm, so it binds nothing.
func (Dialect) WordsScore(*dialect.Binder, string, words.Query) string { return "SCORE(1)" }

// BindTime turns a time argument into a TIMESTAMP WITH TIME ZONE, reporting
// whether nv held one. go-ora v3 binds a bare time.Time as a DATE, which
// drops the fraction of a second and fails SYS_EXTRACT_UTC (ORA-30175). Every
// Oracle connection's argument check calls it.
func BindTime(nv *driver.NamedValue) bool {
	switch nv.Value.(type) {
	case time.Time, *time.Time, driver.Valuer:
	default:
		return false
	}
	v, err := driver.DefaultParameterConverter.ConvertValue(nv.Value)
	t, ok := v.(time.Time)
	if err != nil || !ok {
		return false
	}
	nv.Value = types.NewTimeStampTZ(t.UTC())
	return true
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
