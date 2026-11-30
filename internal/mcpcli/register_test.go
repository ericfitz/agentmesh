package mcpcli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/auth/keys"
	"github.com/ericfitz/agentmesh/internal/fileacl"
	"github.com/ericfitz/agentmesh/internal/pki"
	"github.com/ericfitz/agentmesh/internal/profile"
)

func testEnviron(t *testing.T) (environ []string, configDir string) {
	t.Helper()
	root := t.TempDir()
	configDir = filepath.Join(root, "config")
	return []string{"HOME=" + root, "AGENTMESH_CONFIG_DIR=" + configDir, "AGENTMESH_DATA_DIR=" + filepath.Join(root, "data")}, configDir
}

// The token never reaches stdout or stderr (plan Review Focus 2).
func TestRegisterTokenNeverEchoed(t *testing.T) {
	base := startServer(t, "-registration", "enrollment")
	environ, _ := testEnviron(t)

	code, out, errs := run([]string{"register", "-server", base, "-identity", "pat"}, environ)
	if code != 1 || !strings.Contains(errs, "forbidden") || !strings.Contains(errs, "requires an enrollment token") || out != "" {
		t.Errorf("no token: code %d, stdout %q, stderr %q", code, out, errs)
	}

	token := "abe_" + strings.Repeat("A", 43)
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errs = run([]string{"register", "-server", base, "-identity", "pat", "-enrollment-token-file", file}, environ)
	if code != 1 || !strings.Contains(errs, "forbidden: enrollment token is invalid") {
		t.Errorf("wrong token: code %d, stderr %q", code, errs)
	}
	for name, s := range map[string]string{"stdout": out, "stderr": errs} {
		if strings.Contains(s, token) || strings.Contains(s, strings.Repeat("A", 43)) {
			t.Errorf("%s contains the token: %q", name, s)
		}
	}

	// The variable and the flag take the same path.
	code, out, errs = run([]string{"register", "-server", base, "-identity", "pat", "-enrollment-token", token}, environ)
	if code != 1 || strings.Contains(out+errs, token) {
		t.Errorf("flag token: code %d, output %q %q", code, out, errs)
	}
	code, out, errs = run([]string{"register", "-server", base, "-identity", "pat"}, append(environ, "AGENTMESH_ENROLLMENT_TOKEN="+token))
	if code != 1 || strings.Contains(out+errs, token) {
		t.Errorf("variable token: code %d, output %q %q", code, out, errs)
	}
	// An unreachable server leaks nothing either.
	code, out, errs = run([]string{"register", "-profile", "unreach", "-server", "http://127.0.0.1:1", "-identity", "pat", "-enrollment-token", token}, environ)
	if code != 1 || strings.Contains(out+errs, token) {
		t.Errorf("unreachable: code %d, output %q %q", code, out, errs)
	}
}

func TestRegisterUsageErrors(t *testing.T) {
	environ, _ := testEnviron(t)
	cases := map[string][]string{
		"both token flags": {"register", "-server", "http://127.0.0.1:1", "-identity", "pat", "-enrollment-token", "a", "-enrollment-token-file", "b"},
		"bad algorithm":    {"register", "-server", "http://127.0.0.1:1", "-identity", "pat", "-algorithm", "RS256"},
		"positional":       {"register", "extra"},
		"bad token file":   {"register", "-server", "http://127.0.0.1:1", "-identity", "pat", "-enrollment-token-file", filepath.Join(t.TempDir(), "nope")},
	}
	for name, args := range cases {
		if code, out, errs := run(args, environ); code != 2 || out != "" || errs == "" {
			t.Errorf("%s: code %d, stdout %q, stderr %q", name, code, out, errs)
		}
	}
}

