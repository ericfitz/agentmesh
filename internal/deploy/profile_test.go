package deploy

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/profile"
)

var (
	thumbA = strings.Repeat("A", 43)
	thumbB = strings.Repeat("B", 42) + "Q"
)

func testWant(human bool) profile.Profile {
	o := options{Listen: defaultListen, Port: 8420}
	if human {
		o.Human, o.DexPort = "person@example.com", 5556
	}
	return wantProfile(o, thumbA, "deploy-default")
}

func writeConfig(t *testing.T, dir, body string) string {
	t.Helper()
	p := filepath.Join(dir, "config.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWantProfile(t *testing.T) {
	p := testWant(true)
	if p.Name != "default" || p.Mode != profile.ModeServer || p.Server != "http://localhost:8420" || p.InsecureHTTP ||
		p.RootThumbprint != thumbA || p.Installation != "deploy-default" {
		t.Fatalf("%+v", p)
	}
	if o := p.OIDC; o == nil || o.Issuer != "http://localhost:5556/dex" || o.ClientID != "agentmesh-deploy" || o.RedirectPort != 8765 ||
		strings.Join(o.Scopes, " ") != "openid email offline_access" {
		t.Fatalf("%+v", p.OIDC)
	}
	if testWant(false).OIDC != nil {
		t.Fatal("oidc without a human")
	}
	for listen, insecure := range map[string]bool{"127.0.0.1": false, "::1": false, "192.0.2.7": true, "127.0.0.2": true} {
		got := wantProfile(options{Listen: listen, Port: 1}, thumbA, "deploy-x").InsecureHTTP
		if got != insecure {
			t.Errorf("%s: insecure_http %v, want %v", listen, got, insecure)
		}
	}
}

func TestProfileWritten(t *testing.T) {
	dir := t.TempDir()
	line, notice, err := reconcileProfile(dir, testWant(false))
	if err != nil || notice != "" || !strings.Contains(line, "written") {
		t.Fatalf("%q %q %v", line, notice, err)
	}
	cfg, err := profile.Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Profiles["default"]
	if got.Server != "http://localhost:8420" || got.RootThumbprint != thumbA || got.Mode != profile.ModeServer {
		t.Fatalf("%+v", got)
	}
	if runtime.GOOS != "windows" {
		st, _ := os.Stat(filepath.Join(dir, "config.json"))
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v", st.Mode())
		}
	}
}

func TestProfileUnchanged(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := reconcileProfile(dir, testWant(true)); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	line, notice, err := reconcileProfile(dir, testWant(true))
	after, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil || line != "" || notice != "" || !bytes.Equal(before, after) {
		t.Fatalf("%q %q %v", line, notice, err)
	}
}

func TestProfileKeepsOtherMembers(t *testing.T) {
	dir := t.TempDir()
	p := writeConfig(t, dir, `{"profiles":{"default":{"mode":"server","server":"http://localhost:8420","identity":"me","root_thumbprint":"`+thumbA+`"},
"other":{"mode":"local"}},"tui":{"rail_width":30}}`)
	line, _, err := reconcileProfile(dir, testWant(true))
	if err != nil || !strings.Contains(line, "oidc set to http://localhost:5556/dex") {
		t.Fatalf("%q %v", line, err)
	}
	cfg, err := profile.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Profiles["default"].Identity != "me" || cfg.Profiles["default"].OIDC == nil || cfg.Profiles["other"].Mode != profile.ModeLocal || cfg.TUI == nil {
		t.Fatalf("%+v", cfg)
	}
}

func TestProfileOIDCAdded(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := reconcileProfile(dir, testWant(false)); err != nil {
		t.Fatal(err)
	}
	line, notice, err := reconcileProfile(dir, testWant(true))
	if err != nil || notice != "" || !strings.Contains(line, "oidc set to") {
		t.Fatalf("%q %q %v", line, notice, err)
	}
	cfg, _ := profile.Load(filepath.Join(dir, "config.json"))
	if cfg.Profiles["default"].OIDC == nil {
		t.Fatal("no oidc")
	}
	// A different oidc is replaced, and a want without oidc leaves it alone.
	w := testWant(true)
	w.OIDC.Issuer = "http://localhost:6000/dex"
	if line, _, err = reconcileProfile(dir, w); err != nil || !strings.Contains(line, "6000") {
		t.Fatalf("%q %v", line, err)
	}
	if line, notice, err = reconcileProfile(dir, testWant(false)); err != nil || line != "" || notice != "" {
		t.Fatalf("%q %q %v", line, notice, err)
	}
}

