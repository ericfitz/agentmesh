package pg

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

type row struct {
	name string
	err  error
	want dialect.Class
}

func pgErr(code string) error {
	return fmt.Errorf("op: %w", &pgconn.PgError{Code: code, Severity: "ERROR"})
}

func check(t *testing.T, rows []row) {
	t.Helper()
	for _, r := range rows {
		if got := Classify(r.err); got != r.want {
			t.Errorf("%s: Classify = %v, want %v", r.name, got, r.want)
		}
		if got := (Dialect{}).Classify(r.err); got != r.want {
			t.Errorf("%s: Dialect.Classify = %v, want %v", r.name, got, r.want)
		}
	}
}

func TestClassify_Codes(t *testing.T) {
	check(t, []row{
		{"23505", pgErr("23505"), dialect.UniqueViolation},
		{"55P03", pgErr("55P03"), dialect.LockTimeout},
		{"40001", pgErr("40001"), dialect.Serialization},
		{"40P01", pgErr("40P01"), dialect.Deadlock},
		{"08000", pgErr("08000"), dialect.LostConnection},
		{"08003", pgErr("08003"), dialect.LostConnection},
		{"08006", pgErr("08006"), dialect.LostConnection},
		{"57P01", pgErr("57P01"), dialect.LostConnection},
		{"57P02 crash shutdown", pgErr("57P02"), dialect.LostConnection},
		{"57P03 starting up", pgErr("57P03"), dialect.LostConnection},
		{"57P05 idle session timeout", pgErr("57P05"), dialect.LostConnection},
		{"25P03 idle in transaction timeout", pgErr("25P03"), dialect.LostConnection},
		{"25P04 transaction timeout", pgErr("25P04"), dialect.LostConnection},
		{"pgx ErrConnClosed", fmt.Errorf("op: %w", pgconn.ErrConnClosed), dialect.LostConnection},
		{"23502", pgErr("23502"), dialect.Constraint},
		{"23503", pgErr("23503"), dialect.Constraint},
		{"23514", pgErr("23514"), dialect.Constraint},
		{"22001", pgErr("22001"), dialect.Constraint},
		{"23001 restrict violation", pgErr("23001"), dialect.Constraint},
		{"22003 numeric overflow", pgErr("22003"), dialect.Constraint},
		{"23P01 exclusion violation", pgErr("23P01"), dialect.Constraint},
		{"42501", pgErr("42501"), dialect.Privilege},
		{"25P02", pgErr("25P02"), dialect.TxAborted},
		{"unlisted code", pgErr("42P01"), dialect.Other},
		{"28P01 bad password", fmt.Errorf("op: %w", &pgconn.PgError{Code: "28P01", Severity: "FATAL"}), dialect.LoginRefused},
		{"28000 role may not log in", pgErr("28000"), dialect.LoginRefused},
		{"driver.ErrBadConn", fmt.Errorf("op: %w", driver.ErrBadConn), dialect.LostConnection},
		{"io.EOF", fmt.Errorf("op: %w", io.EOF), dialect.LostConnection},
		{"io.ErrUnexpectedEOF", fmt.Errorf("op: %w", io.ErrUnexpectedEOF), dialect.LostConnection},
		{"net.Error", fmt.Errorf("op: %w", &net.OpError{Op: "read", Err: errors.New("reset")}), dialect.LostConnection},
		{"context deadline", fmt.Errorf("op: %w", context.DeadlineExceeded), dialect.Other},
		{"context canceled", fmt.Errorf("op: %w", context.Canceled), dialect.Other},
		{"plain error", errors.New("x"), dialect.Other},
		{"nil", nil, dialect.Other},
	})
	t.Run("session_limit", func(t *testing.T) {
		check(t, []row{{"53300", pgErr("53300"), dialect.SessionLimit}})
	})
}

// TestClassify_RefusedTLS: the error comes from pgx itself, so a driver
// upgrade that rewords it fails here instead of answering 500 (#246).
func TestClassify_RefusedTLS(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = io.ReadFull(c, make([]byte, 8)) // the SSLRequest
		_, _ = c.Write([]byte("N"))
	}()
	conn, err := pgconn.Connect(t.Context(), "postgres://u@"+ln.Addr().String()+"/d?sslmode=require")
	if err == nil {
		_ = conn.Close(t.Context())
		t.Fatal("connected to a server that refused TLS")
	}
	check(t, []row{
		{"server refused TLS", fmt.Errorf("op: %w", err), dialect.LostConnection},
		{"joined", errors.Join(errors.New("x"), err), dialect.LostConnection},
	})
}