func TestRegisterCredentialAndRerun(t *testing.T) {
	base := startServer(t)
	environ, configDir := testEnviron(t)
	s, err := keys.Generate(keys.EdDSA)
	if err != nil {
		t.Fatal(err)
	}
	pemb, err := keys.EncodePrivatePEM(s)
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(t.TempDir(), "agent-key.pem")
	if err := keys.WriteFile(key, pemb); err != nil {
		t.Fatal(err)
	}
	if err := fileacl.OwnerOnly(key); err != nil { // Ruling 12
		t.Fatal(err)
	}
	args := []string{"register", "-server", base, "-identity", "pat", "-credential", key}
	code, out, errs := run(args, environ)
	if code != 0 || out != "registered pat at "+base+" (created)\n" || noPin(errs) != "" {
		t.Fatalf("first run: code %d, stdout %q, stderr %q", code, out, errs)
	}
	code, out, errs = run(args, environ)
	if code != 0 || out != "registered pat at "+base+" (existing key)\n" || errs != "" {
		t.Fatalf("second run: code %d, stdout %q, stderr %q", code, out, errs)
	}
	// The confirmation that cannot be written is exit 1; the registration is
	// idempotent, so the rerun above is the recovery (issue #54).
	{
		var e bytes.Buffer
		if c := Main(context.Background(), args, environ, strings.NewReader(""), failWriter{}, &e); c != 1 || !strings.Contains(e.String(), "broken pipe") || !strings.Contains(e.String(), "registration completed") {
			t.Errorf("broken stdout: code %d, stderr %q", c, e.String())
		}
	}
	if _, err := os.Stat(filepath.Join(configDir, "credentials")); !os.IsNotExist(err) {
		t.Errorf("credentials directory exists (err %v): -credential writes no credential or pending file", err)
	}
}

// Decision 16: register refuses the OS login name and creates nothing.
func TestRegisterRefusesOSLoginName(t *testing.T) {
	prev := currentUser
	currentUser = func() (*user.User, error) { return &user.User{Username: "pat"}, nil }
	t.Cleanup(func() { currentUser = prev })
	t.Chdir(t.TempDir())
	base := startServer(t)
	environ, configDir := testEnviron(t)
	code, out, errs := run([]string{"register", "-server", base, "-identity", "pat"}, environ)
	if code != 1 || out != "" || !strings.Contains(errs, "is the OS login name") || !strings.Contains(errs, "agentmesh-mcponly register") {
		t.Errorf("code %d, stdout %q, stderr %q", code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(configDir, "credentials")); err == nil {
		t.Error("a credentials directory was created")
	}
	if code, out, errs = run([]string{"register", "-server", base, "-identity", "other"}, environ); code != 0 {
		t.Errorf("other name: code %d, stdout %q, stderr %q", code, out, errs)
	}
}

func TestRegisterWritesTrustMembers(t *testing.T) {
	base := startServer(t)
	thumb, inst := discoverTrust(t, base)
	environ, configDir := testEnviron(t)
	code, _, errs := run([]string{"register", "-server", base, "-identity", "pat", "-profile", "lab", "-insecure-http", "-root-thumbprint", thumb, "-installation", inst}, environ)
	if code != 0 {
		t.Fatalf("register: code %d, stderr %q", code, errs)
	}
	cfg, err := profile.Load(filepath.Join(configDir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if p := cfg.Profiles["lab"]; !p.InsecureHTTP || p.RootThumbprint != thumb || p.Installation != inst {
		t.Fatalf("profile %+v", p)
	}
	code, out, errs := run([]string{"register", "-server", "http://elsewhere:1", "-identity", "pat", "-profile", "other"}, environ)
	if code != 2 || out != "" || !strings.Contains(errs, "-insecure-http") {
		t.Fatalf("http without the switch: code %d, stdout %q, stderr %q", code, out, errs)
	}
}

// discoverTrust reads the root thumbprint and the installation name a server
// advertises, so a test can state them as the profile's expected values.
func discoverTrust(t *testing.T, base string) (thumb, installation string) {
	t.Helper()
	resp, err := http.Get(base + "/v1/discover")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var doc struct {
		Trust struct {
			Root         []byte `json:"root"`
			Installation string `json:"installation"`
		} `json:"trust"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	return pki.Thumbprint(doc.Trust.Root), doc.Trust.Installation
}
