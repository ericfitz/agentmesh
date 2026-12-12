// Command adbsetup is the test ADB's account phase, run only by
// scripts/provision-test-adb.sh through scripts/with-keys.sh:
//
//	adbsetup --keys-dir DIR --local-dir DIR
//
// It reads ADMIN's password from AGENTMESH_TEST_ADB_ADMIN_PW and the test
// account's from AGENTMESH_TEST_ADB_PW, logs in as ADMIN once (the mTLS
// wallet, through go-ora), creates the account am_test_admin when it is
// absent (create-once: an account that exists never gets a new password),
// issues its grants, and runs the acceptance step as the account. Its exit
// status is the script's input: 0 ok, 3 the connection failed before any
// login was answered, 4 any other failure, 5 the account's login was refused,
// 6 ADMIN's login was refused as a wrong password, 7 ADMIN is locked or its
// password has expired or expires soon. It takes no other argument.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func main() {
	admin := secret.New(os.Getenv("AGENTMESH_TEST_ADB_ADMIN_PW"))
	acct := secret.New(os.Getenv("AGENTMESH_TEST_ADB_PW"))
	cfg := Config{
		AdminPW: admin, AccountPW: acct,
		AdminConnector: storetest.OraConnectorFactory("ADMIN", admin),
		AccountDial:    storetest.ConnectorDialer(storetest.OraConnectorFactory(accountName, acct)),
		OpenPool: func(ctx context.Context, c store.Config) (Pool, error) {
			return store.Open(ctx, c)
		},
		Out: os.Stdout, Err: os.Stderr,
	}
	os.Exit(runMain(os.Args[1:], cfg))
}

// runMain parses the arguments (--keys-dir DIR and --local-dir DIR, both
// required; anything else is refused by name) and runs the phase.
func runMain(args []string, cfg Config) int {
	for len(args) > 0 {
		var dst *string
		switch args[0] {
		case "--keys-dir":
			dst = &cfg.KeysDir
		case "--local-dir":
			dst = &cfg.LocalDir
		default:
			return usage(cfg, "unknown argument '"+args[0]+"'")
		}
		if len(args) < 2 || args[1] == "" {
			return usage(cfg, args[0]+" needs a directory")
		}
		*dst = args[1]
		args = args[2:]
	}
	if cfg.KeysDir == "" || cfg.LocalDir == "" {
		return usage(cfg, "--keys-dir and --local-dir are required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return Run(ctx, cfg)
}

func usage(cfg Config, msg string) int {
	_, _ = cfg.Err.Write([]byte("adbsetup: " + msg + " (accepted: --keys-dir DIR --local-dir DIR)\n"))
	return exitFail
}
