package pg

import (
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// Describe labels err with op and its SQLSTATE, or its class when it is not
// a server error (dialect.Describe).
func Describe(op string, err error) error {
	code := ""
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		code = "SQLSTATE " + pe.Code
	}
	return dialect.Describe(op, err, code, Classify(err))
}

// Classify sorts a Postgres error by its SQLSTATE. Go-level errors are
// dialect.ClassifyGo's.
func Classify(err error) dialect.Class {
	if err == nil {
		return dialect.Other
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return codeClass(pe.Code)
	}
	c, _ := dialect.ClassifyGo(err)
	return c
}

func codeClass(code string) dialect.Class {
	switch code {
	case "23505":
		return dialect.UniqueViolation
	case "55P03":
		return dialect.LockTimeout
	case "40001":
		return dialect.Serialization
	case "40P01":
		return dialect.Deadlock
	case "57P01":
		return dialect.LostConnection
	case "23502", "23503", "23514", "22001", "23001", "22003", "23P01":
		return dialect.Constraint
	case "53300":
		return dialect.SessionLimit
	case "42501":
		return dialect.Privilege
	case "25P02":
		return dialect.TxAborted
	}
	if strings.HasPrefix(code, "08") {
		return dialect.LostConnection
	}
	return dialect.Other
}
