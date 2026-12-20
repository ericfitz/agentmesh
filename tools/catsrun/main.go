// Command catsrun makes the throwaway Postgres run that make cats serves from:
// a run of the store harness (an owner with its schema, a runtime role and a
// runtime login, all named amtest_<run id>_*), the two server configuration
// files for it, and their password files:
//
//	AGENTMESH_TEST_PG_PW=... go run ./tools/catsrun create --dir DIR --listen ADDR --bootstrap-file FILE
//
// create logs in as the test admin (the key reaches it only through
// scripts/with-keys.sh), checks its identity, writes DIR/run-id first, then
// creates the run and writes DIR/owner.pw and DIR/runtime.pw (mode 600, one
// line each), DIR/apply.yaml (for admin schema apply, as the owner) and
// DIR/serve.yaml (for serve, as the runtime login, with the bootstrap file and
// higher rates, up to 100 live sessions per identity, a one-hour lease,
// a 5-second watch limit and a one-day token). The run is dropped with scripts/db-reset.sh
// (make db-reset RUN=<run id>); a create that fails partway checks the admin's
// identity again and drops what it made (the way storetest does), then returns
// both errors if the drop failed too. It prints "run <run id>" on success.
//
// State: a second run makes a new run id; DIR must not hold a run-id file
// already. Overlapping runs make separate runs. A failed run leaves DIR/run-id,
// so the caller can drop whatever the run made.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

const (
	exitOK    = 0
	exitFail  = 1
	exitUsage = 2

	// runTimeout bounds one run of the tool.
	runTimeout = 2 * time.Minute
)

// serveSettings are serve.yaml's fixed settings: limits that a fuzzer does not
// hit (CATS sends up to its own maxRequestsPerMinute), a watch that ends before
// CATS's read timeout, and a token that outlives the run.
var serveSettings = []string{
	"log_level: warn",
	"rate_requests_per_minute: 1000000",
	"rate_write_bytes_per_minute: 1000000000",
	"rate_auth_per_minute: 1000000",
	// CATS reuses one caller for valid opens and leaves the sessions live.
	// Keep later request-shape checks from testing delivery-47 instead.
	"max_sessions_per_identity: 100",
	// Later receive probes reuse a session opened minutes earlier.
	"session_lease_seconds: 3600",
	"watch_max_seconds: 5",
	"agent_token_lifetime_minutes: 1440",
	"db_max_open_conns: 10",
	"db_max_idle_conns: 2",
}

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

type options struct {
	dir, listen, bootstrap string
}

func parse(args []string) (options, error) {
	var o options
	if len(args) == 0 || args[0] != "create" {
		return o, errors.New("usage: catsrun create --dir DIR --listen ADDR --bootstrap-file FILE")
	}
	args = args[1:]
	for len(args) > 0 {
		if len(args) < 2 {
			return o, fmt.Errorf("%s needs a value", args[0])
		}
		var dst *string
		switch args[0] {
		case "--dir":
			dst = &o.dir
		case "--listen":
			dst = &o.listen
		case "--bootstrap-file":
			dst = &o.bootstrap
		default:
			return o, fmt.Errorf("unknown argument %q", args[0])
		}
		if *dst != "" {
			return o, fmt.Errorf("%s given twice", args[0])
		}
		*dst = args[1]
		args = args[2:]
	}
	for _, p := range []struct{ name, v string }{{"--dir", o.dir}, {"--bootstrap-file", o.bootstrap}} {
		if !filepath.IsAbs(p.v) || strings.ContainsAny(p.v, "'\"\n\r\\") {
			return o, fmt.Errorf("%s must be an absolute path without quotes, backslashes or line breaks", p.name)
		}
	}
	host, port, err := net.SplitHostPort(o.listen)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		return o, errors.New("--listen must be a loopback IP literal and a port")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return o, errors.New("--listen port must be from 1 to 65535")
	}
	return o, nil
}

func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	o, err := parse(args)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "catsrun:", err)
		return exitUsage
	}
	if err := create(o, getenv, stdout); err != nil {
		_, _ = fmt.Fprintln(stderr, "catsrun:", err)
		return exitFail
	}
	return exitOK
}

// target is the postgres key of .local/test-db.json: the members the server's
// connection string needs. The admin's own reading of the file is the
// harness's; this reads the same file for the same three members.
type target struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Database string `json:"database"`
}

var identName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

