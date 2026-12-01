package cli

// Purge-guard and fix-wave tests; like uninstall_test.go they touch only temp
// dirs.

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/sessionstate"
)

// altSpelling returns a spelling of dir that names the same directory on a
// case-insensitive volume, or "" when the volume is case-sensitive.
func altSpelling(t *testing.T, dir string) string {
	t.Helper()
	alt := strings.ToUpper(dir)
	if alt == dir {
		alt = strings.ToLower(dir)
	}
	a, errA := os.Stat(alt)
	b, errB := os.Stat(dir)
	if errA != nil || errB != nil || !os.SameFile(a, b) {
		return ""
	}
	return alt
}

func TestPurgeTargetRefusesAliasesOfHome(t *testing.T) {
	f := newUninstFixture(t)
	alt := altSpelling(t, f.e.Home)
	if alt == "" {
		t.Skip("case-sensitive volume")
	}
	for name, dir := range map[string]string{
		"case variant of home":        alt,
		"case variant of home parent": strings.ToUpper(filepath.Dir(f.e.Home)),
	} {
		if err := purgeTarget(dir, f.e.Home); err == nil {
			t.Errorf("%s (%s) was accepted", name, dir)
		}
	}
	// And the other direction: the setting is exact, home is the variant.
	if err := purgeTarget(f.e.Home, alt); err == nil {
		t.Error("home named by a case variant was accepted")
	}
}

