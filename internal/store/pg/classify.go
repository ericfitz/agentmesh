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
// dialect.ClassifyGo's; pgx's ErrConnClosed and its text for a server that
// refuses TLS are LostConnection.
func Classify(err error) dialect.Class {
	if err == nil {
		return dialect.Other
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return codeClass(pe.Code)
	}
	c, ok := dialect.ClassifyGo(err)
	if !ok && (errors.Is(err, pgconn.ErrConnClosed) || dialect.AnyText(err, refusedTLS)) {
		return dialect.LostConnection
	}
	return c
}

// refusedTLS matches pgx's error, which has no value or type of its own.
func refusedTLS(text string) bool { return text == "server refused TLS connection" }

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
	// The server is stopping, crashing or starting, or it ended the session on
	// a timeout.
	case "57P01", "57P02", "57P03", "57P05", "25P03", "25P04":
		return dialect.LostConnection
	case "23502", "23503", "23514", "22001", "23001", "22003", "23P01":
		return dialect.Constraint
	case "53300":
		return dialect.SessionLimit
	// invalid_authorization_specification and invalid_password (an expired
	// password included).
	case "28000", "28P01":
		return dialect.LoginRefused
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
