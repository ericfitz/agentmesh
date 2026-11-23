package cli

// These tests configure harnesses only under temp dirs: Home is always
// newTestEnv's temp home, never the real one. No package-level helper is
// added (the fixture is testenv_test.go), so each test builds its fake
// harness CLI from closures.

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/mcpserver"
	"github.com/ericfitz/agentmesh/internal/profile"
)

func TestInstallClaude(t *testing.T) {
	e := newTestEnv(t)
	if err := os.Remove(filepath.Join(e.ConfigDir, "config.json")); err != nil {
		t.Fatal(err)
	}
	var calls []string
	o := InstallOptions{
		Harness: "claude", Home: e.Home, Environ: e.Environ, OS: "linux",
		LookPath: func(n string) (string, error) { return "/fake/" + n, nil },
		Run:      func(n string, a ...string) error { calls = append(calls, n+" "+strings.Join(a, " ")); return nil },
	}
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatalf("Install: %v\n%s", err, out.String())
	}
	if len(calls) != 2 || calls[0] != "claude mcp remove -s user agentmesh" || calls[1] != "claude mcp add -s user agentmesh -- agentmesh mcp" {
		t.Fatalf("calls = %q", calls)
	}
	settings := filepath.Join(e.Home, ".claude", "settings.json")
	body, err := os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string }
		}
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Hooks) != 4 {
		t.Fatalf("want exactly the SessionStart, Stop, SubagentStart and UserPromptSubmit events, got %s", body)
	}
	if h := parsed.Hooks["SessionStart"]; len(h) != 1 || len(h[0].Hooks) != 1 || h[0].Hooks[0].Command != "agentmesh session-start-hook" {
		t.Fatalf("SessionStart: %s", body)
	}
	if h := parsed.Hooks["Stop"]; len(h) != 1 || len(h[0].Hooks) != 1 || h[0].Hooks[0].Command != "agentmesh stop-hook" {
		t.Fatalf("Stop: %s", body)
	}
	if h := parsed.Hooks["UserPromptSubmit"]; len(h) != 1 || len(h[0].Hooks) != 1 || h[0].Hooks[0].Command != "agentmesh unpark" {
		t.Fatalf("UserPromptSubmit: %s", body)
	}
	if h := parsed.Hooks["SubagentStart"]; len(h) != 1 || len(h[0].Hooks) != 1 || h[0].Hooks[0].Command != "agentmesh subagent-hook" {
		t.Fatalf("SubagentStart: %s", body)
	}
	skill, err := os.ReadFile(filepath.Join(e.Home, ".claude", "skills", "using-agentmesh", "SKILL.md"))
	if err != nil || !bytes.Equal(skill, SkillMD) || len(SkillMD) == 0 {
		t.Fatalf("skill differs from SkillMD: %v", err)
	}
	cfg, err := profile.Load(filepath.Join(e.ConfigDir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if d, ok := cfg.Profiles["default"]; !ok || d.Mode != profile.ModeLocal || len(cfg.Profiles) != 1 {
		t.Fatalf("config = %+v", cfg.Profiles)
	}

	// A second run changes nothing: no file is rewritten, no backup appears,
	// and an existing config.json is left alone.
	snap := func() map[string]string {
		m := map[string]string{}
		_ = filepath.Walk(e.Home, func(p string, fi os.FileInfo, err error) error {
			if err == nil && !fi.IsDir() {
				b, _ := os.ReadFile(p)
				m[p] = string(b)
			}
			return nil
		})
		cb, _ := os.ReadFile(filepath.Join(e.ConfigDir, "config.json"))
		m["config"] = string(cb)
		return m
	}
	before := snap()
	out.Reset()
	if err := Install(o, &out); err != nil {
		t.Fatal(err)
	}
	after := snap()
	if len(before) != len(after) {
		t.Fatalf("second run changed the file set: %d -> %d files", len(before), len(after))
	}
	for p, b := range before {
		if after[p] != b {
			t.Fatalf("second run rewrote %s", p)
		}
	}
	for p := range after {
		if strings.HasSuffix(p, ".bak") {
			t.Fatalf("second run left a backup: %s", p)
		}
	}
	if !strings.Contains(out.String(), "already present") {
		t.Fatalf("second run output:\n%s", out.String())
	}

	// A config.json that exists is left alone, even with other profiles.
	e.writeProfile(t, profile.Profile{Name: "lab", Mode: profile.ModeServer, Server: "https://h:8443"})
	if err := Install(o, &out); err != nil {
		t.Fatal(err)
	}
	cfg, _ = profile.Load(filepath.Join(e.ConfigDir, "config.json"))
	if _, ok := cfg.Profiles["lab"]; !ok {
		t.Fatal("config.json was rewritten")
	}
}

func TestInstallClaudeBacksUpAnExistingSettingsFile(t *testing.T) {
	e := newTestEnv(t)
	dir := filepath.Join(e.Home, ".claude")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	original := `{"theme":"dark","hooks":{"Stop":[{"hooks":[{"type":"command","command":"other-tool"}]}]}}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	o := InstallOptions{Harness: "claude", Home: e.Home, Environ: e.Environ, OS: "linux",
		LookPath: func(string) (string, error) { return "", exec.ErrNotFound }}
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err)
	}
	bak, err := os.ReadFile(filepath.Join(dir, "settings.json.bak"))
	if err != nil || string(bak) != original {
		t.Fatalf("backup = %q, %v", bak, err)
	}
	body, _ := os.ReadFile(filepath.Join(dir, "settings.json"))
	for _, want := range []string{`"theme": "dark"`, "other-tool", "agentmesh stop-hook", "agentmesh subagent-hook"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("settings.json lacks %q:\n%s", want, body)
		}
	}
	if !strings.Contains(out.String(), "claude CLI not on PATH") {
		t.Fatalf("a missing CLI must print the snippet:\n%s", out.String())
	}
}

func TestInstallCodex(t *testing.T) {
	e := newTestEnv(t)
	var calls []string
	o := InstallOptions{
		Harness: "codex", Home: e.Home, Environ: e.Environ, OS: "linux",
		LookPath: func(n string) (string, error) { return "/fake/" + n, nil },
		Run: func(n string, a ...string) error {
			calls = append(calls, n+" "+strings.Join(a, " "))
			if n == "codex" && a[1] == "add" { // the real CLI writes config.toml
				p := filepath.Join(e.Home, ".codex", "config.toml")
				_ = os.MkdirAll(filepath.Dir(p), 0o755)
				old, _ := os.ReadFile(p)
				return os.WriteFile(p, append(old, "\n[mcp_servers.agentmesh]\ncommand = \"agentmesh\"\nargs = [\"mcp\"]\n"...), 0o644)
			}
			return nil
		},
	}
	var out bytes.Buffer
	for i := 0; i < 2; i++ { // the second run must converge to the same files
		if err := Install(o, &out); err != nil {
			t.Fatal(err)
		}
	}
	if calls[1] != "codex mcp add agentmesh -- agentmesh mcp" {
		t.Fatalf("calls = %q", calls)
	}
	toml, _ := os.ReadFile(filepath.Join(e.Home, ".codex", "config.toml"))
	if strings.Count(string(toml), "tool_timeout_sec = 300") != 1 {
		t.Fatalf("config.toml:\n%s", toml)
	}
	hooks, _ := os.ReadFile(filepath.Join(e.Home, ".codex", "hooks.json"))
	if strings.Count(string(hooks), "agentmesh stop-hook") != 1 || strings.Count(string(hooks), "agentmesh session-start-hook") != 1 ||
		!strings.Contains(string(hooks), `"matcher": "startup|resume|clear"`) {
		t.Fatalf("hooks.json:\n%s", hooks)
	}
	prompt, _ := os.ReadFile(filepath.Join(e.Home, ".codex", "prompts", "agentmesh.md"))
	if !strings.Contains(string(prompt), "agentmesh $ARGUMENTS") || !strings.Contains(string(prompt), "agentmesh register") {
		t.Fatalf("prompt:\n%s", prompt)
	}
	skill, err := os.ReadFile(filepath.Join(e.Home, ".agents", "skills", "using-agentmesh", "SKILL.md"))
	if err != nil || !bytes.Equal(skill, SkillMD) {
		t.Fatalf("skill: %v", err)
	}
}

func TestInstallGrok(t *testing.T) {
	e := newTestEnv(t)
	o := InstallOptions{Harness: "grok", Home: e.Home, Environ: e.Environ, OS: "linux",
		LookPath: func(string) (string, error) { return "", exec.ErrNotFound }}
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err)
	}
	hooks, err := os.ReadFile(filepath.Join(e.Home, ".grok", "hooks", "agentmesh.json"))
	if err != nil || !strings.Contains(string(hooks), "agentmesh stop-hook") || strings.Contains(string(hooks), "SessionStart") {
		t.Fatalf("hooks: %v\n%s", err, hooks)
	}
	rule, err := os.ReadFile(filepath.Join(e.Home, ".grok", "rules", "agentmesh.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(rule)), "identity") || strings.Contains(string(rule), "agentmesh identity") {
		t.Fatalf("the rules file must not mention identity:\n%s", rule)
	}
	if _, err := os.Stat(filepath.Join(e.Home, ".grok", "commands", "agentmesh.md")); err != nil {
		t.Fatal(err)
	}
	if skill, err := os.ReadFile(filepath.Join(e.Home, ".grok", "skills", "using-agentmesh", "SKILL.md")); err != nil || !bytes.Equal(skill, SkillMD) {
		t.Fatalf("skill: %v", err)
	}
	// No harness forced and none present: nothing is written, and it says so.
	e2 := newTestEnv(t)
	out.Reset()
	if err := Install(InstallOptions{Home: e2.Home, Environ: e2.Environ, OS: "linux"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "no harness found") {
		t.Fatalf("output:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(e2.Home, ".claude")); !os.IsNotExist(err) {
		t.Fatalf("an undetected harness must not be configured: %v", err)
	}
}

func TestInstallDryRun(t *testing.T) {
	e := newTestEnv(t)
	if err := os.Remove(filepath.Join(e.ConfigDir, "config.json")); err != nil {
		t.Fatal(err)
	}
	ran := 0
	o := InstallOptions{Harness: "claude", DryRun: true, Home: e.Home, Environ: e.Environ, OS: "linux",
		LookPath: func(n string) (string, error) { return "/fake/" + n, nil },
		Run:      func(string, ...string) error { ran++; return nil }}
	var out bytes.Buffer
	if err := Install(o, &out); err != nil {
		t.Fatal(err)
	}
	if ran != 0 {
		t.Fatalf("a dry run ran %d harness commands", ran)
	}
	entries, _ := os.ReadDir(e.Home)
	if len(entries) != 0 {
		t.Fatalf("a dry run wrote under home: %v", entries)
	}
	if _, err := os.Stat(filepath.Join(e.ConfigDir, "config.json")); !os.IsNotExist(err) {
		t.Fatalf("a dry run wrote config.json: %v", err)
	}
	for _, want := range []string{"would have run claude mcp add -s user agentmesh", "would write", "would write " + filepath.Join(e.ConfigDir, "config.json")} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestHookIdempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	in := &installer{out: &bytes.Buffer{}}
	for i := 0; i < 3; i++ {
		if err := in.hook(path, "Stop", stopHookCommand, ""); err != nil {
			t.Fatal(err)
		}
	}
	body, _ := os.ReadFile(path)
	if n := strings.Count(string(body), "agentmesh stop-hook"); n != 1 {
		t.Fatalf("%d hooks after three runs:\n%s", n, body)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("a first write has nothing to back up: %v", err)
	}
	// A different command that merely starts with ours is not ours.
	other := filepath.Join(dir, "other.json")
	if err := os.WriteFile(other, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"agentmesh stop-hook-x"}]}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := in.hook(other, "Stop", stopHookCommand, ""); err != nil {
		t.Fatal(err)
	}
	body, _ = os.ReadFile(other)
	if !strings.Contains(string(body), `"agentmesh stop-hook"`) {
		t.Fatalf("the look-alike suppressed our hook:\n%s", body)
	}
	// A settings file that is not JSON is refused and left untouched.
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := in.hook(bad, "Stop", stopHookCommand, ""); err == nil || !strings.Contains(err.Error(), bad) {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(bad); string(b) != "{not json" {
		t.Fatalf("bad file rewritten: %q", b)
	}
}

// TestHookLeavesTheUserFileAlone: a file that already runs our hooks is not
// rewritten (no reformatting, no .bak), an added hook does not HTML-escape the
// user's other commands, and a "hooks" value of an unrecognized shape is
// refused rather than replaced.
func TestHookLeavesTheUserFileAlone(t *testing.T) {
	dir := t.TempDir()
	in := &installer{out: &bytes.Buffer{}}
	present := filepath.Join(dir, "present.json")
	orig := "{\n    \"model\": \"opus\",\n    \"hooks\": {\n        \"Stop\": [{\"hooks\": [{\"type\": \"command\", \"command\": \"agentmesh stop-hook\"}]}],\n        \"SubagentStart\": [{\"hooks\": [{\"type\": \"command\", \"command\": \"agentmesh subagent-hook\"}]}]\n    }\n}\n"
	if err := os.WriteFile(present, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := in.hooks(present, hookSpec{"Stop", stopHookCommand, ""}, hookSpec{"SubagentStart", subagentHookCommand, ""}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(present); string(b) != orig {
		t.Fatalf("a file already holding both hooks was rewritten:\n%s", b)
	}
	if _, err := os.Stat(present + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("an unchanged file got a backup: %v", err)
	}

	amp := filepath.Join(dir, "amp.json")
	if err := os.WriteFile(amp, []byte(`{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"cd /x && make >/dev/null"}]}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := in.hook(amp, "Stop", stopHookCommand, ""); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(amp); !strings.Contains(string(b), `"cd /x && make >/dev/null"`) {
		t.Fatalf("the user's command was escaped:\n%s", b)
	}

	// Numbers keep their text: a float64 round trip would rewrite them.
	nums := filepath.Join(dir, "nums.json")
	if err := os.WriteFile(nums, []byte(`{"big":12345678901234567891,"exp":1e3,"dec":1.10}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := in.hook(nums, "Stop", stopHookCommand, ""); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(nums)
	for _, want := range []string{`"big": 12345678901234567891`, `"exp": 1e3`, `"dec": 1.10`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("%s lost %s:\n%s", nums, want, b)
		}
	}

	for name, body := range map[string]string{
		"hooks-array.json":  `{"hooks":[]}`,
		"hooks-string.json": `{"hooks":"x"}`,
		"event-object.json": `{"hooks":{"Stop":{"command":"x"}}}`,
		"null.json":         `null`,
		"top-array.json":    `[]`,
		"top-string.json":   `"x"`,
		"trailing.json":     `{} {}`,
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := in.hook(path, "Stop", stopHookCommand, ""); err == nil || !strings.Contains(err.Error(), path) {
			t.Fatalf("%s: err = %v", name, err)
		}
		if b, _ := os.ReadFile(path); string(b) != body {
			t.Fatalf("%s rewritten: %q", name, b)
		}
	}
}

func TestRequireOnPath(t *testing.T) {
	dir := t.TempDir()
	self := filepath.Join(dir, "self", "agentmesh.exe")
	other := filepath.Join(dir, "other", "agentmesh.exe")
	for _, p := range []string{self, other} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ name, onPath, want string }{
		{"missing", "", "agentmesh.exe is not on your PATH"},
		{"other copy", other, "is not this agentmesh.exe"},
		{"this binary", self, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			var out bytes.Buffer
			o := InstallOptions{DryRun: true, Home: e.Home, Environ: e.Environ, OS: "windows",
				Executable: func() (string, error) { return self, nil },
				LookPath: func(n string) (string, error) {
					if tc.onPath == "" {
						return "", exec.ErrNotFound
					}
					return tc.onPath, nil
				}}
			err := Install(o, &out)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Install: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "install.ps1") {
				t.Fatalf("Install error = %v, want %q and install.ps1", err, tc.want)
			}
			if out.Len() != 0 {
				t.Fatalf("Install wrote before refusing:\n%s", out.String())
			}
		})
	}
	// Off Windows the check is skipped.
	e := newTestEnv(t)
	o := InstallOptions{DryRun: true, Home: e.Home, Environ: e.Environ, OS: "darwin",
		LookPath: func(string) (string, error) { return "", exec.ErrNotFound }}
	if err := Install(o, &bytes.Buffer{}); err != nil {
		t.Fatalf("Install: %v", err)
	}
}

func TestInstallRejectsUnknownHarnessAndFlags(t *testing.T) {
	e := newTestEnv(t)
	var out, errb bytes.Buffer
	if code := RunInstall(t.Context(), []string{"-harness", "vim"}, e.Environ, nil, &out, &errb); code != 2 || !strings.Contains(errb.String(), "claude, codex, or grok") {
		t.Fatalf("code %d, stderr %q", code, errb.String())
	}
	errb.Reset()
	if code := RunInstall(t.Context(), []string{"-nope"}, e.Environ, nil, &out, &errb); code != 2 {
		t.Fatalf("code %d", code)
	}
	errb.Reset()
	if code := RunInstall(t.Context(), []string{"extra"}, e.Environ, nil, &out, &errb); code != 2 {
		t.Fatalf("code %d", code)
	}
	if err := Install(InstallOptions{Harness: "vim", Home: e.Home, Environ: e.Environ}, &out); err == nil {
		t.Fatal("Install accepted an unknown harness")
	}
}

func TestConfigPromptsAvoidRetiredVocabulary(t *testing.T) {
	for name, text := range map[string]string{"ConfigPrompt": mcpserver.ConfigPrompt, "codexPrompt": codexPrompt, "grokRule": grokRule} {
		for _, bad := range []string{"dm/", "-filter", "@<", "memory/", "tasks/", "general/", "persistent", "agentbus identity", "name parameter"} {
			if strings.Contains(text, bad) {
				t.Errorf("%s contains %q", name, bad)
			}
		}
	}
}

func TestConfigPromptsWakeWithBackgroundWait(t *testing.T) {
	if strings.Contains(codexPrompt, "run_in_background") || strings.Contains(codexPrompt, "`agentmesh wait`") {
		t.Error("codexPrompt tells Codex to run a background wait")
	}
	if !strings.Contains(codexPrompt, "end of each task") {
		t.Error("codexPrompt does not tell Codex to receive at the end of each task")
	}
	for name, text := range map[string]string{"ConfigPrompt": mcpserver.ConfigPrompt, "codexPrompt": codexPrompt, "grokRule": grokRule} {
		if strings.Contains(text, "Monitor") || strings.Contains(text, "agentmesh watch") {
			t.Errorf("%s names Monitor or watch as the wake", name)
		}
	}
	for name, text := range map[string]string{"ConfigPrompt": mcpserver.ConfigPrompt, "grokRule": grokRule} {
		if !strings.Contains(text, "run_in_background") || !strings.Contains(text, "agentmesh wait") {
			t.Errorf("%s does not tell the agent to run a background agentmesh wait", name)
		}
	}
	if !strings.Contains(codexPrompt, "Codex has no idle wake") {
		t.Error("codexPrompt does not say Codex has no idle wake")
	}
	for name, text := range map[string]string{"ConfigPrompt": mcpserver.ConfigPrompt, "grokRule": grokRule, "skill": string(SkillMD)} {
		if !strings.Contains(text, "do not restart it in a loop") || !strings.Contains(text, "Never poll") {
			t.Errorf("%s lacks the exit 2 and no-polling wording", name)
		}
	}
	for name, text := range map[string]string{"ConfigPrompt": mcpserver.ConfigPrompt, "grokRule": grokRule, "codexPrompt": codexPrompt, "skill": string(SkillMD)} {
		if !strings.Contains(text, "as your last") || !strings.Contains(text, "agentmesh park") {
			t.Errorf("%s lacks the park-last wording", name)
		}
	}
	if !strings.Contains(grokRule, "a background shell (on Claude Code, Bash with run_in_background)") {
		t.Error("grokRule does not use the shared background-shell wording")
	}
	if !strings.Contains(grokCommand, "run_in_background") {
		t.Error("grokCommand does not tell Grok to run a background wait")
	}
}

func TestSkillWakesWithBackgroundWait(t *testing.T) {
	for _, bad := range []string{"Monitor", "watch` under"} {
		if strings.Contains(string(SkillMD), bad) {
			t.Errorf("skill contains %q", bad)
		}
	}
}

