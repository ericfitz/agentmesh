// Package dialect is the seam between the shared SQL layer and each engine.
package dialect

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"regexp"
	"slices"
	"time"

	"github.com/ericfitz/agentmesh/internal/words"
)

// Engine names a database engine.
type Engine string

// The engines the store supports.
const (
	Postgres Engine = "postgres"
	Oracle   Engine = "oracle"
)

// Valid reports whether e is one of the supported engines.
func (e Engine) Valid() bool { return e == Postgres || e == Oracle }

// Queryer runs queries. *sql.DB, *sql.Tx and *sql.Conn satisfy it.
type Queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Execer runs queries and statements. *sql.DB, *sql.Tx and *sql.Conn satisfy it.
type Execer interface {
	Queryer
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// ErrBadWait is ForUpdate's answer to a wait of zero or less (Postgres would
// wait forever and Oracle would wait one second) or over MaxWait: no SQL is
// given.
var ErrBadWait = errors.New("dialect: a lock wait must be positive and at most 24 hours")

// MaxWait is the longest lock wait ForUpdate accepts.
const MaxWait = 24 * time.Hour

// SessionChild identifies a child table cleaned up when sessions end.
type SessionChild uint8

// Session children in deletion order. SessionChildCount is the exclusive bound.
const (
	SessionCursors SessionChild = iota
	SessionBatchItems
	SessionBatchChannels
	SessionChildCount
)

// Table returns the fixed deletion target. An invalid key is a programming error.
func (c SessionChild) Table() string {
	return [...]string{SessionCursors: "cursors", SessionBatchItems: "batch_items", SessionBatchChannels: "batch_channels"}[c]
}

// Dialect gives the engine-specific SQL text the shared layer needs.
type Dialect interface {
	Engine() Engine
	// Placeholder is the n-th (1-based) bind placeholder.
	Placeholder(n int) string
	// Now is an expression for the database clock in UTC.
	Now() string
	// SessionSetup is the statement that makes owner the session's schema for
	// unqualified names (and, on Oracle, sets the session time zone to UTC).
	// owner must already match the owner pattern.
	SessionSetup(owner string) string
	// Bool is the value bound for a boolean column.
	Bool(b bool) any
	// Text is the value bound for a text column, a CLOB on Oracle (a stored
	// field is at most 65536 bytes, and its prepared words are longer): s itself on Postgres, go-ora's Clob on Oracle, where a
	// plain string over 32767 bytes does not bind. "" is nil (NULL), as
	// Oracle stores it; the caller refuses it first (store.CheckText).
	Text(s string) any
	// WordsParam binds t and returns the value of a words column. An item
	// without a word is stored too, never as NULL.
	WordsParam(t words.Text, b *Binder) string
	// WordsMatch binds q and returns the condition that the words in column
	// match it. The caller runs no statement for a query that MatchesNothing.
	WordsMatch(b *Binder, column string, q words.Query) string
	// WordsScore is the score of a row that WordsMatch selects with the same
	// column and q, higher for a better match. It comes from the row alone.
	WordsScore(b *Binder, column string, q words.Query) string
	// NowPlusMillis is the database clock plus the number of milliseconds
	// bound at placeholder. Every placeholder argument of a Dialect method
	// must be the engine's form ($n or :n); any other text panics.
	NowPlusMillis(placeholder string) string
	// TimeParam is the bound time at placeholder, as a bare TIMESTAMP in UTC.
	// Every time bound to a statement goes through it, after the caller has
	// made the value UTC and truncated it to milliseconds: go-ora binds every
	// time.Time as TIMESTAMP WITH TIME ZONE, which Oracle compares by
	// converting the TIMESTAMP column (no index range scan) and which stores a
	// non-UTC value's wall clock. On Oracle it is SYS_EXTRACT_UTC(:n); on
	// Postgres the placeholder itself.
	TimeParam(placeholder string) string
	// ForUpdate locks the selected rows, waiting at most wait. setup, the
	// SELECT ending in suffix, and reset run inside one transaction, in that
	// order; reset always runs after the SELECT (either of setup and reset may
	// be empty). On Postgres a failed SELECT aborts the transaction, so its
	// reset fails too and the transaction must be rolled back. A wait of zero
	// or less, or over MaxWait, is ErrBadWait. On Oracle, FOR UPDATE WAIT n
	// can give up up to about a second early (measured on the ADB: WAIT 1
	// answered after 0.41 to 0.56 s), so the effective wait is in (n-1, n]
	// seconds; a caller that expects a held row passes 2 s or more. The wait
	// is not rounded up further: the applier's release relies on WAIT 4
	// ending inside its 5 s context.
	ForUpdate(wait time.Duration) (setup, suffix, reset string, err error)
	// SessionChildHint follows DELETE on a session child with no table alias.
	// An unknown child panics.
	SessionChildHint(child SessionChild) string
	// Limit ends a query so it returns at most the bound number of rows.
	Limit(placeholder string) string
	// KeysetAfter selects the rows after (v1, v2) in (c1, c2) order, without
	// a row-value comparison (issue #2): c1 >= p1a AND (c1 > p1b OR c2 > p2).
	// p1a and p1b are distinct placeholders, both bound to v1, so no
	// placeholder is reused (go-ora binds positional arguments by
	// occurrence). c1 and c2 must be lower-case SQL identifiers.
	KeysetAfter(c1, c2, p1a, p1b, p2 string) string
	// InsertReturningID runs insert (an INSERT with no RETURNING clause,
	// written in code) and returns the new row's id column. Its error is
	// described (Describe).
	InsertReturningID(ctx context.Context, q Execer, insert string, args ...any) (int64, error)
	// NoTable reports the engine's undefined-table answer. Oracle's
	// (ORA-00942) also answers a table the login holds no grant on.
	NoTable(err error) bool
	// Classify sorts an error from this engine into a Class.
	Classify(err error) Class
	// Catalog is the engine's catalog reader for owner's schema. owner must
	// already match the owner pattern.
	Catalog(owner string) Catalog
}

// Class is the kind of a database error the shared layer acts on.
type Class int

// The error classes. Other is every error the table does not name.
const (
	Other Class = iota
	UniqueViolation
	LockTimeout
	Serialization
	Deadlock
	LostConnection
	Constraint
	SessionLimit
	Privilege
	TxAborted
	// LoginRefused: the database refused the server's own login (a wrong or
	// expired password, a locked account). Only an operator can fix it.
	LoginRefused
)

var classNames = [...]string{"Other", "UniqueViolation", "LockTimeout", "Serialization", "Deadlock",
	"LostConnection", "Constraint", "SessionLimit", "Privilege", "TxAborted", "LoginRefused"}

func (c Class) String() string {
	if c >= 0 && int(c) < len(classNames) {
		return classNames[c]
	}
	return "Class(invalid)"
}

// ClassifyGo classifies the Go-level errors both engines share: a context's
// end is Other (a caller's deadline, not a lost connection, although
// context.DeadlineExceeded satisfies net.Error), and driver.ErrBadConn,
// io.EOF, io.ErrUnexpectedEOF (pgx's form of a dropped socket) and a net.Error
// are LostConnection. ok is false for any other error.
func ClassifyGo(err error) (c Class, ok bool) {
	var ne net.Error
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return Other, true
	case errors.Is(err, driver.ErrBadConn), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.As(err, &ne):
		return LostConnection, true
	}
	return Other, false
}

