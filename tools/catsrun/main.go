// Command catsrun prepares the throwaway Postgres run and per-run CATS inputs
// that make cats serves from:
//
//	AGENTMESH_TEST_PG_PW=... go run ./tools/catsrun create --dir DIR --listen ADDR --bootstrap-file FILE
//	go run ./tools/catsrun cats-spec --in OPENAPI --out FILE
//	go run ./tools/catsrun jwt-client --client NAME --aud URL --jwk-out FILE --refdata-out FILE
//	go run ./tools/catsrun task-proxy --upstream URL --list ID --claim-id ID --release-id ID --token-file FILE --port-file FILE
//
// create makes a run of the store harness (an owner with its schema, a runtime
// role and a runtime login, all named amtest_<run id>_*), the two server
// configuration files for it, and their password files.
//
// cats-spec writes a derived OpenAPI spec for CATS with the RequestId header
// $ref inlined so CATS 16's header fuzzers (EmptyStringsInHeaders,
// OnlySpacesInHeaders, RemoveHeaders) exercise X-Request-Id under OpenAPI 3.1.
//
// jwt-client generates an ephemeral Ed25519 keypair in memory (never written
// to disk or logged), writes its public JWK bootstrap entry to --jwk-out, and
// writes a CATS --refData file carrying a freshly signed RFC 7523 client
// assertion to --refdata-out.
//
// task-proxy fronts the loopback test server during CATS' claimTask and
// releaseTask fuzzing, rewriting authorized POSTs for the configured task IDs
// to freshly created pending (or claimed) tasks so repeated valid requests
// never hit 409 not_pending / not_in_progress.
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
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/oauth"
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
	// info: scripts/cats-gate.sh waits for the "serving" line.
	"log_level: info",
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

func parseFlags(args []string, dst map[string]*string) error {
	seen := make(map[string]bool, len(dst))
	for len(args) > 0 {
		if len(args) < 2 {
			return fmt.Errorf("%q needs a value", args[0])
		}
		target, ok := dst[args[0]]
		if !ok {
			return fmt.Errorf("unknown argument %q", args[0])
		}
		if seen[args[0]] {
			return fmt.Errorf("%q given twice", args[0])
		}
		seen[args[0]] = true
		*target = args[1]
		args = args[2:]
	}
	return nil
}

func checkLoopback(flagName, hostPort string) error {
	host, port, err := net.SplitHostPort(hostPort)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%s must use a loopback IP literal and a port", flagName)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("%s port must be from 1 to 65535", flagName)
	}
	return nil
}

func parse(args []string) (options, error) {
	var o options
	if len(args) == 0 || args[0] != "create" {
		return o, errors.New("usage: catsrun create --dir DIR --listen ADDR --bootstrap-file FILE")
	}
	if err := parseFlags(args[1:], map[string]*string{
		"--dir":            &o.dir,
		"--listen":         &o.listen,
		"--bootstrap-file": &o.bootstrap,
	}); err != nil {
		return o, err
	}
	for _, p := range []struct{ name, v string }{{"--dir", o.dir}, {"--bootstrap-file", o.bootstrap}} {
		if err := checkAbsPath(p.name, p.v); err != nil {
			return o, err
		}
	}
	if err := checkLoopback("--listen", o.listen); err != nil {
		return o, err
	}
	return o, nil
}

func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "catsrun: usage: catsrun (create|cats-spec|jwt-client|task-proxy) ...")
		return exitUsage
	}
	switch args[0] {
	case "create":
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
	case "cats-spec":
		return runCatsSpec(args[1:], stderr)
	case "jwt-client":
		return runJWTClient(args[1:], stderr)
	case "task-proxy":
		return runTaskProxy(args[1:], stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "catsrun: unknown subcommand %q (want create, cats-spec, jwt-client or task-proxy)\n", args[0])
		return exitUsage
	}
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

// writeFileAtomic publishes text to path atomically with mode 600; it never
// replaces an existing file.
func writeFileAtomic(path, text string) error {
	tmp := path + ".tmp"
	if err := writeFile(tmp, text); err != nil {
		return err
	}
	if err := os.Link(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("cannot publish %s: %w", filepath.Base(path), err)
	}
	_ = os.Remove(tmp)
	return nil
}