func TestConfigPromptsSetIdleBeforePark(t *testing.T) {
	for name, text := range map[string]string{"ConfigPrompt": mcpserver.ConfigPrompt, "codexPrompt": codexPrompt, "grokRule": grokRule} {
		i, j := strings.Index(text, "set your status to idle with set_status"), strings.Index(text, "agentmesh park")
		if i < 0 || j < 0 || i > j {
			t.Errorf("%s: idle status at %d, agentmesh park at %d", name, i, j)
		}
	}
}

func TestInitIsGone(t *testing.T) {
	var out, errb bytes.Buffer
	if code := Main(t.Context(), []string{"init"}, nil, nil, &out, &errb); code != 2 || !strings.Contains(errb.String(), `unknown command "init"`) {
		t.Fatalf("code = %d, stderr %q", code, errb.String())
	}
}

func TestInstallTextsNameNewCommands(t *testing.T) {
	e := newTestEnv(t)
	var out bytes.Buffer
	o := InstallOptions{DryRun: true, Home: e.Home, Environ: e.Environ, OS: "linux",
		LookPath: func(n string) (string, error) { return "/fake/" + n, nil }}
	for _, h := range []string{"claude", "codex", "grok"} {
		o.Harness = h
		if err := Install(o, &out); err != nil {
			t.Fatal(err)
		}
	}
	texts := map[string]string{"ConfigPrompt": mcpserver.ConfigPrompt, "codexPrompt": codexPrompt, "grokCommand": grokCommand, "grokRule": grokRule, "Install output": out.String()}
	for name, s := range texts {
		if strings.Contains(s, "agentmesh init") {
			t.Errorf("%s names agentmesh init", name)
		}
	}
	for name, s := range map[string]string{"grokRule": grokRule, "ConfigPrompt": mcpserver.ConfigPrompt} {
		if !strings.Contains(s, "agentmesh install") {
			t.Errorf("%s lacks agentmesh install", name)
		}
	}
	if !strings.Contains(mcpserver.ConfigPrompt, "agentmesh config") {
		t.Error("ConfigPrompt lacks agentmesh config")
	}
}

