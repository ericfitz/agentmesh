package wire_test

import (
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/wire"
)

// load writes a minimal valid file plus extra lines and loads it.
func load(t *testing.T, extra string) config.Config {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "PG") {
			t.Setenv(name, "")
			_ = os.Unsetenv(name)
		}
	}
	dir := t.TempDir()
	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte("pw-for-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "server.yaml")
	body := "db_engine: postgres\ndb_connect: \"host=db.example.com port=5432 dbname=x sslmode=verify-full\"\n" +
		"db_user: app\ndb_password_file: " + pw + "\ndb_owner: owner1\n" + extra
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRule_identity_10_DefaultNotLocal(t *testing.T) {
	for _, r := range []struct{ name, extra, want string }{
		{"alone", "", "open"},
		{"public https origin", "public_base_url: https://mesh.example\n", "enrollment"},
		{"trusted proxies", "trusted_proxies: [10.0.0.0/8]\n", "enrollment"},
		{"loopback origin", "public_base_url: http://127.0.0.1:8420\n", "open"},
	} {
		for _, configured := range []string{"", "open"} {
			extra := "listen: 127.0.0.1:8420\n" + r.extra
			want := r.want
			if configured != "" {
				extra += "registration: " + strconv.Quote(configured) + "\n"
				want = configured
			}
			app, err := wire.Build(load(t, extra), nil, slog.New(slog.DiscardHandler), nil)
			if err != nil {
				t.Fatalf("%s: %v", r.name, err)
			}
			if app.Settings.Registration != want {
				t.Errorf("%s (configured %q): kit.Settings.Registration = %q, want %q", r.name, configured, app.Settings.Registration, want)
			}
		}
	}
}

func TestBuild_Issuer(t *testing.T) {
	app, err := wire.Build(load(t, "listen: 127.0.0.1:8420\n"), nil, slog.New(slog.DiscardHandler), nil)
	if err != nil || app.Settings.Issuer != "http://127.0.0.1:8420" {
		t.Errorf("loopback: %q, %v", app.Settings.Issuer, err)
	}
	app, err = wire.Build(load(t, "listen: 127.0.0.1:8420\npublic_base_url: https://mesh.example/\n"), nil, slog.New(slog.DiscardHandler), nil)
	if err != nil || app.Settings.Issuer != "https://mesh.example" {
		t.Errorf("public_base_url: %q, %v", app.Settings.Issuer, err)
	}
	// identity-29: with no public_base_url on a listener that is not plain loopback HTTP, the start fails naming the key.
	if _, err := wire.Build(load(t, "listen: 0.0.0.0:8420\n"), nil, slog.New(slog.DiscardHandler), nil); err == nil || !strings.Contains(err.Error(), "public_base_url") {
		t.Errorf("0.0.0.0 with no public_base_url: %v", err)
	}
}
