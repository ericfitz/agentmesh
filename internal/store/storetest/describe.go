package storetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sijms/go-ora/v2/network"
)

// DescribeError is for the test harness and admin tooling only; production
// code describes errors with store.Describe, which keeps no driver text.
//
// DescribeError returns err labeled with op. A server error is described by
// its code alone (SQLSTATE or ORA-), never its message, which can echo a
// statement or a connect string; any other error by its class alone
// (errorClass), never its text, which can name a host or an address. The
// original error stays reachable through errors.Unwrap for classification
// and must never be printed.
func DescribeError(op string, err error) error {
	if err == nil {
		return nil
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return &describedError{text: op + ": SQLSTATE " + pe.Code, err: err}
	}
	var oe *network.OracleError
	if errors.As(err, &oe) {
		return &describedError{text: fmt.Sprintf("%s: ORA-%05d", op, oe.ErrCode), err: err}
	}
	return &describedError{text: op + ": " + errorClass(err), err: err}
}

// errorClass names an error that is no database answer by its class alone:
// its text may name a host, an address or a path. An error this package
// already described keeps its (code-only) text.
func errorClass(err error) string {
	var de *describedError
	var ne net.Error
	switch {
	case errors.As(err, &de):
		return de.text
	case errors.Is(err, ErrNotChecked):
		return ErrNotChecked.Error() // the sentinel's own fixed text, never the chain's
	case errors.Is(err, errPinRefused):
		return errPinRefused.Error()
	case errors.Is(err, network.ErrConnReset):
		// go-ora's break after a cancel: the session stays usable.
		return "interrupted (break after a cancel)"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection lost"
	case errors.Is(err, sql.ErrNoRows):
		return "no row"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	case errors.Is(err, driver.ErrBadConn):
		return "bad connection"
	case errors.As(err, &ne):
		return "network error"
	}
	return fmt.Sprintf("no database code (%T)", err)
}

type describedError struct {
	text string
	err  error
}

func (e *describedError) Error() string { return e.text }
func (e *describedError) Unwrap() error { return e.err }