// AnyText reports whether match accepts the whole text of any error in err's
// tree. It is for the errors a driver reports as text only, with no value or
// type to compare.
func AnyText(err error, match func(string) bool) bool {
	if err == nil {
		return false
	}
	if match(err.Error()) {
		return true
	}
	switch u := err.(type) { //nolint:errorlint // walks the tree itself
	case interface{ Unwrap() error }:
		return AnyText(u.Unwrap(), match)
	case interface{ Unwrap() []error }:
		return slices.ContainsFunc(u.Unwrap(), func(e error) bool { return AnyText(e, match) })
	}
	return false
}

// DescribedError is an error labeled with an operation and a server code or
// an error class, never the driver's text (which can hold a statement, a
// value or an endpoint). The cause stays reachable through Unwrap and must
// never be printed.
type DescribedError struct {
	text string
	err  error
}

func (e *DescribedError) Error() string { return e.text }
func (e *DescribedError) Unwrap() error { return e.err }

// Describe labels err with op and code (a server code such as "SQLSTATE
// 23505" or "ORA-00001"), or, when code is empty, the class name (with the
// fixed text of a context's end). Only an error whose outermost value is
// already a DescribedError is returned as is: a described error wrapped or
// joined under other text gets a fresh description, so no outer text leaks.
// The cause stays reachable through Unwrap.
func Describe(op string, err error, code string, c Class) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*DescribedError); ok { //nolint:errorlint // only the outermost value is trusted
		return err
	}
	text := op + ": "
	switch {
	case code != "":
		text += code
	case errors.Is(err, context.DeadlineExceeded):
		text += c.String() + " (" + context.DeadlineExceeded.Error() + ")"
	case errors.Is(err, context.Canceled):
		text += c.String() + " (" + context.Canceled.Error() + ")"
	default:
		text += c.String()
	}
	return &DescribedError{text: text, err: err}
}

// MustPlaceholder panics unless every p matches pattern, the engine's
// placeholder form.
func MustPlaceholder(pattern *regexp.Regexp, ps ...string) {
	for _, p := range ps {
		if !pattern.MatchString(p) {
			panic("dialect: " + `"` + p + `"` + " is not a placeholder of this engine")
		}
	}
}

var identPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,29}$`)

// MustIdent panics unless every name is a lower-case SQL identifier of at
// most 30 characters: the dialects write table and column names into SQL.
func MustIdent(names ...string) {
	for _, n := range names {
		if !identPattern.MatchString(n) {
			panic("dialect: " + `"` + n + `"` + " is not a lower-case SQL identifier")
		}
	}
}
