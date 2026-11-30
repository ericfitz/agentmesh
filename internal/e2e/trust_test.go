//go:build !windows

package e2e_test

// The certificate hierarchy end to end (ADR 0019 section 7), through the built
// binary and servers of their own: first contact and a changed root, and a
// forced renewal followed by a list in one home, and a one-shot history after a
// revocation. They are not part of the section 2.4 sequence, so its pinned
// counts do not move.

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// trustServer is a server over its own SQLite file and root, listening on a
// loopback address (so registration is open).
type trustServer struct {
	url    string
	sqlite string
	home   string
	p      *proc
}

// freePort returns a loopback port nothing listens on now.
func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// startTrustServer builds a CA with the binary's own commands (bootstrapCA),
// starts `agentmesh server` on 127.0.0.1:port and waits for its listening line.
func startTrustServer(t *testing.T, port string, extraSets ...string) *trustServer {
	t.Helper()
	dir := t.TempDir()
	s := &trustServer{sqlite: filepath.Join(dir, "server.sqlite"), home: filepath.Join(dir, "home"), url: "http://127.0.0.1:" + port}
	sets, err := bootstrapCA(s.home, filepath.Join(dir, "trust"), s.sqlite)
	if err != nil {
		t.Fatal(err)
	}
	args := append([]string{"server", "-listen", "127.0.0.1:" + port, "-sqlite", s.sqlite, "-set", "maintenance_interval_seconds=3600"}, sets...)
	args = append(args, extraSets...)
	s.p = startProc(t, s.home, args...)
	deadline := time.Now().Add(30 * time.Second)
	for !listeningRE.MatchString(s.p.out.String()) {
		if code, done := s.p.exited(20 * time.Millisecond); done {
			t.Fatalf("the server exited %d before listening: %s", code, s.p.errb.String())
		}
		if time.Now().After(deadline) {
			t.Fatalf("no listening line within 30 s: %s", s.p.errb.String())
		}
	}
	return s
}

func (s *trustServer) stop(t *testing.T) {
	t.Helper()
	s.p.signal(syscall.SIGTERM)
	if code, ok := s.p.exited(30 * time.Second); !ok || code != 0 {
		t.Fatalf("the server did not stop cleanly: exit %d, stopped %v, stderr %s", code, ok, s.p.errb.String())
	}
}

var pinRE = regexp.MustCompile(`pinned root (\S+), installation (\S+), for profile lab \((\S+)\)`)

