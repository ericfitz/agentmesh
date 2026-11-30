//go:build !windows

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/bus/remote"
	"github.com/ericfitz/agentmesh/internal/gen"
	"github.com/ericfitz/agentmesh/internal/oidctest"
)

// humanFx is what both fixtures share for a human administrator (ADR 0019
// spec 2 section 9): one fake provider named in the server's issuers setting
// and one email on the users and admins lists before any sign-in. The
// provider starts in TestMain, where there is no *testing.T, so mainTB stands
// in for it.
type humanFx struct {
	prov       *oidctest.Provider
	issuers    string // the value of the issuers setting
	humanAdmin string // the email on the admins and users lists
	url        func() string
	tb         *mainTB
}

// humanAdminEmail is the administrator both fixtures prepare.
const humanAdminEmail = "human-admin@e2e.test"

// newHumanFx starts the provider and returns the server settings that name it.
func newHumanFx() *humanFx {
	tb := &mainTB{}
	prov := oidctest.New(tb, oidctest.Options{Audience: "e2e"})
	issuers, err := json.Marshal([]map[string]any{{
		"name": "corp", "issuer": prov.URL(), "jwks_uri": prov.JWKSURI(), "audience": "e2e",
	}})
	if err != nil {
		panic(err) // a fixed literal
	}
	return &humanFx{prov: prov, issuers: "issuers=" + string(issuers), humanAdmin: humanAdminEmail, tb: tb}
}

// seed puts the administrator on the users and admins lists with the host
// commands, against the SQLite file the server uses.
func (h *humanFx) seed(home, sqlite string) error {
	for _, list := range []string{"users", "admins"} {
		r := run(home, "server", "admin", "-sqlite", sqlite, "-set", h.issuers, list, "add", "-issuer", "corp", "-email", h.humanAdmin)
		if r.code != 0 {
			return fmt.Errorf("admin %s add: exit %d, stdout %q, stderr %q", list, r.code, r.stdout, r.err)
		}
	}
	return nil
}

// providerToken is a provider access token for email.
func (h *humanFx) providerToken(t *testing.T, email string) string {
	t.Helper()
	return h.prov.Mint(map[string]any{"email": email, "sub": "sub-" + email})
}

// exchange exchanges the provider token for email at the server's token
// endpoint.
func (h *humanFx) exchange(t *testing.T, email string) (remote.AccessToken, error) {
	t.Helper()
	cl, err := gen.NewClientWithResponses(h.url())
	if err != nil {
		t.Fatal(err)
	}
	return remote.TokenExchange(context.Background(), cl, h.providerToken(t, email))
}

// humanBearer is the server bearer of the human with email; the exchange must
// succeed.
func (h *humanFx) humanBearer(t *testing.T, email string) string {
	t.Helper()
	at, err := h.exchange(t, email)
	if err != nil {
		t.Fatalf("token exchange for %s: %v", email, err)
	}
	return at.Token
}

// close stops the provider.
func (h *humanFx) close() { h.tb.runCleanups() }

// mainTB is the slice of testing.TB oidctest.New uses, for a caller with no
// test (TestMain).
type mainTB struct {
	testing.TB
	mu       sync.Mutex
	cleanups []func()
}

func (m *mainTB) Helper() {}

func (m *mainTB) Cleanup(f func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cleanups = append(m.cleanups, f)
}

// Fatalf panics: TestMain has no test to fail, and the panic stops the package
// before any test runs, with the provider's message.
func (m *mainTB) Fatalf(format string, args ...any) {
	panic(fmt.Sprintf(format, args...))
}

func (m *mainTB) runCleanups() {
	m.mu.Lock()
	fs := m.cleanups
	m.cleanups = nil
	m.mu.Unlock()
	for i := len(fs) - 1; i >= 0; i-- {
		fs[i]()
	}
}

// helperEnv marks the child process of startHelper.
const helperEnv = "AGENTMESH_E2E_HELPER"

// TestHelperHarness is not a test of its own: it is the harness process of the
// harness-gone cells. startHelper runs the test binary with
// -test.run=^TestHelperHarness$ and helperEnv set. The helper starts
// `sh -c '"$0" "$@" > "$OUT"; echo $? > "$CODE"'` without waiting for it (so
// the shell, and the agentmesh command under it, find the helper as their
// harness: FindHarness walks past the shell), then blocks on stdin. Closing
// stdin makes the helper exit; the orphaned shell keeps the command alive, and
// the command's harness poll finds the helper gone and exits 4, which the
// shell records in CODE.
func TestHelperHarness(t *testing.T) {
	if os.Getenv(helperEnv) != "1" {
		t.Skip("child process of the harness-gone cells")
	}
	bin := os.Getenv("AGENTMESH_BIN")
	args := strings.Split(os.Getenv("AGENTMESH_ARGS"), "\x1f")
	sh := exec.Command("sh", append([]string{"-c", `"$0" "$@" > "$AGENTMESH_OUT"; echo $? > "$AGENTMESH_CODE"`, bin}, args...)...)
	sh.Env = os.Environ()
	if err := sh.Start(); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	// Return without waiting: the shell is orphaned on purpose.
}

// helper is a running TestHelperHarness.
type helper struct {
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	outFile, code string
	closed        bool
	waitDone      chan struct{}
}

// startHelper runs `agentmesh args...` under a harness process of its own.
// The command's stdout goes to a file and its exit code to another.
func startHelper(t *testing.T, home string, args ...string) *helper {
	t.Helper()
	dir := t.TempDir()
	h := &helper{outFile: dir + "/out", code: dir + "/code", waitDone: make(chan struct{})}
	h.cmd = exec.Command(os.Args[0], "-test.run=^TestHelperHarness$")
	h.cmd.Env = append(environFor(home),
		helperEnv+"=1",
		"AGENTMESH_BIN="+binPath,
		"AGENTMESH_OUT="+h.outFile,
		"AGENTMESH_CODE="+h.code,
		"AGENTMESH_ARGS="+strings.Join(args, "\x1f"))
	in, err := h.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	h.stdin = in
	if err := h.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = h.cmd.Wait()
		close(h.waitDone)
	}()
	t.Cleanup(func() {
		h.closeStdin()
		select {
		case <-h.waitDone:
		case <-time.After(10 * time.Second):
			_ = h.cmd.Process.Kill()
			<-h.waitDone
		}
	})
	return h
}

// closeStdin lets the helper exit, which makes its harness "gone".
func (h *helper) closeStdin() {
	if !h.closed {
		h.closed = true
		_ = h.stdin.Close()
	}
}

// out is what the command has written to stdout so far.
func (h *helper) out() string {
	b, _ := os.ReadFile(h.outFile)
	return string(b)
}

// exitCode is the command's exit code once the shell has recorded it.
func (h *helper) exitCode() (string, bool) {
	b, err := os.ReadFile(h.code)
	if err != nil || !strings.HasSuffix(string(b), "\n") {
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}
