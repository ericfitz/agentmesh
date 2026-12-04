package mcpcli

import (
	"path/filepath"
	"testing"
)

func testEnviron(t *testing.T) (environ []string, configDir string) {
	t.Helper()
	root := t.TempDir()
	configDir = filepath.Join(root, "config")
	return []string{"HOME=" + root, "AGENTMESH_CONFIG_DIR=" + configDir, "AGENTMESH_DATA_DIR=" + filepath.Join(root, "data")}, configDir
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