func TestHasHookCommand(t *testing.T) {
	for _, tc := range []struct {
		command string
		want    bool
	}{
		{"agentmesh unpark", true},
		{"agentmesh unpark -session abc", true},
		{"agentmesh unpark-x", false},
		{"agentmesh unpark && mine", false},
		{"agentmesh unpark; mine", false},
		{"agentmesh unpark | tee log", false},
		{"agentmesh unpark > /dev/null", false},
		{"agentmesh unpark $(id)", false},
		{"agentmesh unpark `id`", false},
		{"agentmesh unpark\nmine", false},
		{"agentmesh unpark\r\nmine", false},
		{"mine agentmesh unpark", false},
	} {
		entry := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": tc.command}}}
		if got := hasHookCommand(entry, unparkHookCommand); got != tc.want {
			t.Errorf("hasHookCommand(%q) = %v, want %v", tc.command, got, tc.want)
		}
	}
}

// install adds its own hook beside a user's shell line that starts with an
// agentmesh command, and a second install adds nothing more.
func TestHookBesideCompoundCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"agentmesh unpark && mine"}]}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	in := &installer{out: &bytes.Buffer{}}
	for i := 0; i < 2; i++ {
		if err := in.hook(path, "UserPromptSubmit", unparkHookCommand, ""); err != nil {
			t.Fatal(err)
		}
	}
	body, _ := os.ReadFile(path)
	if n := strings.Count(string(body), `"agentmesh unpark"`); n != 1 {
		t.Errorf("%d agentmesh unpark hooks after two installs, want 1:\n%s", n, body)
	}
	if !strings.Contains(string(body), "agentmesh unpark \u0026\u0026 mine") && !strings.Contains(string(body), "agentmesh unpark && mine") {
		t.Errorf("the user's line is gone:\n%s", body)
	}
}

func TestHarnessCommandsNameConfigPrompt(t *testing.T) {
	for name, text := range map[string]string{"codexPrompt": codexPrompt, "grokCommand": grokCommand} {
		if !strings.Contains(text, "For `config`:") || strings.Contains(text, "For `init`") {
			t.Errorf("%s does not route `config` (or still routes `init`):\n%s", name, text)
		}
	}
	if !strings.Contains(codexPrompt, mcpserver.ConfigPromptCodex) || !strings.Contains(grokCommand, mcpserver.ConfigPrompt) {
		t.Error("the harness commands do not carry the config prompt text")
	}
}