func TestPurgeTargetRefusesSymlinkedAncestorAndHomeChain(t *testing.T) {
	f := newUninstFixture(t)
	root := filepath.Dir(f.e.Home)
	link := filepath.Join(t.TempDir(), "rootlink")
	if err := os.Symlink(root, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	// A symlink to an ancestor of home, and a home spelled through a link.
	if err := purgeTarget(link, f.e.Home); err == nil {
		t.Error("a symlink to an ancestor of home was accepted")
	}
	if err := purgeTarget(root, filepath.Join(link, "home")); err == nil {
		t.Error("an ancestor of home spelled through a symlink was accepted")
	}
}

func TestPurgeTargetChecksUserProfileToo(t *testing.T) {
	f := newUninstFixture(t)
	other := t.TempDir()
	o := f.opts()
	o.Home = other
	o.Environ = append(append([]string{}, f.e.Environ...), "USERPROFILE="+f.e.Home, "AGENTMESH_CONFIG_DIR="+f.e.Home)
	var out bytes.Buffer
	err := Uninstall(UninstallOptions{InstallOptions: o, Purge: true, Stdin: strings.NewReader("yes\n"), Procs: newFakeTable()}, &out)
	if err == nil || !strings.Contains(err.Error(), "refusing -purge") {
		t.Fatalf("err = %v, want a refusal for USERPROFILE", err)
	}
}

func TestUninstallPurgeSymlinkedDirs(t *testing.T) {
	f := newUninstFixture(t)
	base := t.TempDir()
	realCfg, realData := filepath.Join(base, "real-config"), filepath.Join(base, "real-data")
	for _, d := range []string{filepath.Join(realCfg, "trust"), filepath.Join(realData, "tokens")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(realCfg, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkCfg, linkData := filepath.Join(base, "link-config"), filepath.Join(base, "link-data")
	if err := os.Symlink(realCfg, linkCfg); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if err := os.Symlink(realData, linkData); err != nil {
		t.Skipf("symlink: %v", err)
	}
	o := f.opts()
	o.Environ = []string{"HOME=" + f.e.Home, "AGENTMESH_CONFIG_DIR=" + linkCfg, "AGENTMESH_DATA_DIR=" + linkData}
	var out bytes.Buffer
	if err := Uninstall(UninstallOptions{InstallOptions: o, Purge: true, Stdin: strings.NewReader("yes\n"), Procs: newFakeTable()}, &out); err != nil {
		t.Fatalf("purge: %v\n%s", err, out.String())
	}
	for _, p := range []string{realCfg, realData, linkCfg, linkData} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s survived the purge (%v)", p, err)
		}
	}
}

func TestUninstallPurgeRefusesStrangers(t *testing.T) {
	f := newUninstFixture(t)
	for _, p := range []string{filepath.Join(f.e.ConfigDir, "credentials", "default", "pat"), filepath.Join(f.e.ConfigDir, "config.json.bak"),
		filepath.Join(f.e.DataDir, "agentmesh.sqlite-wal"), filepath.Join(f.e.DataDir, "logs", "hook-4242.log")} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A stranger in the data directory only: the config directory must stay too.
	stranger := filepath.Join(f.e.DataDir, "notes.txt")
	other := filepath.Join(f.e.DataDir, "Documents")
	for _, p := range []string{stranger, other} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.install(t)
	before := uninstSnapshot(t, f.e.Home, f.e.ConfigDir, f.e.DataDir)
	out, err := f.uninstall(t, true, false)
	if err == nil || !strings.Contains(err.Error(), "notes.txt") || !strings.Contains(err.Error(), "Documents") || !strings.Contains(err.Error(), "nothing was deleted") {
		t.Fatalf("err = %v, want a refusal naming the strangers\n%s", err, out)
	}
	if strings.Contains(err.Error(), "agentmesh.sqlite-wal") || strings.Contains(err.Error(), "logs") {
		t.Errorf("refusal names agentmesh's own entries: %v", err)
	}
	if after := uninstSnapshot(t, f.e.Home, f.e.ConfigDir, f.e.DataDir); len(after) != len(before) {
		t.Errorf("files changed although the purge was refused: %d before, %d after", len(before), len(after))
	}
	if len(f.calls) != 0 {
		t.Errorf("a harness CLI ran before the refusal: %q", f.calls)
	}
}

func TestUninstallPurgeAcceptsAgentmeshContent(t *testing.T) {
	f := newUninstFixture(t)
	for _, rel := range []string{
		"config/config.json.bak", "config/config.json.tmp-0123456789abcdef", "config/credentials/default/pat", "config/trust/default/root.pem",
		"data/agentmesh.sqlite", "data/agentmesh.sqlite-wal", "data/agentmesh.sqlite-shm", "data/tokens/default/pat.json",
		"data/sessions/.state.lock", "data/logs/hook-4242.log",
	} {
		p := filepath.Join(filepath.Dir(f.e.ConfigDir), filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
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
	if !strings.Contains(out, "Type yes to continue") || !strings.Contains(out, f.e.DataDir) {
		t.Errorf("no confirmation listing the data directory:\n%s", out)
	}
}

func TestUninstallPurgeEmptyOrMissingDirs(t *testing.T) {
	f := newUninstFixture(t)
	if err := os.RemoveAll(f.e.DataDir); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(f.e.ConfigDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(f.e.ConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := f.uninstall(t, true, false); err != nil {
		t.Fatalf("purge: %v\n%s", err, out)
	}
}

func TestUninstallDryRunSaysWould(t *testing.T) {
	f := newUninstFixture(t)
	f.install(t)
	out, err := f.uninstall(t, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "would remove Stop hook from") {
		t.Errorf("no 'would remove Stop hook':\n%s", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "removed") {
			t.Errorf("dry run says %q", line)
		}
	}
}

func TestUninstallRemovesOwnedBackups(t *testing.T) {
	f := newUninstFixture(t)
	f.install(t)
	baks := []string{".grok/rules/agentmesh.md.bak", ".grok/commands/agentmesh.md.bak", ".codex/prompts/agentmesh.md.bak", ".grok/hooks/agentmesh.json.bak"}
	for _, b := range baks {
		f.put(t, b, "old\n")
	}
	f.put(t, ".grok/rules/agentbus.md.bak", "keep\n")
	if out, err := f.uninstall(t, false, false); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	uninstAbsent(t, f, baks...)
	if _, err := os.Stat(f.path(".grok/rules/agentbus.md.bak")); err != nil {
		t.Errorf("a foreign .bak was removed: %v", err)
	}
}

func TestUninstallWindowsPathLine(t *testing.T) {
	for _, tc := range []struct {
		name, exe string
		env       []string
		want      bool
	}{
		{"install.ps1 default", `C:\Users\pat\AppData\Local\Programs\agentmesh\agentmesh.exe`, []string{`LOCALAPPDATA=C:\Users\pat\AppData\Local`}, true},
		{"install.ps1 default, other case", `c:\users\PAT\appdata\local\programs\agentmesh\agentmesh.exe`, []string{`LOCALAPPDATA=C:\Users\pat\AppData\Local`}, true},
		{"AGENTMESH_INSTALL_DIR", `D:\tools\am\agentmesh.exe`, []string{`AGENTMESH_INSTALL_DIR=D:\tools\am`}, true},
		{"scoop", `C:\Users\pat\scoop\apps\agentmesh\current\agentmesh.exe`, []string{`LOCALAPPDATA=C:\Users\pat\AppData\Local`}, false},
		{"winget links", `C:\Users\pat\AppData\Local\Microsoft\WinGet\Links\agentmesh.exe`, []string{`LOCALAPPDATA=C:\Users\pat\AppData\Local`}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUninstFixture(t)
			o := f.opts()
			o.OS = "windows"
			o.Environ = append(append([]string{}, f.e.Environ...), tc.env...)
			o.Executable = func() (string, error) { return tc.exe, nil }
			var out bytes.Buffer
			if err := Uninstall(UninstallOptions{InstallOptions: o}, &out); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(out.String(), "user PATH"); got != tc.want {
				t.Errorf("PATH line printed = %v, want %v:\n%s", got, tc.want, out.String())
			}
		})
	}
}

func TestUninstallIgnoresUnrelatedNonArrayEvent(t *testing.T) {
	f := newUninstFixture(t)
	f.put(t, ".claude/settings.json", `{"hooks":{"Notification":{"odd":true},"Stop":[{"hooks":[{"type":"command","command":"agentmesh stop-hook"},{"type":"command","command":"mine"}]}]}}`)
	o := f.opts()
	o.Harness = "claude"
	var out bytes.Buffer
	if err := Uninstall(UninstallOptions{InstallOptions: o}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	b, _ := os.ReadFile(f.path(".claude/settings.json"))
	want := `{"hooks":{"Notification":{"odd":true},"Stop":[{"hooks":[{"type":"command","command":"mine"}]}]}}`
	if !jsonEqual(t, string(b), want) {
		t.Errorf("settings.json = %s, want %s", b, want)
	}
	// An agentmesh event of the wrong shape is still refused.
	f.put(t, ".claude/settings.json", `{"hooks":{"Stop":{"odd":true}}}`)
	if err := Uninstall(UninstallOptions{InstallOptions: o}, &out); err == nil || !strings.Contains(err.Error(), "hooks.Stop is not an array") {
		t.Errorf("err = %v, want a refusal of hooks.Stop", err)
	}
}

func jsonEqual(t *testing.T, a, b string) bool {
	t.Helper()
	return bytes.Equal(mustCompact(t, a), mustCompact(t, b))
}

func mustCompact(t *testing.T, s string) []byte {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	return b
}

func TestUninstallPurgeAllowsFinderAndProfileDatabases(t *testing.T) {
	f := newUninstFixture(t)
	work := filepath.Join(f.e.DataDir, "work.sqlite")
	cfg, err := json.Marshal(map[string]any{"profiles": map[string]any{"work": map[string]any{"mode": "local", "sqlite": work}}})
	if err != nil {
		t.Fatal(err)
	}
	for p, body := range map[string]string{
		filepath.Join(f.e.ConfigDir, "config.json"): string(cfg),
		filepath.Join(f.e.ConfigDir, ".DS_Store"):   "x",
		filepath.Join(f.e.DataDir, ".DS_Store"):     "x",
		work:                                        "x",
		work + "-wal":                               "x",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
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
}

// A database is allowed only where a profile puts it: the same name elsewhere,
// or any name when config.json does not load, is still a stranger.
func TestUninstallPurgeProfileDatabaseElsewhereIsAStranger(t *testing.T) {
	for _, tc := range []struct{ name, config string }{
		{"profile names another directory", `{"profiles":{"work":{"mode":"local","sqlite":"/elsewhere/work.sqlite"}}}`},
		{"config.json does not load", `{"profiles":`},
		{"profile names a directory", ""}, // config set below: sqlite is <data>/work.sqlite, a directory
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUninstFixture(t)
			files := map[string]string{
				filepath.Join(f.e.ConfigDir, "config.json"): tc.config,
				filepath.Join(f.e.DataDir, "work.sqlite"):   "x",
			}
			if tc.config == "" {
				work := filepath.Join(f.e.DataDir, "work.sqlite")
				cfg, err := json.Marshal(map[string]any{"profiles": map[string]any{"work": map[string]any{"mode": "local", "sqlite": work}}})
				if err != nil {
					t.Fatal(err)
				}
				files = map[string]string{filepath.Join(f.e.ConfigDir, "config.json"): string(cfg), filepath.Join(work, "notes.txt"): "mine"}
			}
			for p, body := range files {
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			out, err := f.uninstall(t, true, false)
			if err == nil || !strings.Contains(err.Error(), "work.sqlite") {
				t.Fatalf("err = %v, want a refusal naming work.sqlite\n%s", err, out)
			}
			if _, err := os.Stat(f.e.ConfigDir); err != nil {
				t.Errorf("config directory deleted despite the refusal: %v", err)
			}
		})
	}
}

func TestUninstallDryRunListsGrokHooksBackup(t *testing.T) {
	f := newUninstFixture(t)
	f.install(t)
	f.put(t, ".grok/hooks/agentmesh.json.bak", "old\n")
	out, err := f.uninstall(t, false, true)
	if err != nil {
		t.Fatal(err)
	}
	want := "would remove " + f.path(".grok/hooks/agentmesh.json.bak")
	if !strings.Contains(out, want) {
		t.Errorf("dry run does not list the Grok hooks backup (%q):\n%s", want, out)
	}
	if _, err := os.Stat(f.path(".grok/hooks/agentmesh.json.bak")); err != nil {
		t.Errorf("dry run removed the backup: %v", err)
	}
}

// A settings.json that install created goes entirely, with no .bak.
func TestUninstallDeletesHooksFileInstallCreated(t *testing.T) {
	f := newUninstFixture(t)
	if err := os.Remove(f.path(".claude/settings.json")); err != nil {
		t.Fatal(err)
	}
	f.install(t)
	if out, err := f.uninstall(t, false, false); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	uninstAbsent(t, f, ".claude/settings.json", ".claude/settings.json.bak")
	if _, err := os.Stat(f.path(".claude")); err != nil {
		t.Errorf("the harness directory itself was removed: %v", err)
	}
}

// A user's shell line that starts with an agentmesh hook command is the
// user's: uninstall keeps it and removes only agentmesh's own hook.
func TestUninstallKeepsCompoundHookCommand(t *testing.T) {
	f := newUninstFixture(t)
	f.put(t, ".claude/settings.json", `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"agentmesh unpark && mine"},{"type":"command","command":"agentmesh unpark"}]}]}}`)
	o := f.opts()
	o.Harness = "claude"
	var out bytes.Buffer
	if err := Uninstall(UninstallOptions{InstallOptions: o}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	body, err := os.ReadFile(f.path(".claude/settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"agentmesh unpark && mine"}]}]}}`
	if !reflect.DeepEqual(uninstJSON(t, string(body)), uninstJSON(t, want)) {
		t.Errorf("settings.json = %s, want %s", body, want)
	}
}

// Tidying an empty directory never stops uninstall: a file where a directory
// was expected is reported and the rest (here the purge) still runs.
func TestUninstallTidyingNeverFails(t *testing.T) {
	f := newUninstFixture(t)
	f.install(t)
	if err := os.RemoveAll(f.path(".codex/prompts")); err != nil {
		t.Fatal(err)
	}
	f.put(t, ".codex/prompts", "a file, not a directory\n")
	out, err := f.uninstall(t, true, false)
	if err != nil {
		t.Fatalf("uninstall: %v\n%s", err, out)
	}
	if _, err := os.Stat(f.e.ConfigDir); !os.IsNotExist(err) {
		t.Errorf("the purge did not run after the tidying problem (%v):\n%s", err, out)
	}
	if b, err := os.ReadFile(f.path(".codex/prompts")); err != nil || string(b) != "a file, not a directory\n" {
		t.Errorf(".codex/prompts = %q, %v; want the user's file untouched", b, err)
	}
}

// purgeWith runs uninstall -purge with the given answer and process table.
func purgeWith(t *testing.T, f *uninstFixture, answer string, tbl *fakeTable) (string, error) {
	t.Helper()
	o := f.opts()
	var out bytes.Buffer
	err := Uninstall(UninstallOptions{InstallOptions: o, Purge: true, Stdin: strings.NewReader(answer), Procs: tbl}, &out)
	return out.String(), err
}

func putPurgeContent(t *testing.T, f *uninstFixture) {
	t.Helper()
	for _, p := range []string{filepath.Join(f.e.ConfigDir, "credentials", "default", "pat"), filepath.Join(f.e.DataDir, "agentmesh.sqlite")} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func purgeKept(t *testing.T, f *uninstFixture) {
	t.Helper()
	for _, p := range []string{filepath.Join(f.e.ConfigDir, "credentials", "default", "pat"), filepath.Join(f.e.DataDir, "agentmesh.sqlite")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was deleted: %v", p, err)
		}
	}
}

func TestUninstallPurgeRefusesLiveSession(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mcp, hrn int // which pid is alive in the table
	}{{"mcp server alive", 4242, 0}, {"harness alive", 0, 777}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUninstFixture(t)
			f.install(t)
			putPurgeContent(t, f)
			if err := sessionstate.Write(f.e.DataDir, sessionstate.File{Session: "s1", DisplayName: "repo", MCPPID: 4242, HarnessPID: 777, HarnessStart: 9}); err != nil {
				t.Fatal(err)
			}
			tbl := newFakeTable()
			if tc.mcp != 0 {
				tbl.set(tc.mcp, 1, 5, "agentmesh")
			}
			if tc.hrn != 0 {
				tbl.set(tc.hrn, 1, 9, "claude")
			}
			out, err := purgeWith(t, f, "yes\n", tbl)
			if err == nil || !strings.Contains(err.Error(), "1 live agentmesh session") || !strings.Contains(err.Error(), "repo (harness pid 777, mcp pid 4242)") {
				t.Fatalf("err = %v, want a live-session refusal\n%s", err, out)
			}
			if strings.Contains(out, "Type yes") {
				t.Errorf("asked for confirmation although a session is live:\n%s", out)
			}
			purgeKept(t, f)
			uninstAbsent(t, f, uninstAgentmeshFiles...) // the harness steps ran first
		})
	}
}

// A harness pid reused by another process (different start time) is not live.
func TestUninstallPurgeIgnoresDeadSessions(t *testing.T) {
	f := newUninstFixture(t)
	putPurgeContent(t, f)
	if err := sessionstate.Write(f.e.DataDir, sessionstate.File{Session: "s1", MCPPID: 4242, HarnessPID: 777, HarnessStart: 9}); err != nil {
		t.Fatal(err)
	}
	tbl := newFakeTable()
	tbl.set(777, 1, 10, "other")
	if out, err := purgeWith(t, f, "yes\n", tbl); err != nil {
		t.Fatalf("purge: %v\n%s", err, out)
	}
	for _, d := range []string{f.e.ConfigDir, f.e.DataDir} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("%s still exists (%v)", d, err)
		}
	}
}

func TestUninstallPurgeRefusesUnreadableSessionFile(t *testing.T) {
	f := newUninstFixture(t)
	putPurgeContent(t, f)
	bad := filepath.Join(sessionstate.Dir(f.e.DataDir), "s1.json")
	if err := os.MkdirAll(filepath.Dir(bad), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := purgeWith(t, f, "yes\n", newFakeTable())
	if err == nil || !strings.Contains(err.Error(), "cannot tell whether") || !strings.Contains(err.Error(), "s1.json") {
		t.Fatalf("err = %v, want a cannot-verify refusal\n%s", err, out)
	}
	purgeKept(t, f)
}

func TestUninstallPurgeNeedsExactYes(t *testing.T) {
	for _, answer := range []string{"", "no\n", "YES\n", "yes \n", " yes\n", "y\n"} {
		t.Run(strings.TrimSpace(answer), func(t *testing.T) {
			f := newUninstFixture(t)
			putPurgeContent(t, f)
			out, err := purgeWith(t, f, answer, newFakeTable())
			if err == nil || !strings.Contains(err.Error(), "purge cancelled") {
				t.Fatalf("answer %q: err = %v, want purge cancelled\n%s", answer, err, out)
			}
			purgeKept(t, f)
		})
	}
	for _, answer := range []string{"yes\n", "yes\r\n", "yes"} {
		f := newUninstFixture(t)
		putPurgeContent(t, f)
		if out, err := purgeWith(t, f, answer, newFakeTable()); err != nil {
			t.Fatalf("answer %q: %v\n%s", answer, err, out)
		}
		if _, err := os.Stat(f.e.DataDir); !os.IsNotExist(err) {
			t.Errorf("answer %q: data directory still exists (%v)", answer, err)
		}
	}
}

func TestUninstallPurgeDryRunAsksNothing(t *testing.T) {
	f := newUninstFixture(t)
	putPurgeContent(t, f)
	tbl := newFakeTable()
	tbl.set(4242, 1, 5, "agentmesh")
	if err := sessionstate.Write(f.e.DataDir, sessionstate.File{Session: "s1", MCPPID: 4242}); err != nil {
		t.Fatal(err)
	}
	o := f.opts()
	o.DryRun = true
	var out bytes.Buffer
	if err := Uninstall(UninstallOptions{InstallOptions: o, Purge: true, Procs: tbl}, &out); err != nil {
		t.Fatalf("dry run: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "Type yes") || !strings.Contains(out.String(), "would remove "+f.e.DataDir) {
		t.Errorf("dry run output:\n%s", out.String())
	}
	purgeKept(t, f)
}

func TestUninstallPurgeNothingToDeleteAsksNothing(t *testing.T) {
	f := newUninstFixture(t)
	for _, d := range []string{f.e.ConfigDir, f.e.DataDir} {
		if err := os.RemoveAll(d); err != nil {
			t.Fatal(err)
		}
	}
	out, err := purgeWith(t, f, "", newFakeTable())
	if err != nil || strings.Contains(out, "Type yes") || !strings.Contains(out, "nothing to delete") {
		t.Fatalf("err = %v\n%s", err, out)
	}
}

// The command reads the answer from its stdin.
func TestRunUninstallPurgeReadsStdin(t *testing.T) {
	e := newTestEnv(t)
	cred := filepath.Join(e.ConfigDir, "credentials", "default", "pat")
	if err := os.MkdirAll(filepath.Dir(cred), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cred, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := Main(t.Context(), []string{"uninstall", "-purge"}, e.Environ, strings.NewReader("no\n"), &out, &errb); code != 1 || !strings.Contains(errb.String(), "purge cancelled") {
		t.Fatalf("code %d, stderr %q, stdout %q", code, errb.String(), out.String())
	}
	if _, err := os.Stat(cred); err != nil {
		t.Errorf("credential deleted after a no: %v", err)
	}
	out.Reset()
	errb.Reset()
	if code := Main(t.Context(), []string{"uninstall", "-purge"}, e.Environ, strings.NewReader("yes\n"), &out, &errb); code != 0 {
		t.Fatalf("code %d, stderr %q, stdout %q", code, errb.String(), out.String())
	}
	if _, err := os.Stat(e.ConfigDir); !os.IsNotExist(err) {
		t.Errorf("config directory still exists after a yes (%v)", err)
	}
}

// A process-table error other than "gone" cannot prove a session dead.
func TestUninstallPurgeRefusesUnreadableProcessTable(t *testing.T) {
	f := newUninstFixture(t)
	putPurgeContent(t, f)
	if err := sessionstate.Write(f.e.DataDir, sessionstate.File{Session: "s1", MCPPID: 4242}); err != nil {
		t.Fatal(err)
	}
	tbl := newFakeTable()
	tbl.setError(4242, errors.New("permission denied"))
	out, err := purgeWith(t, f, "yes\n", tbl)
	if err == nil || !strings.Contains(err.Error(), "cannot tell whether process 4242") {
		t.Fatalf("err = %v, want a cannot-verify refusal\n%s", err, out)
	}
	purgeKept(t, f)
}

// A state file with no pids recorded is not live, a nameless session is
// named by its id, and the locks and other files in sessions/ are not state
// files.
func TestUninstallPurgeSessionsDirOddities(t *testing.T) {
	f := newUninstFixture(t)
	putPurgeContent(t, f)
	if err := sessionstate.Write(f.e.DataDir, sessionstate.File{Session: "s0"}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{".register.lock", "notes.txt", "s9.json.tmp-0123456789abcdef"} {
		if err := os.WriteFile(filepath.Join(sessionstate.Dir(f.e.DataDir), n), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := purgeWith(t, f, "yes\n", newFakeTable()); err != nil {
		t.Fatalf("purge: %v\n%s", err, out)
	}

	g := newUninstFixture(t)
	putPurgeContent(t, g)
	if err := sessionstate.Write(g.e.DataDir, sessionstate.File{Session: "s7", MCPPID: 4242}); err != nil {
		t.Fatal(err)
	}
	tbl := newFakeTable()
	tbl.set(4242, 1, 5, "agentmesh")
	if _, err := purgeWith(t, g, "yes\n", tbl); err == nil || !strings.Contains(err.Error(), "s7 (harness pid 0, mcp pid 4242)") {
		t.Fatalf("err = %v, want the session named by its id", err)
	}
}

// A sessions path that is not a directory cannot be checked: refuse.
func TestUninstallPurgeRefusesSessionsFile(t *testing.T) {
	f := newUninstFixture(t)
	putPurgeContent(t, f)
	if err := os.WriteFile(sessionstate.Dir(f.e.DataDir), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := purgeWith(t, f, "yes\n", newFakeTable())
	if err == nil || !strings.Contains(err.Error(), "cannot tell whether a session is live") {
		t.Fatalf("err = %v, want a cannot-verify refusal\n%s", err, out)
	}
	purgeKept(t, f)
}

// One directory missing and the other populated: the question is asked and
// the populated one goes.
func TestUninstallPurgeOneDirMissing(t *testing.T) {
	f := newUninstFixture(t)
	putPurgeContent(t, f)
	if err := os.RemoveAll(f.e.ConfigDir); err != nil {
		t.Fatal(err)
	}
	out, err := purgeWith(t, f, "yes\n", newFakeTable())
	if err != nil || !strings.Contains(out, "Type yes") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if _, err := os.Stat(f.e.DataDir); !os.IsNotExist(err) {
		t.Errorf("data directory still exists (%v)", err)
	}
}

// Empty directories go without a question (nothing to lose).
func TestUninstallPurgeEmptyDirsNoQuestion(t *testing.T) {
	f := newUninstFixture(t)
	for _, d := range []string{f.e.ConfigDir, f.e.DataDir} {
		if err := os.RemoveAll(d); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	out, err := purgeWith(t, f, "", newFakeTable())
	if err != nil || strings.Contains(out, "Type yes") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	for _, d := range []string{f.e.ConfigDir, f.e.DataDir} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("%s still exists (%v)", d, err)
		}
	}
}

// The Windows failure: reading a regular file as a directory reports a
// not-exist error there, which liveSessions once took for "no sessions". The
// injected read reproduces that on every platform: the path exists as a file
// and the read answers fs.ErrNotExist; the purge must still refuse. A missing
// path stays "no sessions", and a read error on a real directory refuses.
func TestLiveSessionsRefusesNonDirectoryAndReadErrors(t *testing.T) {
	notExist := func(string) ([]os.DirEntry, error) { return nil, fs.ErrNotExist }

	file := t.TempDir()
	if err := os.WriteFile(sessionstate.Dir(file), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := liveSessionsWith(file, newFakeTable(), notExist); err == nil || !strings.Contains(err.Error(), "cannot tell whether a session is live") {
		t.Fatalf("file at sessions path: err = %v, want a cannot-verify refusal", err)
	}

	missing := t.TempDir()
	if live, err := liveSessionsWith(missing, newFakeTable(), notExist); err != nil || live != nil {
		t.Fatalf("missing sessions path: live = %v, err = %v, want none", live, err)
	}

	dir := t.TempDir()
	if err := os.MkdirAll(sessionstate.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := liveSessionsWith(dir, newFakeTable(), notExist); err == nil || !strings.Contains(err.Error(), "cannot tell whether a session is live") {
		t.Fatalf("read error on an existing directory: err = %v, want a refusal", err)
	}
}

// A config or data path that is a file is not an empty directory: refuse
// (on Windows reading a file as a directory reports not-exist).
func TestUnexpectedEntriesRefusesNonDirectory(t *testing.T) {
	p := filepath.Join(t.TempDir(), "data")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := unexpectedEntries(p, nil); err == nil || !strings.Contains(err.Error(), "is not a directory") {
		t.Fatalf("err = %v, want a not-a-directory refusal", err)
	}
	if got, err := unexpectedEntries(filepath.Join(t.TempDir(), "missing"), nil); err != nil || got != nil {
		t.Fatalf("missing: got %v, err %v, want none", got, err)
	}
}

// sessionStartingReader serves the answer and, as it is read, starts a live
// session in the data directory: a session that opens between the question
// and the answer.
type sessionStartingReader struct {
	io.Reader
	start func()
	done  bool
}

func (r *sessionStartingReader) Read(p []byte) (int, error) {
	if !r.done {
		r.done = true
		r.start()
	}
	return r.Reader.Read(p)
}

func TestUninstallPurgeRefusesSessionStartedAfterQuestion(t *testing.T) {
	f := newUninstFixture(t)
	putPurgeContent(t, f)
	tbl := newFakeTable()
	stdin := &sessionStartingReader{Reader: strings.NewReader("yes\n"), start: func() {
		tbl.set(4242, 1, 5, "agentmesh")
		if err := sessionstate.Write(f.e.DataDir, sessionstate.File{Session: "late", DisplayName: "late", MCPPID: 4242}); err != nil {
			t.Error(err)
		}
	}}
	var out bytes.Buffer
	err := Uninstall(UninstallOptions{InstallOptions: f.opts(), Purge: true, Stdin: stdin, Procs: tbl}, &out)
	if err == nil || !strings.Contains(err.Error(), "1 live agentmesh session") {
		t.Fatalf("err = %v, want a live-session refusal\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Type yes") {
		t.Errorf("the question was not asked:\n%s", out.String())
	}
	purgeKept(t, f)
}

// With stdin not a terminal nothing echoes the Enter, so the prompt's line is
// ended after the answer is read.
func TestUninstallPurgeEndsPromptLineOnPipe(t *testing.T) {
	f := newUninstFixture(t)
	putPurgeContent(t, f)
	out, err := purgeWith(t, f, "yes\n", newFakeTable())
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(out, "Type yes to continue: ")
	if i < 0 || !strings.HasPrefix(out[i+len("Type yes to continue: "):], "\n") {
		t.Errorf("no newline after the prompt:\n%q", out)
	}
}
