package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/profile"
)

func TestConfigRepoCreatesProfile(t *testing.T) {
	e := newTestEnv(t)
	e.writeProfile(t, profile.Profile{Name: "default", Mode: profile.ModeServer, Server: "https://h:8443"})
	repo := filepath.Join(t.TempDir(), "lab-repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(repo, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	o := ConfigOptions{Home: e.Home, Cwd: sub, Environ: e.Environ}
	if err := Config(o, &out); err != nil {
		t.Fatalf("Config: %v\n%s", err, out.String())
	}
	body, err := os.ReadFile(filepath.Join(repo, ".local", "agentmesh.json"))
	if err != nil || strings.Join(strings.Fields(string(body)), "") != `{"profile":"lab-repo"}` {
		t.Fatalf("repo file = %q, %v", body, err)
	}
	cfg, err := profile.Load(filepath.Join(e.ConfigDir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := profile.Profile{Name: "lab-repo", Mode: profile.ModeServer, Server: "https://h:8443", Identity: "lab-repo"}
	if got := cfg.Profiles["lab-repo"]; got.Mode != want.Mode || got.Server != want.Server || got.Identity != want.Identity {
		t.Fatalf("profile = %+v, want %+v", got, want)
	}
	if d := cfg.Profiles["default"]; d.Server != "https://h:8443" {
		t.Fatalf("default changed: %+v", d)
	}
	if gi, _ := os.ReadFile(filepath.Join(repo, ".gitignore")); string(gi) != ".local/\n" {
		t.Fatalf(".gitignore = %q", gi)
	}
	if !strings.Contains(out.String(), "agentmesh register") {
		t.Fatalf("output must say to run agentmesh register:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(e.ConfigDir, "config.json.bak")); err != nil {
		t.Fatalf("editing an existing config.json must leave a backup: %v", err)
	}

	// A second run changes nothing, and does not ask for a registration once the
	// credential exists.
	before, _ := os.ReadFile(filepath.Join(e.ConfigDir, "config.json"))
	out.Reset()
	if err := Config(o, &out); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(e.ConfigDir, "config.json"))
	if !bytes.Equal(before, after) {
		t.Fatal("second run rewrote config.json")
	}
	if gi, _ := os.ReadFile(filepath.Join(repo, ".gitignore")); string(gi) != ".local/\n" {
		t.Fatalf("second run changed .gitignore: %q", gi)
	}
	if !strings.Contains(out.String(), "left unchanged") {
		t.Fatalf("an existing profile is left unchanged:\n%s", out.String())
	}

	// An existing profile is not modified even when -identity disagrees.
	out.Reset()
	o2 := o
	o2.Identity = "someone-else"
	if err := Config(o2, &out); err != nil {
		t.Fatal(err)
	}
	cfg, _ = profile.Load(filepath.Join(e.ConfigDir, "config.json"))
	if cfg.Profiles["lab-repo"].Identity != "lab-repo" {
		t.Fatalf("identity changed: %+v", cfg.Profiles["lab-repo"])
	}

	// -profile selects another profile and rewrites the repo file.
	out.Reset()
	o3 := o
	o3.Profile = "x"
	if err := Config(o3, &out); err != nil {
		t.Fatal(err)
	}
	body, _ = os.ReadFile(filepath.Join(repo, ".local", "agentmesh.json"))
	if !strings.Contains(string(body), `"x"`) {
		t.Fatalf("repo file = %q", body)
	}
	cfg, _ = profile.Load(filepath.Join(e.ConfigDir, "config.json"))
	if p, ok := cfg.Profiles["x"]; !ok || p.Identity != "lab-repo" || p.Server != "https://h:8443" {
		t.Fatalf("profile x = %+v", p)
	}
}

func TestConfigRepoNeedsAValidIdentity(t *testing.T) {
	e := newTestEnv(t)
	// A repository name that is a valid directory name but not a valid
	// identity (NameRule allows 128 bytes).
	repo := filepath.Join(t.TempDir(), strings.Repeat("a", 129))
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Skipf("cannot create a 129-byte directory name here: %v", err)
	}
	var out bytes.Buffer
	o := ConfigOptions{Home: e.Home, Cwd: repo, Environ: e.Environ, Profile: "p1"}
	err := Config(o, &out)
	if err == nil || !strings.Contains(err.Error(), "-identity") {
		t.Fatalf("err = %v, want one naming -identity", err)
	}
	if _, statErr := os.Stat(filepath.Join(repo, ".local")); !os.IsNotExist(statErr) {
		t.Fatalf("a refused init wrote .local: %v", statErr)
	}
	cfg, _ := profile.Load(filepath.Join(e.ConfigDir, "config.json"))
	if _, ok := cfg.Profiles["p1"]; ok {
		t.Fatal("a refused init added the profile")
	}
	o.Identity = "good"
	if err := Config(o, &out); err != nil {
		t.Fatalf("with -identity: %v", err)
	}
	cfg, _ = profile.Load(filepath.Join(e.ConfigDir, "config.json"))
	if cfg.Profiles["p1"].Identity != "good" {
		t.Fatalf("profile = %+v", cfg.Profiles["p1"])
	}
	// A bad -identity is refused too.
	o.Profile, o.Identity = "p2", "a/b"
	if err := Config(o, &out); err == nil || !strings.Contains(err.Error(), "-identity") {
		t.Fatalf("err = %v", err)
	}
	// A repository name that cannot be a profile name needs -profile.
	repo2 := filepath.Join(t.TempDir(), strings.Repeat("b", 129))
	if err := os.MkdirAll(filepath.Join(repo2, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	o.Cwd, o.Profile, o.Identity = repo2, "", "good"
	if err := Config(o, &out); err == nil || !strings.Contains(err.Error(), "-profile") {
		t.Fatalf("err = %v, want one naming -profile", err)
	}
}

func TestConfigRepoLocalDefault(t *testing.T) {
	e := newTestEnv(t)
	if err := os.Remove(filepath.Join(e.ConfigDir, "config.json")); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(t.TempDir(), "lab-repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("node_modules"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Config(ConfigOptions{Home: e.Home, Cwd: repo, Environ: e.Environ}, &out); err != nil {
		t.Fatalf("Config: %v", err)
	}
	cfg, err := profile.Load(filepath.Join(e.ConfigDir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if p := cfg.Profiles["lab-repo"]; p.Mode != profile.ModeLocal || p.Identity != "lab-repo" || p.Server != "" {
		t.Fatalf("profile = %+v", p)
	}
	if gi, _ := os.ReadFile(filepath.Join(repo, ".gitignore")); string(gi) != "node_modules\n.local/\n" {
		t.Fatalf(".gitignore = %q", gi)
	}
	if strings.Contains(out.String(), "agentmesh register") {
		t.Fatalf("a local profile needs no registration:\n%s", out.String())
	}
}

func TestConfigRepoDryRunWritesNothing(t *testing.T) {
	e := newTestEnv(t)
	repo := filepath.Join(t.TempDir(), "lab-repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(e.ConfigDir, "config.json"))
	var out bytes.Buffer
	if err := Config(ConfigOptions{DryRun: true, Home: e.Home, Cwd: repo, Environ: e.Environ}, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".local")); !os.IsNotExist(err) {
		t.Fatalf("dry run wrote .local: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".gitignore")); !os.IsNotExist(err) {
		t.Fatalf("dry run wrote .gitignore: %v", err)
	}
	after, _ := os.ReadFile(filepath.Join(e.ConfigDir, "config.json"))
	if !bytes.Equal(before, after) {
		t.Fatal("dry run changed config.json")
	}
	if !strings.Contains(out.String(), "would add profile lab-repo") {
		t.Fatalf("output:\n%s", out.String())
	}
}

func TestConfigOutsideRepositoryIsUsage(t *testing.T) {
	e := newTestEnv(t)
	dir := t.TempDir()
	t.Chdir(dir)
	var out, errb bytes.Buffer
	if code := RunConfig(t.Context(), nil, e.Environ, nil, &out, &errb); code != 2 || !strings.Contains(errb.String(), "agentmesh install") {
		t.Fatalf("code = %d, stderr %q", code, errb.String())
	}
	err := Config(ConfigOptions{Home: e.Home, Cwd: dir, Environ: e.Environ}, &out)
	var ue *usageError
	if !errors.As(err, &ue) {
		t.Fatalf("err = %v, want *usageError", err)
	}
}

// removeRepo makes a git repository named name and configures it.
func removeRepo(t *testing.T, e *testEnv, name string) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), name)
	mkRepo(t, repo)
	var out bytes.Buffer
	if err := Config(ConfigOptions{Home: e.Home, Cwd: repo, Environ: e.Environ}, &out); err != nil {
		t.Fatalf("Config: %v\n%s", err, out.String())
	}
	return repo
}

func TestConfigRemoveReversesConfig(t *testing.T) {
	e := newTestEnv(t)
	repo := removeRepo(t, e, "lab-repo")
	cfgPath := filepath.Join(e.ConfigDir, "config.json")
	before, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Config(ConfigOptions{Remove: true, Home: e.Home, Cwd: repo, Environ: e.Environ}, &out); err != nil {
		t.Fatalf("Config -remove: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(repo, ".local", "agentmesh.json")); !os.IsNotExist(err) {
		t.Fatalf("repo file still present: %v", err)
	}
	cfg, err := profile.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Profiles["lab-repo"]; ok {
		t.Fatal("profile lab-repo still in config.json")
	}
	bak, err := os.ReadFile(cfgPath + ".bak")
	if err != nil || !bytes.Equal(bak, before) {
		t.Fatalf("config.json.bak = %q, %v; want the pre-removal file", bak, err)
	}
	if gi, _ := os.ReadFile(filepath.Join(repo, ".gitignore")); !strings.Contains(string(gi), ".local/") {
		t.Fatalf(".gitignore = %q", gi)
	}
	if want := "other repositories that select profile lab-repo will no longer resolve it (restore from " + cfgPath + ".bak)"; !strings.Contains(out.String(), want) {
		t.Fatalf("output must warn %q:\n%s", want, out.String())
	}
	if !strings.Contains(out.String(), ".gitignore") {
		t.Fatalf("output must say the .gitignore line stays:\n%s", out.String())
	}
}

func TestConfigRemoveKeepsDefault(t *testing.T) {
	e := newTestEnv(t)
	repo := filepath.Join(t.TempDir(), "r")
	mkRepo(t, repo)
	if err := os.MkdirAll(filepath.Join(repo, ".local"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".local", "agentmesh.json"), []byte(`{"profile":"default"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Config(ConfigOptions{Remove: true, Home: e.Home, Cwd: repo, Environ: e.Environ}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(repo, ".local", "agentmesh.json")); !os.IsNotExist(err) {
		t.Fatalf("repo file still present: %v", err)
	}
	cfg, err := profile.Load(filepath.Join(e.ConfigDir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Profiles["default"]; !ok {
		t.Fatal("default profile was removed")
	}
}

func TestConfigRemoveTwiceIsNoop(t *testing.T) {
	e := newTestEnv(t)
	repo := removeRepo(t, e, "lab-repo")
	o := ConfigOptions{Remove: true, Home: e.Home, Cwd: repo, Environ: e.Environ}
	var out bytes.Buffer
	if err := Config(o, &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := Config(o, &out); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if !strings.Contains(out.String(), "nothing to remove") {
		t.Fatalf("output:\n%s", out.String())
	}
	var eb bytes.Buffer
	t.Chdir(repo)
	if code := RunConfig(t.Context(), []string{"-remove"}, e.Environ, nil, &out, &eb); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, eb.String())
	}
}

func TestConfigRemoveDryRun(t *testing.T) {
	e := newTestEnv(t)
	repo := removeRepo(t, e, "lab-repo")
	cfgPath := filepath.Join(e.ConfigDir, "config.json")
	before, _ := os.ReadFile(cfgPath)
	_ = os.Remove(cfgPath + ".bak")
	var out bytes.Buffer
	if err := Config(ConfigOptions{Remove: true, DryRun: true, Home: e.Home, Cwd: repo, Environ: e.Environ}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "would remove") || !strings.Contains(out.String(), "other repositories that select profile lab-repo") {
		t.Fatalf("output:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(repo, ".local", "agentmesh.json")); err != nil {
		t.Fatalf("dry run removed the repo file: %v", err)
	}
	if after, _ := os.ReadFile(cfgPath); !bytes.Equal(before, after) {
		t.Fatal("dry run changed config.json")
	}
	if _, err := os.Stat(cfgPath + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("dry run wrote a backup: %v", err)
	}
}

func TestConfigRemoveRefusesProfileFlags(t *testing.T) {
	e := newTestEnv(t)
	repo := removeRepo(t, e, "lab-repo")
	cfgPath := filepath.Join(e.ConfigDir, "config.json")
	_ = os.Remove(cfgPath + ".bak") // config's own backup
	before, _ := os.ReadFile(cfgPath)
	t.Chdir(repo)
	for _, args := range [][]string{{"-remove", "-profile", "x"}, {"-remove", "-identity", "y"}} {
		var out, eb bytes.Buffer
		code := RunConfig(t.Context(), args, e.Environ, nil, &out, &eb)
		if code != 2 || !strings.Contains(eb.String(), "-remove acts on the profile the repository selects; it takes neither -profile nor -identity") {
			t.Fatalf("%v: exit %d, stderr %q", args, code, eb.String())
		}
		if out.Len() != 0 {
			t.Errorf("%v: output on stdout: %q", args, out.String())
		}
		if _, err := os.Stat(filepath.Join(repo, ".local", "agentmesh.json")); err != nil {
			t.Errorf("%v: repository file removed: %v", args, err)
		}
		if after, _ := os.ReadFile(cfgPath); !bytes.Equal(before, after) {
			t.Errorf("%v: config.json changed", args)
		}
		if _, err := os.Stat(cfgPath + ".bak"); !os.IsNotExist(err) {
			t.Errorf("%v: a backup was written: %v", args, err)
		}
	}
}

// A profile chosen with -profile may be shared by several repositories; -remove
// deletes only the profile named like this repository (what config creates
// without -profile) and otherwise keeps it (Eric, 2026-11-22).
func TestConfigRemoveKeepsProfileOfAnotherName(t *testing.T) {
	e := newTestEnv(t)
	repo := filepath.Join(t.TempDir(), "lab-repo")
	mkRepo(t, repo)
	var out bytes.Buffer
	if err := Config(ConfigOptions{Profile: "shared", Home: e.Home, Cwd: repo, Environ: e.Environ}, &out); err != nil {
		t.Fatalf("Config: %v\n%s", err, out.String())
	}
	cfgPath := filepath.Join(e.ConfigDir, "config.json")
	before, _ := os.ReadFile(cfgPath)
	_ = os.Remove(cfgPath + ".bak")
	out.Reset()
	if err := Config(ConfigOptions{Remove: true, Home: e.Home, Cwd: repo, Environ: e.Environ}, &out); err != nil {
		t.Fatalf("Config -remove: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(repo, ".local", "agentmesh.json")); !os.IsNotExist(err) {
		t.Errorf("repo file still present: %v", err)
	}
	if after, _ := os.ReadFile(cfgPath); !bytes.Equal(before, after) {
		t.Errorf("config.json changed:\n%s", after)
	}
	if _, err := os.Stat(cfgPath + ".bak"); !os.IsNotExist(err) {
		t.Errorf("a backup was written: %v", err)
	}
	cfg, err := profile.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Profiles["shared"]; !ok {
		t.Error("profile shared was removed")
	}
	if want := "profile shared is kept in " + cfgPath + ": it is not named like this repository (lab-repo)"; !strings.Contains(out.String(), want) {
		t.Errorf("output must say %q:\n%s", want, out.String())
	}
}

func TestConfigRemoveKeepsProfileOfAnotherNameDryRun(t *testing.T) {
	e := newTestEnv(t)
	repo := filepath.Join(t.TempDir(), "lab-repo")
	mkRepo(t, repo)
	var out bytes.Buffer
	if err := Config(ConfigOptions{Profile: "shared", Home: e.Home, Cwd: repo, Environ: e.Environ}, &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := Config(ConfigOptions{Remove: true, DryRun: true, Home: e.Home, Cwd: repo, Environ: e.Environ}, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "would remove profile") || !strings.Contains(out.String(), "is kept in") {
		t.Errorf("output:\n%s", out.String())
	}
}

// config -remove after a failed or partial earlier run: the repository file
// names a profile config.json no longer has.
func TestConfigRemoveUndefinedProfile(t *testing.T) {
	e := newTestEnv(t)
	repo := removeRepo(t, e, "lab-repo")
	cfgPath := filepath.Join(e.ConfigDir, "config.json")
	cfg, err := profile.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	delete(cfg.Profiles, "lab-repo")
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(cfgPath + ".bak")
	before, _ := os.ReadFile(cfgPath)
	var out bytes.Buffer
	if err := Config(ConfigOptions{Remove: true, Home: e.Home, Cwd: repo, Environ: e.Environ}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if want := "profile lab-repo is not defined in " + cfgPath + "; nothing to remove there"; !strings.Contains(out.String(), want) {
		t.Errorf("output must say %q:\n%s", want, out.String())
	}
	if after, _ := os.ReadFile(cfgPath); !bytes.Equal(before, after) {
		t.Error("config.json changed")
	}
	if _, err := os.Stat(cfgPath + ".bak"); !os.IsNotExist(err) {
		t.Errorf("a backup was written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".local", "agentmesh.json")); !os.IsNotExist(err) {
		t.Errorf("repo file still present: %v", err)
	}
}

func TestConfigRemoveKeepsCredentials(t *testing.T) {
	e := newTestEnv(t)
	e.writeProfile(t, profile.Profile{Name: "default", Mode: profile.ModeServer, Server: "https://h:8443"})
	repo := removeRepo(t, e, "lab-repo")
	credDir := profile.CredentialDir(e.ConfigDir, "lab-repo")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "lab-repo"), []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Config(ConfigOptions{Remove: true, Home: e.Home, Cwd: repo, Environ: e.Environ}, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(credDir); err != nil {
		t.Fatalf("credential directory removed: %v", err)
	}
	if !strings.Contains(out.String(), "agentmesh uninstall -purge") {
		t.Fatalf("output must mention agentmesh uninstall -purge:\n%s", out.String())
	}
}
