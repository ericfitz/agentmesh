package storetest

import (
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sijms/go-ora/v2/network"

	"github.com/ericfitz/agentmesh/internal/secret"
)

// DescribeError is for the test harness and admin tooling only; production
// code describes errors with store.Describe, which keeps no driver text.
//
// DescribeError returns err labeled with op. A server error is described by
// its code alone (SQLSTATE or ORA-), never its message, which can echo a
// statement or a connect string; any other error keeps its text with every
// value in redact removed (secret.Redact). The original error stays reachable
// through errors.Unwrap for classification and must never be printed.
func DescribeError(op string, err error, redact ...string) error {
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
	return &describedError{text: op + ": " + secret.Redact(err, redact...).Error(), err: err}
}

type describedError struct {
	text string
	err  error
}

func (e *describedError) Error() string { return e.text }
func (e *describedError) Unwrap() error { return e.err }
