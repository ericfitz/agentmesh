//go:build apitest

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.yaml.in/yaml/v4"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	storememories "github.com/ericfitz/agentmesh/internal/store/memories"
	"github.com/ericfitz/agentmesh/internal/store/schema"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	storetasks "github.com/ericfitz/agentmesh/internal/store/tasks"
	"github.com/ericfitz/agentmesh/internal/store/wake"
)

// Extra owner 1 holds an applied schema whose version is lowered; extra
// owner 2 starts empty for admin schema apply.
func TestMain(m *testing.M) { storetest.Main(m, storetest.Options{ExtraOwners: 2}) }

func env(t *testing.T) *storetest.Env {
	t.Helper()
	e, err := apitest.Engine()
	if err != nil {
		t.Fatal(err)
	}
	x, ok := storetest.EnvOf(e)
	if !ok {
		t.Fatalf("no %s run", e)
	}
	return x
}

// writeStoreConfig writes a configuration for sc (password in a 0600 file
// of a temporary directory) and returns its path.
func writeStoreConfig(t *testing.T, sc store.Config, extra map[string]any) string {
	t.Helper()
	dir := t.TempDir()
	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte(sc.Password.Reveal()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := map[string]any{
		"listen": freeAddr(t), "db_engine": string(sc.Engine), "db_connect": sc.Connect, "db_user": sc.User,
		"db_password_file": pw, "db_owner": sc.Owner, "db_max_open_conns": 2, "db_max_idle_conns": 1,
	}
	if sc.WalletDir != "" {
		m["db_wallet_dir"] = sc.WalletDir
	}
	if sc.Engine == dialect.Postgres {
		m["db_allow_plaintext"] = true // the harness connects with sslmode=disable
	}
	for k, v := range extra {
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	b, err := yaml.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "server.yaml")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func runOut(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var out syncBuf
	code := run(t.Context(), args, nil, &out, &out)
	return code, out.String()
}

func startServe(t *testing.T, path string, timeout time.Duration) (string, *syncBuf, context.CancelFunc, <-chan int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var out syncBuf
	done := make(chan int, 1)
	go func() { done <- run(ctx, []string{"serve", "--config", path}, nil, &out, &out) }()
	addr := ""
	deadline := time.Now().Add(timeout)
	for addr == "" {
		for _, l := range strings.Split(out.String(), "\n") {
			var m map[string]any
			if json.Unmarshal([]byte(l), &m) == nil && m["msg"] == "serving" {
				addr, _ = m["address"].(string)
			}
		}
		select {
		case code := <-done:
			t.Fatalf("serve exited %d before serving: %s", code, out.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve did not start: %s", out.String())
		}
	}
	return addr, &out, cancel, done
}

func TestServe_Starts(t *testing.T) {
	x := env(t)
	path := writeStoreConfig(t, x.Config, nil)
	addr, out, cancel, done := startServe(t, path, 60*time.Second)
	get := func(target, tok string) int {
		req, _ := http.NewRequestWithContext(t.Context(), "GET", "http://"+addr+target, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if c := get("/livez", ""); c != 200 {
		t.Errorf("/livez = %d", c)
	}
	id := storetest.SeedIdentity(t, x, x.Unique("srv"), access.Agent, false)
	tok := storetest.SeedToken(t, x, id, time.Hour)
	if c := get("/v1/whoami", tok); c != http.StatusOK {
		t.Errorf("whoami = %d, want 200", c)
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit %d: %s", code, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop within 10 seconds")
	}
}

// The loop makes a pass: a task whose deferral has passed gets its next
// revision from server, and each pruning rule prunes with its own two settings
// (memory-40). The lease row names a holder while the server serves and none
// once it has stopped.
func TestServe_Maintenance(t *testing.T) {
	x := env(t)
	d := x.DB.Dialect()
	if _, err := x.Owner.ExecContext(t.Context(), "UPDATE maintenance_lease SET holder = NULL, expires_at = "+d.Now()+" - INTERVAL '1' SECOND"); err != nil { //nolint:gosec // dialect text only
		t.Fatal(x.DB.Describe("test setup", err))
	}
	task := dueTask(t, x)
	swept := func() bool {
		var n int
		q := "SELECT COUNT(*) FROM tasks t JOIN messages m ON m.task_id = t.id AND m.task_revision = t.revision" +
			" WHERE t.revision = 2 AND m.sender_kind = 'server' AND t.id = " + d.Placeholder(1)
		if err := x.Owner.QueryRowContext(t.Context(), q, task).Scan(&n); err != nil {
			t.Fatal(x.DB.Describe("test read", err))
		}
		return n == 1
	}
	held := func() bool {
		var n int
		if err := x.Owner.QueryRowContext(t.Context(), "SELECT COUNT(holder) FROM maintenance_lease").Scan(&n); err != nil {
			t.Fatal(x.DB.Describe("test read", err))
		}
		return n == 1
	}
	// Each is due only when no two of the four settings are swapped.
	const day = 24 * time.Hour
	noise := dueMemory(t, x, "served_count = 3", "grace_start", 5*day/2)
	wrong := dueMemory(t, x, "served_count = 8, flagged_served = 0", "flagged_at", 6*day)
	pruned := func() bool {
		var n int
		q := "SELECT COUNT(*) FROM memories WHERE pruned = " + d.Placeholder(1) + " AND id IN (" + d.Placeholder(2) + ", " + d.Placeholder(3) + ")"
		if err := x.Owner.QueryRowContext(t.Context(), q, d.Bool(true), noise, wrong).Scan(&n); err != nil {
			t.Fatal(x.DB.Describe("test read", err))
		}
		return n == 2
	}
	path := writeStoreConfig(t, x.Config, map[string]any{"maintenance_interval_seconds": 1,
		"memory_noise_serves": 3, "memory_noise_grace_days": 2, "memory_incorrect_serves": 7, "memory_incorrect_grace_days": 5})
	_, out, cancel, done := startServe(t, path, 60*time.Second)
	for deadline := time.Now().Add(30 * time.Second); !swept() || !pruned(); {
		if time.Now().After(deadline) {
			t.Fatalf("no pass reclaimed the task and pruned both memories: %s", out.String())
		}
		<-time.After(50 * time.Millisecond)
	}
	if !held() {
		t.Error("the serving replica holds no lease")
	}
	cancel()
	if code := <-done; code != exitOK || held() {
		t.Errorf("exit %d, lease held %v: %s", code, held(), out.String())
	}
}

// dueTask makes a task whose deferral has passed, in a list of its own.
func dueTask(t *testing.T, x *storetest.Env) int64 {
	t.Helper()
	agent := fixture.NewAgent(t, x)
	list := fixture.NewCleanedTaskList(t, x, agent)
	d := x.DB.Dialect()
	sender, err := idrow.View(t.Context(), x.DB.SQL(), d, agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	later := time.Now().UTC().Add(time.Hour)
	var made storetasks.Item
	err = x.DB.InTx(t.Context(), func(tx *sql.Tx) error {
		made, err = storetasks.NewStore(x.DB, time.Hour).Create(t.Context(), tx, list,
			storetasks.Actor{Sender: sender, Charge: func(int64) error { return nil }},
			storetasks.NewTask{Subject: "due", Deferral: storetasks.Deferral{Until: &later}})
		return err
	})
	if err != nil {
		t.Fatal(x.DB.Describe("test setup", err))
	}
	past := "UPDATE tasks SET deferred_until = " + d.Now() + " - INTERVAL '1' SECOND WHERE id = " + d.Placeholder(1) //nolint:gosec // dialect text only
	if _, err := x.Owner.ExecContext(t.Context(), past, made.TaskID); err != nil {
		t.Fatal(x.DB.Describe("test setup", err))
	}
	return made.TaskID
}

// dueMemory makes a memory, in a channel of its own, with the counters of set
// and column that long ago.
func dueMemory(t *testing.T, x *storetest.Env, set, column string, ago time.Duration) int64 {
	t.Helper()
	agent := fixture.NewAgent(t, x)
	ch := fixture.NewMemoryChannel(t, x, agent)
	d := x.DB.Dialect()
	sender, err := idrow.View(t.Context(), x.DB.SQL(), d, agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	var made storememories.Item
	err = x.DB.InTx(t.Context(), func(tx *sql.Tx) error {
		made, err = storememories.NewStore(x.DB).Create(t.Context(), tx, ch,
			storememories.Actor{Sender: sender, Charge: func(int64) error { return nil }}, storememories.New{Content: "due"})
		return err
	})
	if err != nil {
		t.Fatal(x.DB.Describe("test setup", err))
	}
	stmt := "UPDATE memories SET " + set + ", " + column + " = " + d.NowPlusMillis(d.Placeholder(1)) + " WHERE id = " + d.Placeholder(2) //nolint:gosec // column names of the test
	if _, err := x.Owner.ExecContext(t.Context(), stmt, -ago.Milliseconds(), made.MemoryID); err != nil {
		t.Fatal(x.DB.Describe("test setup", err))
	}
	return made.MemoryID
}

// adminConfig is extra owner i's own login, applying for the run's role.
func adminConfig(t *testing.T, x *storetest.Env, i int, extra ...string) string {
	t.Helper()
	m := map[string]any{"db_runtime_role": x.RuntimeRole}
	for j := 0; j+1 < len(extra); j += 2 {
		m[extra[j]] = extra[j+1]
	}
	return writeStoreConfig(t, x.ExtraOwner(t, i).Login, m)
}

func TestServe_VersionMismatch(t *testing.T) {
	x := env(t)
	if code, out := runOut(t, "admin", "schema", "apply", "--config", adminConfig(t, x, 1)); code != 0 {
		t.Fatalf("apply: exit %d: %s", code, out)
	}
	if _, err := x.ExtraOwner(t, 1).Owner.ExecContext(t.Context(), "UPDATE schema_version SET version = version - 1 WHERE id = 1"); err != nil {
		t.Fatal(storetest.DescribeError("lower the version", err))
	}
	code, out := runOut(t, "serve", "--config", writeStoreConfig(t, x.ExtraOwner(t, 1).Config, nil))
	if code != 1 || !strings.Contains(out, fmt.Sprintf("schema version %d", schema.Version()-1)) || !strings.Contains(out, fmt.Sprintf("needs %d", schema.Version())) {
		t.Errorf("exit %d: %s; want 1 naming versions %d and %d", code, out, schema.Version()-1, schema.Version())
	}
}

func TestServe_RefusesOwnerLogin(t *testing.T) {
	x := env(t)
	code, out := runOut(t, "serve", "--config", writeStoreConfig(t, x.ExtraOwner(t, 1).Login, nil))
	if code != 1 || !strings.Contains(out, "owns the schema") {
		t.Errorf("exit %d: %s; want 1 naming the owner login", code, out)
	}
}

func TestServe_StoreUnreachable(t *testing.T) {
	x := env(t)
	p := apitest.NewProxy()
	p.Stop()
	restore := store.SetDialWrapForTest(p.Wrap)
	defer restore()
	code, out := runOut(t, "serve", "--config", writeStoreConfig(t, x.Config, nil))
	if code != 1 || !strings.Contains(out, "store unreachable") {
		t.Errorf("exit %d: %s; want 1 with store unreachable", code, out)
	}
	for _, re := range []string{`(?i)host\s*=\s*([^\s)]+)`, `(?i)port\s*=\s*(\d+)`, `//(?:[^@/]*@)?([^:/?]+)`, `:(\d+)[/?]`} {
		if m := regexp.MustCompile(re).FindStringSubmatch(x.Config.Connect); m != nil && strings.Contains(out, m[1]) {
			t.Errorf("the output holds a host or port of the connect string")
		}
	}
}

func TestAdminSchemaApply(t *testing.T) {
	x := env(t)
	// log_level warn: the applier's statement lines (info) are not written.
	cfg := adminConfig(t, x, 2, "log_level", "warn")
	owner := x.ExtraOwner(t, 2).Owner
	d := x.DB.Dialect()
	apply := func(extra ...string) (int, string) {
		return runOut(t, append([]string{"admin", "schema", "apply", "--config", cfg}, extra...)...)
	}
	setLease := func(holder string, ms int) {
		t.Helper()
		//nolint:gosec // the dialect writes the placeholders and the clock expression
		if _, err := owner.ExecContext(t.Context(), "UPDATE schema_lease SET holder = "+d.Placeholder(1)+", expires_at = "+
			d.NowPlusMillis(d.Placeholder(2))+" WHERE id = 1", holder, ms); err != nil {
			t.Fatal(storetest.DescribeError("set the lease", err))
		}
	}
	leaseExpiry := func() string {
		var at time.Time
		if err := owner.QueryRowContext(t.Context(), "SELECT expires_at FROM schema_lease WHERE id = 1").Scan(&at); err != nil {
			t.Fatal(storetest.DescribeError("read the lease expiry", err))
		}
		return at.UTC().Format(time.RFC3339)
	}
	leaseHolder := func() string {
		var h *string
		if err := owner.QueryRowContext(t.Context(), "SELECT holder FROM schema_lease WHERE id = 1").Scan(&h); err != nil {
			t.Fatal(storetest.DescribeError("read the lease", err))
		}
		if h == nil {
			return ""
		}
		return *h
	}
	holderLine := regexp.MustCompile(`(?m)^holder apply-[0-9a-f]{16}$`)

	code, out := apply()
	if code != 0 || !holderLine.MatchString(out) || !strings.Contains(out, fmt.Sprintf("applied 0 -> %d", schema.Version())) {
		t.Fatalf("first: exit %d: %s", code, out)
	}
	if strings.Contains(out, `"level":"info"`) {
		t.Errorf("log_level warn still wrote info lines: %s", out)
	}
	if strings.Index(out, "holder ") > strings.Index(out, "applied") {
		t.Errorf("the holder is printed after the run: %s", out)
	}
	if code, out := apply(); code != 0 || !strings.Contains(out, fmt.Sprintf("applied %d -> %d, 0 statements", schema.Version(), schema.Version())) {
		t.Fatalf("second: exit %d: %s", code, out)
	}
	setLease("other-holder", 600000)
	if code, out := apply(); code != 1 || !strings.Contains(out, "other-holder") || !strings.Contains(out, "until "+leaseExpiry()) ||
		strings.Contains(out, "--take-over") {
		t.Errorf("live lease: exit %d: %s", code, out)
	}
	setLease("other-holder", -1000)
	code, out = apply()
	want := "agentmesh-server admin schema apply --config '" + cfg + "' --take-over 'other-holder'"
	if code != 1 || !strings.Contains(out, want) || !strings.Contains(out, "old run has stopped") ||
		!strings.Contains(out, "expired at "+leaseExpiry()) {
		t.Errorf("expired lease: exit %d: %s", code, out)
	}
	if h := leaseHolder(); h != "other-holder" {
		t.Errorf("a plain run changed the lease: holder %q", h)
	}
	setLease("other-holder", 600000)
	if code, out := apply("--take-over", "other-holder"); code != 1 {
		t.Errorf("take-over of a live lease: exit %d: %s", code, out)
	}
	setLease("other-holder", -1000)
	if code, out := apply("--take-over", "other-holder"); code != 0 || !strings.Contains(out, fmt.Sprintf("applied %d -> %d", schema.Version(), schema.Version())) {
		t.Errorf("take-over of the expired lease: exit %d: %s", code, out)
	}
	if h := leaseHolder(); h != "" {
		t.Errorf("the lease is still held by %q", h)
	}
}

type stuckPoller struct {
	real  *wake.Poller
	block chan struct{}
}

func (s *stuckPoller) Stop() {
	<-s.block
	s.real.Stop()
}

func (s *stuckPoller) StopContext(ctx context.Context) error {
	select {
	case <-s.block:
		return s.real.StopContext(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Regression test for #45: serve() uses a bounded StopContext rather than an
// unbounded defer poller.Stop(). Reverting serve() to defer poller.Stop()
// hangs this test until the 2 s assertion fails.
func TestServe_PollerStopBounded(t *testing.T) {
	x := env(t)
	path := writeStoreConfig(t, x.Config, nil)

	block := make(chan struct{})
	var realPoller *wake.Poller
	var mu sync.Mutex
	origStart := startWake
	origTimeout := wakeStopTimeout
	startWake = func(ctx context.Context, cfg store.Config, interval time.Duration, log *slog.Logger) (wakePoller, error) {
		p, err := wake.Start(ctx, cfg, interval, log)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		realPoller = p
		mu.Unlock()
		return &stuckPoller{real: p, block: block}, nil
	}
	wakeStopTimeout = 100 * time.Millisecond
	t.Cleanup(func() {
		startWake = origStart
		wakeStopTimeout = origTimeout
		close(block)
		mu.Lock()
		p := realPoller
		mu.Unlock()
		if p != nil {
			p.Stop()
		}
	})

	_, out, cancel, done := startServe(t, path, 30*time.Second)

	begun := time.Now()
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve exited %d: %s", code, out.String())
		}
		if elapsed := time.Since(begun); elapsed > 3*time.Second {
			t.Errorf("serve shutdown took %v with 100 ms wakeStopTimeout", elapsed)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("serve hung on poller stop (want bounded StopContext, not unbounded Stop)")
	}
	logged := false
	for _, line := range strings.Split(out.String(), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["msg"] == "wake poller stop timed out" {
			if lvl, _ := m["level"].(string); strings.EqualFold(lvl, "error") {
				logged = true
			}
		}
	}
	if !logged {
		t.Errorf("output lacks error-level wake poller timeout record: %s", out.String())
	}
}

// TestServe_StartsVerifyFullPostgres proves serve starts and serves requests
// against a Postgres endpoint using sslmode=verify-full (db_allow_plaintext
// omitted) through a local TLS-terminating Postgres SSLRequest proxy (#47).
func TestServe_StartsVerifyFullPostgres(t *testing.T) {
	x := env(t)
	if x.Engine != dialect.Postgres {
		t.Skip("Postgres only: tests sslmode=verify-full")
	}
	pgCfg, err := pgconn.ParseConfig(x.Config.Connect)
	if err != nil {
		t.Fatalf("parse postgres connect: %v", err)
	}
	backend := net.JoinHostPort(pgCfg.Host, fmt.Sprintf("%d", pgCfg.Port))
	quoteConn := func(s string) string {
		r := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
		return "'" + r.Replace(s) + "'"
	}

	caPEM, srvCert, wrongSANCert := makeLoopbackPgCerts(t)
	wrongCAPEM, _, _ := makeLoopbackPgCerts(t)
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	wrongCAPath := filepath.Join(dir, "wrong-ca.pem")
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wrongCAPath, wrongCAPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	proxyAddr, handshakes, handshakeErrs := startPgTLSProxy(t, backend, srvCert)
	_, proxyPort, err := net.SplitHostPort(proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	wrongSANAddr, wrongSANHandshakes, wrongSANErrs := startPgTLSProxy(t, backend, wrongSANCert)
	_, wrongSANPort, err := net.SplitHostPort(wrongSANAddr)
	if err != nil {
		t.Fatal(err)
	}

	verifyFullCfg := func(port, rootCert string) string {
		t.Helper()
		dsn := fmt.Sprintf("host=127.0.0.1 port=%s dbname=%s sslmode=verify-full sslrootcert=%s",
			port, quoteConn(pgCfg.Database), quoteConn(rootCert))
		return writeStoreConfig(t, x.Config, map[string]any{
			"db_connect":         dsn,
			"db_allow_plaintext": nil, // omit so the secure default applies
		})
	}

	waitHandshakeErr := func(label string, errs *atomic.Int64) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for errs.Load() < 1 {
			if time.Now().After(deadline) {
				t.Errorf("%s: expected at least 1 rejected TLS handshake, got 0", label)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	// Negative check 1: an untrusted CA must be refused at the TLS handshake.
	if code, out := runOut(t, "serve", "--config", verifyFullCfg(proxyPort, wrongCAPath)); code != 1 {
		t.Fatalf("wrong CA: exit %d, want 1: %s", code, out)
	}
	if n := handshakes.Load(); n != 0 {
		t.Errorf("wrong CA: expected 0 completed TLS handshakes, got %d", n)
	}
	waitHandshakeErr("wrong CA", handshakeErrs)

	// Negative check 2: a certificate from the trusted CA with a mismatched IP
	// SAN must be refused (distinguishing verify-full from verify-ca).
	if code, out := runOut(t, "serve", "--config", verifyFullCfg(wrongSANPort, caPath)); code != 1 {
		t.Fatalf("wrong SAN: exit %d, want 1: %s", code, out)
	}
	if n := wrongSANHandshakes.Load(); n != 0 {
		t.Errorf("wrong SAN: expected 0 completed TLS handshakes, got %d", n)
	}
	waitHandshakeErr("wrong SAN", wrongSANErrs)

	// Positive check: trusted CA and matching IP SAN with db_allow_plaintext omitted starts and serves.
	addr, out, cancel, done := startServe(t, verifyFullCfg(proxyPort, caPath), 30*time.Second)
	id := storetest.SeedIdentity(t, x, x.Unique("tls"), access.Agent, false)
	tok := storetest.SeedToken(t, x, id, time.Hour)
	req, _ := http.NewRequestWithContext(t.Context(), "GET", "http://"+addr+"/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("whoami = %d, want 200", resp.StatusCode)
	}
	if n := handshakes.Load(); n < 2 {
		t.Errorf("verified TLS handshakes = %d, want at least 2 (store pool and wake poller)", n)
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit %d: %s", code, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop within 10 seconds")
	}
}

func makeLoopbackPgCerts(t *testing.T) (caPEM []byte, validCert, wrongSANCert tls.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "verify-full-pg-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	issueLeaf := func(serial int64, ip string) tls.Certificate {
		t.Helper()
		srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		srvTmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: ip},
			IPAddresses:  []net.IP{net.ParseIP(ip)},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{srvDER}, PrivateKey: srvKey}
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	return caPEM, issueLeaf(2, "127.0.0.1"), issueLeaf(3, "127.0.0.2")
}

// startPgTLSProxy terminates Postgres SSLRequest TLS on a loopback listener
// and forwards the decrypted stream to backend. Non-SSLRequest clients are closed.
func startPgTLSProxy(t *testing.T, backend string, cert tls.Certificate) (addr string, handshakes, handshakeErrs *atomic.Int64) {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	handshakes = &atomic.Int64{}
	handshakeErrs = &atomic.Int64{}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
	}
	// Postgres SSLRequest: length 8, code 80877103 (0x04d2162f).
	sslReq := [8]byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				defer func() { _ = c.Close() }()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				var hdr [8]byte
				if _, err := io.ReadFull(c, hdr[:]); err != nil || hdr != sslReq {
					return
				}
				if _, err := c.Write([]byte{'S'}); err != nil {
					return
				}
				tc := tls.Server(c, tlsCfg)
				hctx, hcancel := context.WithTimeout(t.Context(), 5*time.Second)
				err := tc.HandshakeContext(hctx)
				hcancel()
				if err != nil {
					handshakeErrs.Add(1)
					return
				}
				_ = c.SetDeadline(time.Time{})
				handshakes.Add(1)
				dialer := &net.Dialer{Timeout: 5 * time.Second}
				up, err := dialer.DialContext(t.Context(), "tcp", backend)
				if err != nil {
					return
				}
				defer func() { _ = up.Close() }()
				var copyWG sync.WaitGroup
				copyWG.Go(func() {
					_, _ = io.Copy(up, tc)
					_ = up.Close()
				})
				_, _ = io.Copy(tc, up)
				_ = tc.Close()
				copyWG.Wait()
			})
		}
	})
	return ln.Addr().String(), handshakes, handshakeErrs
}
