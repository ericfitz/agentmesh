package cli

// These tests uninstall only under temp dirs: Home, the config directory and
// the data directory are always newTestEnv's, never the real ones.

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// uninstFixture is a temp home with the three harness directories, user
// content of its own, and fake harness CLIs that record their argv.
type uninstFixture struct {
	e        *testEnv
	calls    []string
	removeEr error // returned by a fake "mcp remove"
}

const uninstUserSettings = `{
  "theme": "dark",
  "hooks": {
    "Stop": [{"hooks": [{"type": "command", "command": "my-script --flag"}]}],
    "PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "lint.sh && echo ok > /dev/null"}]}]
  }
}
`

func newUninstFixture(t *testing.T) *uninstFixture {
	t.Helper()
	f := &uninstFixture{e: newTestEnv(t)}
	for _, d := range []string{".claude", ".codex", ".grok"} {
		if err := os.MkdirAll(filepath.Join(f.e.Home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.put(t, ".claude/settings.json", uninstUserSettings)
	f.put(t, ".grok/hooks/agentbus.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"agentbus stop-hook"}]}]}}`)
	f.put(t, ".grok/rules/agentbus.md", "# agentbus\n")
	f.put(t, ".agents/skills/using-agentbus/SKILL.md", "agentbus skill\n")
	return f
}

func (f *uninstFixture) put(t *testing.T, rel, body string) {
	t.Helper()
	p := filepath.Join(f.e.Home, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *uninstFixture) path(rel string) string {
	return filepath.Join(f.e.Home, filepath.FromSlash(rel))
}

func (f *uninstFixture) opts() InstallOptions {
	return InstallOptions{
		Home: f.e.Home, Environ: f.e.Environ, OS: "linux",
		LookPath:   func(n string) (string, error) { return "/fake/" + n, nil },
		Executable: func() (string, error) { return "/fake/bin/agentmesh", nil },
		Run: func(n string, a ...string) error {
			f.calls = append(f.calls, n+" "+strings.Join(a, " "))
			if len(a) > 1 && a[1] == "remove" {
				return f.removeEr
			}
			return nil
		},
	}
}

func (f *uninstFixture) install(t *testing.T) {
	t.Helper()
	var out bytes.Buffer
	if err := Install(f.opts(), &out); err != nil {
		t.Fatalf("Install: %v\n%s", err, out.String())
	}
	f.calls = nil
}

func (f *uninstFixture) uninstall(t *testing.T, purge, dry bool) (string, error) {
	t.Helper()
	o := f.opts()
	o.DryRun = dry
	var out bytes.Buffer
	err := Uninstall(UninstallOptions{InstallOptions: o, Purge: purge, Stdin: strings.NewReader("yes\n"), Procs: newFakeTable()}, &out)
	return out.String(), err
}

func uninstJSON(t *testing.T, body string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("%v in %s", err, body)
	}
	return v
}

func uninstSnapshot(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, r := range roots {
		_ = filepath.Walk(r, func(p string, fi os.FileInfo, err error) error {
			if err == nil && !fi.IsDir() {
				b, _ := os.ReadFile(p)
				m[p] = string(b)
			}
			return nil
		})
	}
	return m
}

func uninstAbsent(t *testing.T, f *uninstFixture, rels ...string) {
	t.Helper()
	for _, r := range rels {
		if _, err := os.Lstat(f.path(r)); !os.IsNotExist(err) {
			t.Errorf("%s still exists (err %v)", r, err)
		}
	}
}

var uninstAgentmeshFiles = []string{
	".claude/skills/using-agentmesh", ".agents/skills/using-agentmesh", ".grok/skills/using-agentmesh",
	".codex/prompts/agentmesh.md", ".grok/commands/agentmesh.md", ".grok/rules/agentmesh.md",
	".grok/hooks/agentmesh.json",
}

func TestUninstallReversesInstall(t *testing.T) {
	f := newUninstFixture(t)
	f.install(t)
	out, err := f.uninstall(t, false, false)
	if err != nil {
		t.Fatalf("Uninstall: %v\n%s", err, out)
	}
	want := []string{"claude mcp remove -s user agentmesh", "codex mcp remove agentmesh", "grok mcp remove --scope user agentmesh"}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls = %q, want %q", f.calls, want)
	}
	uninstAbsent(t, f, uninstAgentmeshFiles...)
	body, err := os.ReadFile(f.path(".claude/settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(uninstJSON(t, string(body)), uninstJSON(t, uninstUserSettings)) {
		t.Errorf("settings.json differs from the user's original:\n%s", body)
	}
	// install created these; once empty they go, and no .bak is left of them.
	uninstAbsent(t, f, ".codex/hooks.json", ".codex/hooks.json.bak", ".codex/prompts", ".grok/commands", ".claude/skills", ".grok/skills")
	for _, rel := range []string{".grok/hooks", ".grok/rules", ".agents/skills"} {
		if _, err := os.Stat(f.path(rel)); err != nil {
			t.Errorf("%s (holds user files) was removed: %v", rel, err)
		}
	}
	for rel, want := range map[string]string{
		".grok/hooks/agentbus.json":              `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"agentbus stop-hook"}]}]}}`,
		".grok/rules/agentbus.md":                "# agentbus\n",
		".agents/skills/using-agentbus/SKILL.md": "agentbus skill\n",
	} {
		if b, err := os.ReadFile(f.path(rel)); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want it untouched", rel, b, err)
		}
	}
	if !strings.Contains(out, "restart the harness") {
		t.Errorf("no restart line:\n%s", out)
	}
}

func TestUninstallKeepsSharedEntry(t *testing.T) {
	f := newUninstFixture(t)
	f.put(t, ".claude/settings.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"agentmesh stop-hook"},{"type":"command","command":"my-script"}]}]}}`)
	if out, err := f.uninstall(t, false, false); err != nil {
		t.Fatalf("Uninstall: %v\n%s", err, out)
	}
	body, err := os.ReadFile(f.path(".claude/settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"my-script"}]}]}}`
	if !reflect.DeepEqual(uninstJSON(t, string(body)), uninstJSON(t, want)) {
		t.Errorf("settings.json = %s, want %s", body, want)
	}
	if _, err := os.Stat(f.path(".claude/settings.json.bak")); err != nil {
		t.Errorf("no backup: %v", err)
	}
}

func TestUninstallTwiceAndAfterPartial(t *testing.T) {
	f := newUninstFixture(t)
	f.install(t)
	if err := os.RemoveAll(f.path(".claude/skills/using-agentmesh")); err != nil {
		t.Fatal(err)
	}
	out, err := f.uninstall(t, false, false)
	if err != nil {
		t.Fatalf("partial run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "not present "+f.path(".claude/skills/using-agentmesh")) {
		t.Errorf("partial run does not report the missing skill:\n%s", out)
	}
	uninstAbsent(t, f, uninstAgentmeshFiles...)
	body, _ := os.ReadFile(f.path(".claude/settings.json"))
	if strings.Contains(string(body), "agentmesh") {
		t.Errorf("hooks survived the partial run:\n%s", body)
	}
	before := uninstSnapshot(t, f.e.Home)
	out, err = f.uninstall(t, false, false)
	if err != nil {
		t.Fatalf("second run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "not present") {
		t.Errorf("second run does not say not present:\n%s", out)
	}
	if after := uninstSnapshot(t, f.e.Home); !reflect.DeepEqual(before, after) {
		t.Errorf("second run changed files")
	}
}

func TestUninstallMCPRemoveFails(t *testing.T) {
	f := newUninstFixture(t)
	f.install(t)
	f.removeEr = errors.New("no such server")
	out, err := f.uninstall(t, false, false)
	if err != nil {
		t.Fatalf("Uninstall: %v\n%s", err, out)
	}
	if !strings.Contains(out, "claude mcp remove -s user agentmesh: no such server (no entry, or remove it by hand: ") {
		t.Errorf("no warning:\n%s", out)
	}
	uninstAbsent(t, f, uninstAgentmeshFiles...)
}

func TestUninstallNoCLIPrintsSnippet(t *testing.T) {
	f := newUninstFixture(t)
	f.install(t)
	o := f.opts()
	o.LookPath = func(string) (string, error) { return "", errors.New("not found") }
	var out bytes.Buffer
	if err := Uninstall(UninstallOptions{InstallOptions: o}, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 0 || !strings.Contains(out.String(), "claude CLI not on PATH; remove this yourself") {
		t.Errorf("calls %q, output:\n%s", f.calls, out.String())
	}
	uninstAbsent(t, f, uninstAgentmeshFiles...)
}

func TestUninstallRefusesMalformedHooks(t *testing.T) {
	f := newUninstFixture(t)
	f.put(t, ".claude/settings.json", `{"hooks": []}`)
	o := f.opts()
	o.Harness = "claude"
	var out bytes.Buffer
	err := Uninstall(UninstallOptions{InstallOptions: o}, &out)
	if err == nil || !strings.Contains(err.Error(), "settings.json") || !strings.Contains(err.Error(), "not an object") {
		t.Fatalf("err = %v\n%s", err, out.String())
	}
	if b, _ := os.ReadFile(f.path(".claude/settings.json")); string(b) != `{"hooks": []}` {
		t.Errorf("file was changed: %q", b)
	}
}

// RunUninstall maps an Uninstall error to exit 1. The refusal used fails
// before any harness CLI runs (the real seams are never reached).
func TestRunUninstallMapsRefusalToExit1(t *testing.T) {
	f := newUninstFixture(t)
	env := append(append([]string{}, f.e.Environ...), "AGENTMESH_CONFIG_DIR="+f.e.Home)
	var out, errb bytes.Buffer
	code := RunUninstall(t.Context(), []string{"-purge"}, env, nil, &out, &errb)
	if code != 1 || !strings.Contains(errb.String(), "refusing -purge") {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
}

func TestUninstallPurge(t *testing.T) {
	f := newUninstFixture(t)
	f.install(t)
	markers := []string{filepath.Join(f.e.ConfigDir, "config.json.bak"), filepath.Join(f.e.DataDir, "agentmesh.sqlite")}
	for _, m := range markers {
		if err := os.WriteFile(m, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.uninstall(t, false, false); err != nil {
		t.Fatal(err)
	}
	for _, m := range markers {
		if _, err := os.Stat(m); err != nil {
			t.Errorf("without -purge %s was lost: %v", m, err)
		}
	}
	out, err := f.uninstall(t, true, false)
	if err != nil {
		t.Fatalf("purge: %v\n%s", err, out)
	}
	for _, d := range []string{f.e.ConfigDir, f.e.DataDir} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("%s still exists (%v)", d, err)
		}
	}
	if !strings.Contains(out, "server identities stay registered; an administrator removes them") {
		t.Errorf("no identities line:\n%s", out)
	}
}

func TestUninstallPurgeNoHarness(t *testing.T) {
	e := newTestEnv(t)
	o := InstallOptions{Home: e.Home, Environ: e.Environ, OS: "linux", Executable: func() (string, error) { return "/x/agentmesh", nil }}
	var out bytes.Buffer
	if err := Uninstall(UninstallOptions{InstallOptions: o, Purge: true, Stdin: strings.NewReader("yes\n"), Procs: newFakeTable()}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "no harness found") {
		t.Errorf("no message:\n%s", out.String())
	}
	if _, err := os.Stat(e.ConfigDir); !os.IsNotExist(err) {
		t.Errorf("config dir survived -purge: %v", err)
	}
}

func TestUninstallPurgeRefusesHome(t *testing.T) {
	for name, pick := range map[string]func(*testEnv) string{
		"home":        func(e *testEnv) string { return e.Home },
		"root":        func(*testEnv) string { return string(filepath.Separator) },
		"home parent": func(e *testEnv) string { return filepath.Dir(e.Home) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newUninstFixture(t)
			marker := filepath.Join(f.e.DataDir, "marker")
			if err := os.WriteFile(marker, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			bad := pick(f.e)
			o := f.opts()
			o.Environ = append(append([]string{}, f.e.Environ...), "AGENTMESH_CONFIG_DIR="+bad)
			var out bytes.Buffer
			err := Uninstall(UninstallOptions{InstallOptions: o, Purge: true, Stdin: strings.NewReader("yes\n"), Procs: newFakeTable()}, &out)
			if err == nil || !strings.Contains(err.Error(), bad) {
				t.Fatalf("err = %v, want a refusal naming %q", err, bad)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Errorf("data dir was deleted: %v", err)
			}
			if _, err := os.Stat(f.e.Home); err != nil {
				t.Errorf("home was deleted: %v", err)
			}
		})
	}
}

func TestUninstallPurgeRefusesSymlinkToHome(t *testing.T) {
	f := newUninstFixture(t)
	link := filepath.Join(filepath.Dir(f.e.Home), "link")
	if err := os.Symlink(f.e.Home, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if err := purgeTarget(link, f.e.Home); err == nil {
		t.Error("a symlink to home was accepted")
	}
	if err := purgeTarget(f.e.ConfigDir, f.e.Home); err != nil {
		t.Errorf("ordinary dir refused: %v", err)
	}
}

func TestUninstallDryRun(t *testing.T) {
	f := newUninstFixture(t)
	f.install(t)
	before := uninstSnapshot(t, filepath.Dir(f.e.Home))
	out, err := f.uninstall(t, true, true)
	if err != nil {
		t.Fatalf("Uninstall: %v\n%s", err, out)
	}
	if len(f.calls) != 0 {
		t.Errorf("harness CLI ran: %q", f.calls)
	}
	if after := uninstSnapshot(t, filepath.Dir(f.e.Home)); !reflect.DeepEqual(before, after) {
		t.Error("dry run changed files")
	}
	if !strings.Contains(out, "would") {
		t.Errorf("no 'would' in output:\n%s", out)
	}
}

func TestUninstallPrintsBinary(t *testing.T) {
	f := newUninstFixture(t)
	out, err := f.uninstall(t, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "delete the binary: /fake/bin/agentmesh") || strings.Contains(out, "user PATH") {
		t.Errorf("linux output:\n%s", out)
	}
	o := f.opts()
	o.OS = "windows"
	o.Executable = func() (string, error) { return `C:\Tools\agentmesh.exe`, nil }
	var wout bytes.Buffer
	if err := Uninstall(UninstallOptions{InstallOptions: o}, &wout); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(wout.String(), `delete the binary: C:\Tools\agentmesh.exe`) || strings.Contains(wout.String(), "user PATH") {
		t.Errorf("windows output (a directory install.ps1 did not use):\n%s", wout.String())
	}
}

func TestRunUninstallFlags(t *testing.T) {
	e := newTestEnv(t)
	for _, args := range [][]string{{"-harness", "vim"}, {"extra"}} {
		var out, errb bytes.Buffer
		if code := RunUninstall(t.Context(), args, e.Environ, nil, &out, &errb); code != 2 {
			t.Errorf("%q: exit %d, stderr %q", args, code, errb.String())
		}
	}
}

func TestUninstallPurgeRefusesRelativeDirs(t *testing.T) {
	for _, envName := range []string{"AGENTMESH_CONFIG_DIR", "AGENTMESH_DATA_DIR"} {
		for _, tc := range []struct{ name, cwd, value string }{
			{"dot at home", "", "."},
			{"dotdot from a subdirectory", "sub", ".."},
			{"dotdot dotdot", "sub/deeper", "../.."},
			{"dotdot above home", "", ".."},
		} {
			t.Run(envName+" "+tc.name, func(t *testing.T) {
				f := newUninstFixture(t)
				cwd := filepath.Join(f.e.Home, filepath.FromSlash(tc.cwd))
				if err := os.MkdirAll(cwd, 0o755); err != nil {
					t.Fatal(err)
				}
				marker := filepath.Join(f.e.DataDir, "marker")
				other := f.e.ConfigDir
				if envName == "AGENTMESH_DATA_DIR" {
					marker, other = filepath.Join(f.e.ConfigDir, "marker"), f.e.DataDir
				}
				if err := os.WriteFile(marker, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Chdir(cwd)
				o := f.opts()
				o.Environ = append(append([]string{}, f.e.Environ...), envName+"="+tc.value)
				var out bytes.Buffer
				err := Uninstall(UninstallOptions{InstallOptions: o, Purge: true, Stdin: strings.NewReader("yes\n"), Procs: newFakeTable()}, &out)
				if err == nil || !strings.Contains(err.Error(), "refusing -purge") {
					t.Fatalf("err = %v, want a refusal", err)
				}
				for _, p := range []string{marker, other, f.path(".claude")} {
					if _, err := os.Stat(p); err != nil {
						t.Errorf("%s was deleted: %v", p, err)
					}
				}
			})
		}
	}
}

// An XDG base directory always gets "/agentmesh" appended, so it cannot name
// home; a relative one still resolves against the working directory, and what
// is there is checked like any other.
func TestUninstallPurgeXDGRelativeHoldsStranger(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("profile.ConfigDir does not consult XDG_CONFIG_HOME on Windows (it would fall back to the real %AppData%)")
	}
	f := newUninstFixture(t)
	stranger := f.path("agentmesh/notes.txt")
	if err := os.MkdirAll(filepath.Dir(stranger), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stranger, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(f.e.Home)
	o := f.opts()
	o.Environ = []string{"HOME=" + f.e.Home, "XDG_CONFIG_HOME=.", "AGENTMESH_DATA_DIR=" + f.e.DataDir}
	var out bytes.Buffer
	err := Uninstall(UninstallOptions{InstallOptions: o, Purge: true, Stdin: strings.NewReader("yes\n"), Procs: newFakeTable()}, &out)
	if err == nil || !strings.Contains(err.Error(), "notes.txt") {
		t.Fatalf("err = %v, want a refusal naming notes.txt", err)
	}
	if _, err := os.Stat(stranger); err != nil {
		t.Errorf("stranger was deleted: %v", err)
	}
}

func TestPurgeRefusesWithDeployments(t *testing.T) {
	f := newUninstFixture(t)
	f.install(t)
	dep := filepath.Join(f.e.ConfigDir, "deploy", "default")
	if err := os.MkdirAll(dep, 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := f.uninstall(t, true, false)
	if err == nil || !strings.Contains(err.Error(), "agentmesh-deploy down -purge") || !strings.Contains(err.Error(), "(default)") {
		t.Fatalf("err = %v, want a refusal naming agentmesh-deploy down -purge and default\n%s", err, out)
	}
	for _, d := range []string{dep, f.e.DataDir} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s was deleted: %v", d, err)
		}
	}
}

func TestPurgeAllowsDeployLockFiles(t *testing.T) {
	f := newUninstFixture(t)
	f.install(t)
	base := filepath.Join(f.e.ConfigDir, "deploy")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "default.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := f.uninstall(t, true, false)
	if err != nil {
		t.Fatalf("purge: %v\n%s", err, out)
	}
	if _, err := os.Stat(f.e.ConfigDir); !os.IsNotExist(err) {
		t.Errorf("config dir survived: %v", err)
	}
}
