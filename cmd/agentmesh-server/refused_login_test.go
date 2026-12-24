package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// TestOpenStore_RefusedLogin: a refused database login is reported as one, not
// as an unreachable store, and logged at error level with its code (#246).
func TestOpenStore_RefusedLogin(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			b := pgproto3.NewBackend(c, c)
			if _, err := b.ReceiveStartupMessage(); err == nil {
				b.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: "28P01", Message: "SENTINEL-user refused"})
				_ = b.Flush()
			}
			_ = c.Close()
		}
	}()
	logs := &bytes.Buffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	hermeticPG(t)
	cfg := config.Config{
		DBEngine: dialect.Postgres, DBConnect: "postgres://" + ln.Addr().String() + "/d?sslmode=disable",
		DBUser: "u", DBPassword: secret.New("SENTINEL-pw"), DBOwner: "o", DBMaxOpenConns: 1, DBMaxIdleConns: 1,
	}
	var stderr strings.Builder
	db, code := openStore(context.Background(), cfg, "serve", io.Writer(&stderr))
	if db != nil || code != exitFailure {
		t.Fatalf("openStore = %v, %d", db, code)
	}
	if got := stderr.String(); !strings.Contains(got, "store refused the database login") || !strings.Contains(got, "SQLSTATE 28P01") || strings.Contains(got, "unreachable") {
		t.Errorf("stderr: %q", got)
	}
	if got := logs.String(); !strings.Contains(got, `"level":"ERROR"`) || !strings.Contains(got, `"class":"LoginRefused"`) || !strings.Contains(got, "SQLSTATE 28P01") {
		t.Errorf("log: %q", got)
	}
	if strings.Contains(stderr.String()+logs.String(), "SENTINEL") {
		t.Errorf("leak: %q %q", stderr.String(), logs.String())
	}
}