func readTarget(localDir string) (target, error) {
	b, err := os.ReadFile(filepath.Join(localDir, "test-db.json")) //nolint:gosec // the harness's own file
	if err != nil {
		return target{}, errors.New("cannot read .local/test-db.json (run scripts/dev-db.sh up)")
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(b, &all); err != nil || all["postgres"] == nil {
		return target{}, errors.New(".local/test-db.json has no postgres key (run scripts/dev-db.sh up)")
	}
	var t target
	if err := json.Unmarshal(all["postgres"], &t); err != nil {
		return target{}, errors.New(".local/test-db.json: the postgres key is not an object")
	}
	if ip := net.ParseIP(t.Host); ip == nil || !ip.IsLoopback() || t.Port < 1 || t.Port > 65535 || !identName.MatchString(t.Database) {
		return target{}, errors.New(".local/test-db.json: postgres.host, port or database is missing or not valid")
	}
	return t, nil
}

func create(o options, getenv func(string) string, stdout io.Writer) error {
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	local, err := storetest.FindLocalDir(wd)
	if err != nil {
		return err
	}
	tg, err := readTarget(local)
	if err != nil {
		return err
	}
	if err := checkDir(o.dir); err != nil {
		return err
	}

	admin, closeAdmin, err := storetest.OpenAdmin(getenv, wd, dialect.Postgres)
	if err != nil {
		return err
	}
	defer func() { _ = closeAdmin() }()
	return createRun(o, admin, tg, stdout)
}

// checkDir refuses a DIR that is no directory or already holds a run.
func checkDir(dir string) error {
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if _, err := os.Lstat(filepath.Join(dir, "run-id")); err == nil {
		return fmt.Errorf("%s already holds a run", dir)
	}
	return nil
}

// dropPartial checks the admin's identity again, on a fresh context (the one
// that failed may be spent), and drops exactly names: storetest's dropOnly.
func dropPartial(admin storetest.Admin, names storetest.RunNames) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := admin.CheckIdentity(ctx); err != nil {
		return err
	}
	return admin.DropRun(ctx, names)
}

// createRun makes the run with admin and writes DIR's files.
func createRun(o options, admin storetest.Admin, tg target, stdout io.Writer) error {
	if err := checkDir(o.dir); err != nil {
		return err
	}
	runIDFile := filepath.Join(o.dir, "run-id")
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()
	if err := admin.CheckIdentity(ctx); err != nil {
		return err
	}
	names, err := storetest.NewRunNames(storetest.NewRunID(time.Now()), 0)
	if err != nil {
		return err
	}
	// The id is on disk before the run exists, so a caller that is interrupted
	// between the two can still drop it.
	if err := writeFile(runIDFile, names.RunID+"\n"); err != nil {
		return err
	}
	if err := admin.CreateRun(ctx, names); err != nil {
		if partial, ok := errors.AsType[*storetest.CreateRunError](err); ok {
			err = errors.Join(err, dropPartial(admin, partial.Created))
		}
		return err
	}
	connect := fmt.Sprintf("host='%s' port=%d dbname='%s' sslmode=disable", tg.Host, tg.Port, tg.Database)
	files := []struct{ name, text string }{
		{"owner.pw", names.Owner.Password.Reveal() + "\n"},
		{"runtime.pw", names.Runtime.Password.Reveal() + "\n"},
		{"apply.yaml", renderConfig(o, connect, names.Owner.Name, filepath.Join(o.dir, "owner.pw"), names.Owner.Name, names.Role, false)},
		{"serve.yaml", renderConfig(o, connect, names.Runtime.Name, filepath.Join(o.dir, "runtime.pw"), names.Owner.Name, names.Role, true)},
	}
	for _, f := range files {
		if err := writeFile(filepath.Join(o.dir, f.name), f.text); err != nil {
			return err
		}
	}
	_, _ = fmt.Fprintf(stdout, "run %s\n", names.RunID)
	return nil
}

// renderConfig renders one server configuration: the apply file (as the owner, with
// the runtime role) or the serve file (as the runtime login, with the listener,
// the bootstrap file and the fuzzer's limits). Each key appears once.
func renderConfig(o options, connect, user, pwFile, owner, role string, serve bool) string {
	var lines []string
	if serve {
		lines = append(lines, "listen: "+quote(o.listen), "bootstrap_file: "+quote(o.bootstrap))
	}
	lines = append(lines,
		"db_engine: postgres",
		"db_connect: "+quote(connect),
		"db_user: "+quote(user),
		"db_password_file: "+quote(pwFile),
		"db_owner: "+quote(owner),
		"db_allow_plaintext: true",
	)
	if serve {
		lines = append(lines, serveSettings...)
	} else {
		lines = append(lines, "db_runtime_role: "+quote(role), "log_level: warn")
	}
	return strings.Join(lines, "\n") + "\n"
}

// quote is a YAML single-quoted scalar.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// writeFile creates the file with mode 600; it never replaces one.
func writeFile(path, text string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // the caller's own directory
	if err != nil {
		return fmt.Errorf("cannot create %s: %w", filepath.Base(path), err)
	}
	if _, err := io.WriteString(f, text); err != nil {
		_ = f.Close()
		return fmt.Errorf("cannot write %s: %w", filepath.Base(path), err)
	}
	return f.Close()
}
