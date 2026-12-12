// Command pglogin-helper is a helper of scripts/tests/dev-db.test.sh: it tries
// one TCP login from the host to a loopback Postgres port and prints "ok" or
// the server's SQLSTATE, never the password or the server's message.
//
//	go run ./scripts/tests/pglogin-helper PORT USER [PASSWORD_VARIABLE]
//
// The password is read from the named environment variable; with none, the
// login is tried with no password.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func main() {
	out, code := run(os.Args[1:], os.Getenv)
	fmt.Println(out)
	os.Exit(code)
}

func run(args []string, getenv func(string) string) (string, int) {
	if len(args) < 2 || len(args) > 3 {
		return "usage: pglogin-helper PORT USER [PASSWORD_VARIABLE]", 2
	}
	port, err := strconv.Atoi(args[0])
	if err != nil || port < 1 || port > 65535 {
		return "bad port", 2
	}
	cfg, err := pgx.ParseConfig("host=127.0.0.1 port=" + strconv.Itoa(port) + " dbname=agentmesh_test sslmode=disable")
	if err != nil {
		return "bad config", 2
	}
	cfg.User = args[1]
	cfg.Password = ""
	if len(args) == 3 {
		cfg.Password = getenv(args[2])
		if cfg.Password == "" {
			return "the password variable is empty", 2
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) {
			return "SQLSTATE " + pe.Code, 1
		}
		return "error (no server code)", 1
	}
	_ = conn.Close(ctx)
	return "ok", 0
}