func parseLoopbackURL(flagName, raw, wantPath string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Opaque != "" ||
		u.Path != wantPath || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, fmt.Errorf("%s must be a loopback http://<ip>:<port>%s URL", flagName, wantPath)
	}
	if err := checkLoopback(flagName, u.Host); err != nil {
		return nil, err
	}
	return u, nil
}

var tokenRe = regexp.MustCompile(`^[A-Za-z0-9._~+-]+$`)

func readTokenFile(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // absolute mode-0600 file checked below
	if err != nil {
		return "", fmt.Errorf("open --token-file: %w", err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o077 != 0 {
		return "", errors.New("--token-file must be a regular file not accessible to group or others")
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && int(sys.Uid) != os.Geteuid() {
		return "", errors.New("--token-file must be owned by the current user")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return "", fmt.Errorf("read --token-file: %w", err)
	}
	if len(raw) > 4096 {
		return "", errors.New("--token-file exceeds 4096 bytes")
	}
	tok := strings.TrimRight(string(raw), "\r\n")
	if !tokenRe.MatchString(tok) {
		return "", errors.New("--token-file does not hold a valid bearer token")
	}
	return tok, nil
}

func checkAbsPath(flagName, v string) error {
	if !filepath.IsAbs(v) || strings.ContainsAny(v, "'\"\n\r\\") {
		return fmt.Errorf("%s must be an absolute path without quotes, backslashes or line breaks", flagName)
	}
	return nil
}

func runCatsSpec(args []string, stderr io.Writer) int {
	var inPath, outPath string
	if err := parseFlags(args, map[string]*string{"--in": &inPath, "--out": &outPath}); err != nil {
		_, _ = fmt.Fprintln(stderr, "catsrun:", err)
		return exitUsage
	}
	for _, p := range []struct{ flag, val string }{{"--in", inPath}, {"--out", outPath}} {
		if err := checkAbsPath(p.flag, p.val); err != nil {
			_, _ = fmt.Fprintln(stderr, "catsrun:", err)
			return exitUsage
		}
	}
	if err := writeCatsSpec(inPath, outPath); err != nil {
		_, _ = fmt.Fprintln(stderr, "catsrun:", err)
		return exitFail
	}
	return exitOK
}

// member is the value of key in the mapping n, or nil when n is no mapping or
// has no such key.
func member(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// writeCatsSpec writes a copy of inPath to outPath with every operation's
// $ref to #/components/parameters/RequestId inlined. CATS 16.0.1 does not
// dereference $ref header parameters under OpenAPI 3.1.0. Only RequestId
// (X-Request-Id) is inlined: IdempotencyKey and AgentmeshSession carry static
// examples that cause 409/404 collisions across requests and require 400
// validation on empty/space values where CATS expects 2xx for optional headers.
func writeCatsSpec(inPath, outPath string) error {
	raw, err := os.ReadFile(inPath) //nolint:gosec // operator-named contract file
	if err != nil {
		return fmt.Errorf("read %s: %w", filepath.Base(inPath), err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("parse %s: %w", filepath.Base(inPath), err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return errors.New("unexpected OpenAPI document shape")
	}
	root := doc.Content[0]
	pathsNode := member(root, "paths")
	reqID := member(member(member(root, "components"), "parameters"), "RequestId")
	if reqID == nil || pathsNode == nil || pathsNode.Kind != yaml.MappingNode {
		return errors.New("OpenAPI spec lacks paths or components.parameters.RequestId")
	}
	const ref = "#/components/parameters/RequestId"
	replaced := 0
	for i := 0; i+1 < len(pathsNode.Content); i += 2 {
		item := pathsNode.Content[i+1]
		if item.Kind != yaml.MappingNode {
			continue
		}
		for j := 0; j+1 < len(item.Content); j += 2 {
			seq := member(item.Content[j+1], "parameters")
			if seq == nil || seq.Kind != yaml.SequenceNode {
				continue
			}
			for idx, entry := range seq.Content {
				if r := member(entry, "$ref"); r != nil && r.Value == ref {
					seq.Content[idx] = reqID
					replaced++
				}
			}
		}
	}
	if replaced == 0 {
		return errors.New("no RequestId parameter $ref found in OpenAPI paths")
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return fmt.Errorf("marshal derived OpenAPI spec: %w", err)
	}
	return writeFile(outPath, string(out))
}

func runJWTClient(args []string, stderr io.Writer) int {
	var clientID, aud, jwkOut, refDataOut string
	if err := parseFlags(args, map[string]*string{
		"--client":      &clientID,
		"--aud":         &aud,
		"--jwk-out":     &jwkOut,
		"--refdata-out": &refDataOut,
	}); err != nil {
		_, _ = fmt.Fprintln(stderr, "catsrun:", err)
		return exitUsage
	}
	if !name.Valid(clientID) {
		_, _ = fmt.Fprintln(stderr, "catsrun: --client must be a valid non-reserved identity name")
		return exitUsage
	}
	if _, err := parseLoopbackURL("--aud", aud, "/oauth/token"); err != nil {
		_, _ = fmt.Fprintln(stderr, "catsrun:", err)
		return exitUsage
	}
	for _, p := range []struct{ flag, val string }{{"--jwk-out", jwkOut}, {"--refdata-out", refDataOut}} {
		if err := checkAbsPath(p.flag, p.val); err != nil {
			_, _ = fmt.Fprintln(stderr, "catsrun:", err)
			return exitUsage
		}
	}
	if err := writeJWTClient(clientID, aud, jwkOut, refDataOut); err != nil {
		_, _ = fmt.Fprintln(stderr, "catsrun:", err)
		return exitFail
	}
	return exitOK
}

// writeJWTClient generates an ephemeral Ed25519 keypair in memory, writes its
// public JWK identity fragment for bootstrap.yaml, and writes a CATS --refData
// YAML carrying a freshly signed RFC 7523 EdDSA client assertion. The private
// key never leaves memory.
func writeJWTClient(clientID, aud, jwkOut, refDataOut string) error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("generate Ed25519 key: %w", err)
	}
	const kid = "cats-jwt-1"
	x := base64.RawURLEncoding.EncodeToString(pub)
	jwkYAML := strings.Join([]string{
		"  - name: " + quote(clientID),
		"    kind: agent",
		"    jwks:",
		"      keys:",
		"        - kty: OKP",
		"          crv: Ed25519",
		"          alg: EdDSA",
		"          kid: " + kid,
		"          x: " + x,
		"",
	}, "\n")
	if err := writeFile(jwkOut, jwkYAML); err != nil {
		return err
	}

	var jtiBytes [16]byte
	if _, err := rand.Read(jtiBytes[:]); err != nil {
		return fmt.Errorf("generate jti: %w", err)
	}
	now := time.Now().UTC().Unix()
	hdrJSON, err := json.Marshal(map[string]any{"alg": "EdDSA", "kid": kid, "typ": "JWT"})
	if err != nil {
		return err
	}
	payJSON, err := json.Marshal(map[string]any{
		"iss": clientID,
		"sub": clientID,
		"aud": aud,
		"iat": now,
		"exp": now + 300,
		"jti": hex.EncodeToString(jtiBytes[:]),
	})
	if err != nil {
		return err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(payJSON)
	sig := ed25519.Sign(priv, []byte(signingInput))
	assertion := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)

	refData := strings.Join([]string{
		`"POST /oauth/token":`,
		"  grant_type: client_credentials",
		"  client_id: " + quote(clientID),
		"  client_assertion_type: " + oauth.AssertionTypeJWTBearer,
		"  client_assertion: " + assertion,
		"  subject_token: cats_remove_field",
		"  subject_token_type: cats_remove_field",
		"",
	}, "\n")
	return writeFile(refDataOut, refData)
}

func runTaskProxy(args []string, stderr io.Writer) int {
	var upstream, listStr, claimStr, releaseStr, tokenFile, portFile string
	if err := parseFlags(args, map[string]*string{
		"--upstream":   &upstream,
		"--list":       &listStr,
		"--claim-id":   &claimStr,
		"--release-id": &releaseStr,
		"--token-file": &tokenFile,
		"--port-file":  &portFile,
	}); err != nil {
		_, _ = fmt.Fprintln(stderr, "catsrun:", err)
		return exitUsage
	}
	u, err := parseLoopbackURL("--upstream", upstream, "")
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "catsrun:", err)
		return exitUsage
	}
	var listID, claimID, releaseID int64
	for _, id := range []struct {
		flag, val string
		dst       *int64
	}{
		{"--list", listStr, &listID},
		{"--claim-id", claimStr, &claimID},
		{"--release-id", releaseStr, &releaseID},
	} {
		n, err := strconv.ParseInt(id.val, 10, 64)
		if err != nil || n <= 0 {
			_, _ = fmt.Fprintf(stderr, "catsrun: %s must be a positive integer\n", id.flag)
			return exitUsage
		}
		*id.dst = n
	}
	if claimID == releaseID {
		_, _ = fmt.Fprintln(stderr, "catsrun: --claim-id and --release-id must differ")
		return exitUsage
	}
	for _, p := range []struct{ flag, val string }{{"--token-file", tokenFile}, {"--port-file", portFile}} {
		if err := checkAbsPath(p.flag, p.val); err != nil {
			_, _ = fmt.Fprintln(stderr, "catsrun:", err)
			return exitUsage
		}
	}
	if err := serveTaskProxy(u, listID, claimID, releaseID, tokenFile, portFile, stderr); err != nil {
		_, _ = fmt.Fprintln(stderr, "catsrun:", err)
		return exitFail
	}
	return exitOK
}

// serveTaskProxy fronts upstream on a fresh loopback port for CATS' claimTask
// and releaseTask fuzzing: each authorized POST targeting claimID or releaseID
// on listID is rewritten to a freshly created pending (or claimed) task so
// repeated valid fuzz requests never collide with 409 not_pending / not_in_progress.
func serveTaskProxy(upstream *url.URL, listID, claimID, releaseID int64, tokenFile, portFile string, stderr io.Writer) error {
	tok, err := readTokenFile(tokenFile)
	if err != nil {
		return err
	}
	wantAuth := []byte("Bearer " + tok)

	client := &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	postJSON := func(ctx context.Context, path, body string) (int64, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstream.String()+path, bytes.NewBufferString(body))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req) //nolint:gosec // loopback upstream validated above
		if err != nil {
			return 0, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return 0, fmt.Errorf("POST %s returned HTTP %d", path, resp.StatusCode)
		}
		var out struct {
			ID int64 `json:"id"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.ID <= 0 {
			return 0, fmt.Errorf("POST %s returned no task id", path)
		}
		return out.ID, nil
	}

	prefix := fmt.Sprintf("/v1/channels/%d/tasks", listID)
	claimPath := fmt.Sprintf("%s/%d/claim", prefix, claimID)
	releasePath := fmt.Sprintf("%s/%d/release", prefix, releaseID)

	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			// Keep the incoming Host so upstream hostcheck middleware enforces loopback Host rules.
			pr.Out.Host = pr.In.Host
		},
		Transport: &http.Transport{Proxy: nil},
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		escaped := r.URL.EscapedPath()
		if r.Method == http.MethodPost &&
			(escaped == claimPath || escaped == releasePath) &&
			subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), wantAuth) == 1 {
			id, err := postJSON(r.Context(), prefix, `{"subject":"cats"}`)
			if err != nil {
				_, _ = fmt.Fprintln(stderr, "catsrun task-proxy: create task:", err)
				http.Error(w, "task-proxy setup failed", http.StatusBadGateway)
				return
			}
			r2 := r.Clone(r.Context())
			if escaped == releasePath {
				if _, err := postJSON(r.Context(), fmt.Sprintf("%s/%d/claim", prefix, id), `{}`); err != nil {
					_, _ = fmt.Fprintln(stderr, "catsrun task-proxy: claim task:", err)
					http.Error(w, "task-proxy claim setup failed", http.StatusBadGateway)
					return
				}
				r2.URL.Path = fmt.Sprintf("%s/%d/release", prefix, id)
			} else {
				r2.URL.Path = fmt.Sprintf("%s/%d/claim", prefix, id)
			}
			r2.URL.RawPath = ""
			r = r2
		}
		proxy.ServeHTTP(w, r)
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer func() { _ = ln.Close() }()
	if err := writeFileAtomic(portFile, ln.Addr().String()+"\n"); err != nil {
		return err
	}

	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
