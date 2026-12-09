package storetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sijms/go-ora/v2/network"
)

func TestLostSession(t *testing.T) {
	pgE := func(code, sev string) error { return fmt.Errorf("x: %w", &pgconn.PgError{Code: code, Severity: sev}) }
	oraE := func(code int) error { return fmt.Errorf("x: %w", network.NewOracleError(code)) }
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"pg unique", pgE("23505", "ERROR"), false},
		{"pg lock timeout", pgE("55P03", "ERROR"), false},
		{"pg 08006", pgE("08006", "FATAL"), true},
		{"pg 57P01", pgE("57P01", "FATAL"), true},
		{"pg 57P02 FATAL", pgE("57P02", "FATAL"), true},
		{"pg 57P03 FATAL", pgE("57P03", "FATAL"), true},
		{"pg 57P02 ERROR", pgE("57P02", "ERROR"), true},
		{"pg PANIC", pgE("XX000", "PANIC"), true},
		{"pg FATAL bad password", pgE("28P01", "FATAL"), true},
		{"pg localized FATAL", fmt.Errorf("x: %w", &pgconn.PgError{Code: "XX000", Severity: "FATALE", SeverityUnlocalized: "FATAL"}), true},
		{"ora unique", oraE(1), false},
		{"ora 00028", oraE(28), true},
		{"ora 03113", oraE(3113), true},
		{"ora 01012", oraE(1012), true},
		{"ora 03114", oraE(3114), true},
		{"ora 12537", oraE(12537), true},
		{"ora 01089", oraE(1089), true},
		{"ora 01001 (go-ora marks it bad)", oraE(1001), true},
		{"ora 01092", oraE(1092), true},
		{"ora 02396", oraE(2396), true},
		{"ora 03135", oraE(3135), true},
		{"ora 12570", oraE(12570), true},
		{"sql.ErrConnDone", fmt.Errorf("x: %w", sql.ErrConnDone), true},
		{"driver.ErrBadConn", driver.ErrBadConn, true},
		{"context end", context.Canceled, true},
		{"unknown Go error", errors.New("x"), true},
	} {
		if got := lostSession(c.err); got != c.want {
			t.Errorf("%s: lostSession = %v, want %v", c.name, got, c.want)
		}
	}
}