// Review Focus 1.
func TestProfileRootMismatch(t *testing.T) {
	dir := t.TempDir()
	p := writeConfig(t, dir, `{"profiles":{"default":{"mode":"server","server":"http://localhost:8420","root_thumbprint":"`+thumbB+`"}}}`)
	before, _ := os.ReadFile(p)
	line, notice, err := reconcileProfile(dir, testWant(true))
	after, _ := os.ReadFile(p)
	if err != nil || line != "" || !bytes.Equal(before, after) {
		t.Fatalf("%q %v", line, err)
	}
	for _, w := range []string{thumbA, thumbB, `"root_thumbprint"`, "agentmesh register -accept-new-root", "agentmesh login -accept-new-root", p} {
		if !strings.Contains(notice, w) {
			t.Errorf("notice lacks %q: %s", w, notice)
		}
	}
	if strings.Contains(notice, "\n") {
		t.Errorf("notice is not one line: %q", notice)
	}
}

func TestProfileLocalModeLeftAlone(t *testing.T) {
	dir := t.TempDir()
	p := writeConfig(t, dir, `{"profiles":{"default":{"mode":"local"}}}`)
	before, _ := os.ReadFile(p)
	line, notice, err := reconcileProfile(dir, testWant(true))
	after, _ := os.ReadFile(p)
	if err != nil || line != "" || !bytes.Equal(before, after) ||
		!strings.Contains(notice, "local-mode") || !strings.Contains(notice, "agentmesh register -profile NAME -server http://localhost:8420 -root-thumbprint "+thumbA+" -installation deploy-default") {
		t.Fatalf("%q %v", notice, err)
	}
}

func TestProfileOtherServerLeftAlone(t *testing.T) {
	dir := t.TempDir()
	p := writeConfig(t, dir, `{"profiles":{"default":{"mode":"server","server":"https://bus.example.org","root_thumbprint":"`+thumbA+`"}}}`)
	before, _ := os.ReadFile(p)
	line, notice, err := reconcileProfile(dir, testWant(true))
	after, _ := os.ReadFile(p)
	if err != nil || line != "" || !bytes.Equal(before, after) || !strings.Contains(notice, "a profile for https://bus.example.org;") {
		t.Fatalf("%q %v", notice, err)
	}
}

func TestProfileBrokenConfig(t *testing.T) {
	dir := t.TempDir()
	p := writeConfig(t, dir, "{")
	_, _, err := reconcileProfile(dir, testWant(false))
	if err == nil || !strings.Contains(err.Error(), p) {
		t.Fatalf("%v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != "{" {
		t.Fatalf("file changed: %q", b)
	}
}

// An entry that pins no root matches: nothing to write for the root, oidc is added.
func TestProfileNoRootPinned(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, dir, `{"profiles":{"default":{"mode":"server","server":"http://localhost:8420"}}}`)
	line, notice, err := reconcileProfile(dir, testWant(true))
	if err != nil || notice != "" || !strings.Contains(line, "oidc set to") {
		t.Fatalf("%q %q %v", line, notice, err)
	}
	cfg, _ := profile.Load(filepath.Join(dir, "config.json"))
	if cfg.Profiles["default"].RootThumbprint != "" {
		t.Fatal("root pinned by up")
	}
}

func TestRegisterCommandVariants(t *testing.T) {
	loop := registerCommand(testWant(false))
	if strings.Contains(loop, "-insecure-http") || strings.Contains(loop, "enrollment") || strings.Contains(loop, "oidc") {
		t.Fatalf("loopback, no human: %q", loop)
	}
	human := registerCommand(testWant(true))
	for _, w := range []string{`"oidc" member`, `"client_id":"` + dexClientID + `"`, `"redirect_port":8765`, `"scopes":["openid","email","offline_access"]`, "5556"} {
		if !strings.Contains(human, w) {
			t.Errorf("human: %q lacks %q", human, w)
		}
	}
	o := options{Listen: "192.0.2.7", Port: 8420, Human: "person@example.com", DexPort: 5556}
	off := registerCommand(wantProfile(o, thumbA, "deploy-default"))
	for _, w := range []string{"-server http://192.0.2.7:8420", " -insecure-http", "-enrollment-token TOKEN", "admin enrollment create -identity NAME"} {
		if !strings.Contains(off, w) {
			t.Errorf("off loopback: %q lacks %q", off, w)
		}
	}
}