// TestFirstContactEndToEnd: register on a fresh home prints what it pinned on
// standard error; the same profile against a server of another root is refused
// (exit 2, both thumbprints, -accept-new-root) before anything is registered; and
// register -accept-new-root replaces the pin and says so.
func TestFirstContactEndToEnd(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	port := freePort(t)
	a := startTrustServer(t, port)

	r := run(home, "register", "-profile", "lab", "-identity", "pin-pat", "-server", a.url)
	if r.code != 0 {
		t.Fatalf("first contact: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.err)
	}
	m := pinRE.FindStringSubmatch(r.err)
	if m == nil || m[2] != "e2e-installation" || m[3] != a.url {
		t.Fatalf("stderr %q does not say what was pinned", r.err)
	}
	thumbA := m[1]
	if strings.Contains(r.stdout, thumbA) {
		t.Fatalf("the pin went to standard output: %q", r.stdout)
	}
	// A second call on the same root pins nothing new and says nothing about it.
	if r2 := run(home, "login", "-profile", "lab", "-identity", "pin-pat"); r2.code != 0 || strings.Contains(r2.err, "pinned root") {
		t.Fatalf("login on the pinned root: exit %d, stderr %q", r2.code, r2.err)
	}
	a.stop(t)

	// Another server, another root, the same address.
	b := startTrustServer(t, port)
	r = run(home, "register", "-profile", "lab", "-identity", "pin-pat", "-server", b.url)
	if r.code != 2 || r.stdout != "" || !strings.Contains(r.err, thumbA) || !strings.Contains(r.err, "-accept-new-root") {
		t.Fatalf("a changed root: exit %d, stdout %q, stderr %q, want exit 2 naming %s and -accept-new-root", r.code, r.stdout, r.err, thumbA)
	}
	if got := run(home, "login", "-profile", "lab", "-identity", "pin-pat"); got.code != 2 {
		t.Fatalf("login against the changed root: exit %d, stderr %q, want 2", got.code, got.err)
	}

	// Nothing was registered with the second server: the identity is unknown to it.
	if got := run(home, "channels", "list", "-profile", "lab", "-identity", "pin-pat"); got.code == 0 {
		t.Fatalf("the identity is known to the second server before -accept-new-root: stdout %q", got.stdout)
	}

	r = run(home, "register", "-profile", "lab", "-identity", "pin-pat", "-server", b.url, "-accept-new-root")
	if r.code != 0 || !strings.Contains(r.err, "replaced pinned root "+thumbA+", ") || !strings.Contains(r.err, ", with root ") {
		t.Fatalf("-accept-new-root: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.err)
	}
	if got := run(home, "login", "-profile", "lab", "-identity", "pin-pat"); got.code != 0 {
		t.Fatalf("login after accepting the new root: exit %d, stderr %q", got.code, got.err)
	}
}

// TestRotateThenList is Review Focus 1: a forced renewal revokes the caller's
// own former leaf, so the bearer the home cached is signed by a leaf that is now
// revoked; the list that follows in the same home must still succeed (after the
// agent's one refresh) and show the leaf the rotation made current. The
// rotation is a human administrator's (ADR 0019 Decision 28), made over HTTP:
// the binary cannot take the test browser hook (the CLI sign-in is
// TestRotateSignsIn in internal/cli).
func TestRotateThenList(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	h := newHumanFx()
	t.Cleanup(h.close)
	s := startTrustServer(t, freePort(t), "-set", h.issuers)
	h.url = func() string { return s.url }
	if err := h.seed(s.home, s.sqlite); err != nil {
		t.Fatal(err)
	}
	mustRun(t, home, "register", "-profile", "lab", "-identity", "rot-admin", "-server", s.url)
	mustRun(t, s.home, "server", "admin", "-sqlite", s.sqlite, "admins", "add", "-identity", "rot-admin")
	mustRun(t, home, "login", "-profile", "lab", "-identity", "rot-admin")

	type key struct {
		Thumbprint string `json:"thumbprint"`
		State      string `json:"state"`
	}
	var rot struct {
		Current key `json:"current"`
		Revoked []struct {
			Thumbprint string `json:"thumbprint"`
		} `json:"revoked"`
	}
	status, body := authedCall(t, s.url, h.humanBearer(t, h.humanAdmin), http.MethodPost, "/v1/admin/signing-keys/rotate", "")
	raw, err := json.Marshal(body)
	if err != nil || status != http.StatusOK {
		t.Fatalf("rotate: %d %v (%v)", status, body, err)
	}
	if err := json.Unmarshal(raw, &rot); err != nil || rot.Current.Thumbprint == "" || len(rot.Revoked) != 1 {
		t.Fatalf("rotate output %s (%v), want a current leaf and the one former leaf revoked", raw, err)
	}
	if rot.Revoked[0].Thumbprint == rot.Current.Thumbprint {
		t.Fatal("the rotation revoked its own new leaf")
	}

	r := mustRun(t, home, "signing-keys", "list", "-profile", "lab", "-identity", "rot-admin")
	var list struct {
		Keys []key `json:"keys"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &list); err != nil || len(list.Keys) == 0 {
		t.Fatalf("list output %q (%v)", r.stdout, err)
	}
	if list.Keys[0].Thumbprint != rot.Current.Thumbprint {
		t.Fatalf("the list's first leaf %s is not the rotation's current %s", list.Keys[0].Thumbprint, rot.Current.Thumbprint)
	}
	for _, k := range list.Keys[1:] {
		if k.Thumbprint == rot.Current.Thumbprint {
			t.Fatalf("the current leaf is listed twice: %s", fmt.Sprint(list.Keys))
		}
	}
}

// TestOneShotHistoryAfterRevocation: a one-shot command has no long-lived
// process to hold trust, so history calls discover first when a message needs
// newer trust (ADR 0019 spec 2 section 4.15). After a human message and a
// forced renewal that the second configuration directory has not seen, history
// from that directory prints the message under dropped with revoked and none of
// its content.
func TestOneShotHistoryAfterRevocation(t *testing.T) {
	h := newHumanFx()
	t.Cleanup(h.close)
	s := startTrustServer(t, freePort(t), "-set", h.issuers)
	h.url = func() string { return s.url }
	if err := h.seed(s.home, s.sqlite); err != nil {
		t.Fatal(err)
	}
	homes := [2]string{filepath.Join(t.TempDir(), "home-1"), filepath.Join(t.TempDir(), "home-2")}
	for i, home := range homes {
		id := fmt.Sprintf("reader-%d", i+1)
		mustRun(t, home, "register", "-profile", "lab", "-identity", id, "-server", s.url)
		mustRun(t, s.home, "server", "admin", "-sqlite", s.sqlite, "admins", "add", "-identity", id)
	}
	bearer := h.humanBearer(t, h.humanAdmin)
	if status, body := authedCall(t, s.url, bearer, http.MethodPost, "/v1/channels", `{"name":"human-room"}`); status != http.StatusCreated {
		t.Fatalf("create channel: %d %v", status, body)
	}
	const secret = "a human message the second directory must not show"
	seq := humanSend(t, h, "human-room", secret)

	// The first directory reads it while the leaf is current: delivered.
	r := mustRun(t, homes[0], "history", "-profile", "lab", "-identity", "reader-1", "human-room")
	var got struct {
		Messages []struct {
			Seq        int64  `json:"seq"`
			SenderKind string `json:"sender_kind"`
		} `json:"messages"`
		Dropped []struct {
			Seq    int64  `json:"seq"`
			Reason string `json:"reason"`
		} `json:"dropped"`
	}
	decode(t, r.stdout, &got)
	if len(got.Messages) != 1 || got.Messages[0].Seq != seq || got.Messages[0].SenderKind != "human" || len(got.Dropped) != 0 {
		t.Fatalf("history before the renewal: %s", r.stdout)
	}

	// A forced renewal the second directory has not seen.
	if status, body := authedCall(t, s.url, h.humanBearer(t, h.humanAdmin), http.MethodPost, "/v1/admin/signing-keys/rotate", ""); status != http.StatusOK {
		t.Fatalf("rotate: %d %v", status, body)
	}

	r = mustRun(t, homes[1], "history", "-profile", "lab", "-identity", "reader-2", "human-room")
	got.Messages, got.Dropped = nil, nil
	decode(t, r.stdout, &got)
	if len(got.Messages) != 0 || len(got.Dropped) != 1 || got.Dropped[0].Seq != seq || got.Dropped[0].Reason != "revoked" {
		t.Fatalf("history after the renewal: %s, want no messages and seq %d dropped as revoked", r.stdout, seq)
	}
	if strings.Contains(r.stdout, secret) {
		t.Fatalf("the dropped message's content is in the output: %s", r.stdout)
	}
}
