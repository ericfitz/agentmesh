package cli

// The harness configuration of `agentmesh install`: the MCP entry, the
// hooks, the skill and the prompts. Ported from v1 internal/cli/init.go
// (installer, write with .bak, run, wants, global, claude, codex, grok, mcpEntry,
// codexTimeout, hook, hasHookCommand, mcpConfigured, requireOnPath) with the
// agentmesh names and no identity file (Decision 14). The SessionStart hook
// returned without the identity it carried in v1 (Eric, 2026-10-24).
//
// Every edit is idempotent: a file whose content would not change is not
// written, and a file that does change is first copied to <file>.bak.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ericfitz/agentmesh/internal/profile"
)

const (
	stopHookCommand = "agentmesh stop-hook"
	// subagentHookCommand is Claude Code only (v1 ADR 0016): Codex subagents get
	// their own MCP process, and no other harness has a SubagentStart prompt.
	subagentHookCommand = "agentmesh subagent-hook"
	// unparkHookCommand is the UserPromptSubmit hook of every harness
	// (decision 18): a prompt from the user unparks the session.
	unparkHookCommand = "agentmesh unpark"
	// sessionStartHookCommand is the SessionStart hook of Claude Code and
	// Codex; Grok ignores SessionStart stdout, so grokRule does its job.
	sessionStartHookCommand = "agentmesh session-start-hook"
	// codexSessionStartMatcher is v1's: every Codex session source.
	codexSessionStartMatcher = "startup|resume|clear"
	// shellOperators mark a hook command as a shell line of the user's (a
	// list, pipe, redirection, substitution or subshell), never one of ours.
	shellOperators = ";&|<>$`()\n\r"
)

// InitPrompt is what the `init` MCP prompt (Claude Code) and the Codex custom
// prompt tell the agent to do. It names no file step: the repository's profile
// is already written by `agentmesh config`.
const InitPrompt = initPromptHead + initStepWait + initPromptTail

const initPromptHead = `Set up Agentmesh for this repository:
1. Run ` + "`agentmesh config`" + ` in a shell. Inside a git repository it selects a profile
   for the repository and prints the next step: ` + "`agentmesh register`" + ` when the
   profile talks to a server and holds no credential yet.
2. Call the register tool, then pass the returned "session" on every later
   Agentmesh call. Call receive right after registering, whenever you finish
   a task and before you ask the user a question; pass each batch's token as
   ack on your next receive.
`

// initStepWait is step 3 for every harness except Codex; initStepCodex is
// Codex's (no idle wake, so no background wait).
const initStepWait = `3. So new messages wake you while idle, run ` + "`agentmesh wait`" + ` with Bash
   run_in_background; no timeout is needed. When it exits 0, call receive,
   handle what concerns you, and start it again; on exit 3 or 4 do nothing; on
   exit 2 read stderr, do not restart it in a loop, and tell the user if it
   persists. Never poll receive from model turns to wait. The using-agentmesh
   skill is the full protocol.
`

const initStepCodex = `3. Codex has no idle wake: call receive at the end of each task. The
   using-agentmesh skill is the full protocol.
`

const initPromptTail = `Set your status with set_status at the start of each task; a subagent or a
session registered with a hint does not. Before ending a session with a handoff,
set your status to idle with set_status, then run ` + "`agentmesh park`" + ` as your last
agentmesh action, after the final send or memory write; your next prompt,
register, or any agentmesh tool call except receive unparks.
If the register tool is missing, tell the user to run ` + "`agentmesh install`" + `
from a shell and restart the harness.`

// codexPrompt is the in-session agentmesh command. Codex does not surface MCP
// prompts, so install writes it to ~/.codex/prompts/agentmesh.md
// (/prompts:agentmesh). Codex has no idle wake, so its step 3 is receive at
// the end of each task. Grok Build gets grokCommand at
// ~/.grok/commands/agentmesh.md; its command files follow Claude's $ARGUMENTS
// placeholder.
const codexPrompt = "# Agentmesh\n\nThe user asked for: agentmesh $ARGUMENTS\n\n" +
	"For `init`:\n" + initPromptHead + initStepCodex + initPromptTail + "\n\n" +
	"For anything else, run `agentmesh $ARGUMENTS` in a shell and report the output.\n"

// grokCommand is codexPrompt with the background-wait step 3.
const grokCommand = "# Agentmesh\n\nThe user asked for: agentmesh $ARGUMENTS\n\n" +
	"For `init`:\n" + InitPrompt + "\n\n" +
	"For anything else, run `agentmesh $ARGUMENTS` in a shell and report the output.\n"

// grokRule is written to ~/.grok/rules/agentmesh.md. Grok loads every file
// there into the session.
const grokRule = "# Agentmesh\n\n" +
	"At the start of a session, call the Agentmesh register tool and pass the\n" +
	"returned \"session\" on every later Agentmesh call. So new messages wake you\n" +
	"while idle, run `agentmesh wait` in a background shell (on Claude Code, Bash with run_in_background);\n" +
	"when it exits 0, call receive, handle what concerns you, and start it again;\n" +
	"on exit 3 or 4 do nothing; on exit 2 read stderr, do not restart it in a loop,\n" +
	"and tell the user if it persists. Never poll receive from model turns to wait.\n" +
	"Set your status with set_status at the start of each task; a subagent or a\n" +
	"session registered with a hint does not. Before ending a session with a handoff,\n" +
	"set your status to idle with set_status, then run `agentmesh park` as your last\n" +
	"agentmesh action, after the final send or memory write. The using-agentmesh skill\n" +
	"is the full protocol. If the register tool is missing, tell the user to run\n" +
	"`agentmesh install` and restart Grok.\n"

// installPS1 is the Windows installer one-liner; it puts agentmesh.exe on the
// user PATH.
const installPS1 = "irm https://github.com/ericfitz/agentmesh/releases/latest/download/install.ps1 | iex"

// requireOnPath refuses unless the agentmesh that PATH resolves is this
// binary. The harness configs and hooks start "agentmesh" by name, and an
// unzipped agentmesh.exe is on no PATH, so on Windows install would otherwise
// configure harnesses that cannot start it (or that start an older copy).
func requireOnPath(lookPath func(string) (string, error), executable func() (string, error)) error {
	found, err := lookPath("agentmesh")
	if err != nil {
		return fmt.Errorf("agentmesh.exe is not on your PATH, so the harnesses could not start it. Install it with:\n  %s\nthen open a new terminal and run agentmesh install again", installPS1)
	}
	self, err := executable()
	if err != nil {
		return fmt.Errorf("finding this agentmesh.exe: %w", err)
	}
	if !sameFile(found, self) {
		return fmt.Errorf("the agentmesh.exe on your PATH (%s) is not this agentmesh.exe (%s), so the harnesses would start that one. Install with:\n  %s\nor put this one's directory first on PATH, then open a new terminal and run agentmesh install again", found, self, installPS1)
	}
	return nil
}

// sameFile reports whether a and b name the same file.
func sameFile(a, b string) bool {
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

// InstallOptions configures Install. Zero values mean "detect".
type InstallOptions struct {
	Harness string   // "", "claude", "codex", or "grok": force one harness
	DryRun  bool     // print actions, write nothing
	Home    string   // home directory; "": os.UserHomeDir
	Environ []string // nil: os.Environ
	// LookPath and Run are the harness CLI seams (exec.LookPath / exec.Command).
	LookPath func(string) (string, error)
	Run      func(name string, args ...string) error
	// OS and Executable are the PATH check's seams (runtime.GOOS /
	// os.Executable).
	OS         string
	Executable func() (string, error)
}

// installer carries one install or config run. profile and identity are
// Config's -profile and -identity.
type installer struct {
	InstallOptions
	out               io.Writer
	profile, identity string
}

// fill sets the defaults of every zero field (Install and Uninstall share it).
func (o *InstallOptions) fill() error {
	if o.Home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		o.Home = h
	}
	if o.Environ == nil {
		o.Environ = os.Environ()
	}
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
	}
	if o.Run == nil {
		o.Run = func(name string, args ...string) error {
			cmd := exec.Command(name, args...)
			cmd.Stdout, cmd.Stderr = io.Discard, os.Stderr
			return cmd.Run()
		}
	}
	if o.OS == "" {
		o.OS = runtime.GOOS
	}
	if o.Executable == nil {
		o.Executable = os.Executable
	}
	return nil
}

// Install configures the harnesses on this machine: the MCP entry, the hooks,
// the skill and the prompts (Milestone 6 choice 13, split from init by Eric
// 2026-11-22; ported from v1 internal/cli/init.go).
func Install(o InstallOptions, out io.Writer) error {
	if err := o.fill(); err != nil {
		return err
	}
	switch o.Harness {
	case "", "claude", "codex", "grok":
	default:
		return fmt.Errorf("-harness must be claude, codex, or grok, got %q", o.Harness)
	}
	if o.OS == "windows" {
		if err := requireOnPath(o.LookPath, o.Executable); err != nil {
			return err
		}
	}
	in := &installer{InstallOptions: o, out: out}
	return in.global()
}

// RunInstall is `agentmesh install [-harness H] [-dry-run]`.
func RunInstall(ctx context.Context, args []string, environ []string, stdin io.Reader, stdout, stderr io.Writer) int {
	_, _ = ctx, stdin
	fs := newFlagSet("install", stderr)
	var o InstallOptions
	fs.StringVar(&o.Harness, "harness", "", "configure only this harness: claude, codex or grok")
	fs.BoolVar(&o.DryRun, "dry-run", false, "print the actions and write nothing")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "agentmesh install: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	switch o.Harness {
	case "", "claude", "codex", "grok":
	default:
		_, _ = fmt.Fprintf(stderr, "agentmesh install: -harness must be claude, codex, or grok, got %q\n", o.Harness)
		return 2
	}
	o.Environ = environ
	if h, ok := profile.Getenv(environ, "HOME"); ok {
		o.Home = h
	}
	if err := Install(o, stdout); err != nil {
		return fail(stderr, err)
	}
	return 0
}

func (in *installer) say(format string, a ...any) { _, _ = fmt.Fprintf(in.out, format+"\n", a...) }

// write writes path (creating parents). A file that already holds data is left
// alone (nothing written, no backup); one that differs is copied to path.bak
// first.
func (in *installer) write(path string, data []byte) error {
	old, readErr := os.ReadFile(path)
	exists := readErr == nil
	if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}
	if exists && string(old) == string(data) {
		in.say("  unchanged %s", path)
		return nil
	}
	if in.DryRun {
		if exists {
			in.say("would update %s (backup at %s.bak)", path, path)
		} else {
			in.say("would write %s", path)
		}
		return nil
	}
	if exists {
		if err := os.WriteFile(path+".bak", old, 0o600); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return err
	}
	if exists {
		in.say("updated %s (backup at %s.bak)", path, path)
	} else {
		in.say("wrote %s", path)
	}
	return nil
}

// run invokes a harness CLI, or only reports it under DryRun.
func (in *installer) run(name string, args ...string) error {
	if in.DryRun {
		in.say("would have run %s %s", name, strings.Join(args, " "))
		return nil
	}
	return in.Run(name, args...)
}

// wants reports whether harness h should be configured: forced by -harness,
// else detected by its home directory existing.
func (in *installer) wants(h, dir string) bool {
	if in.Harness != "" {
		return in.Harness == h
	}
	_, err := os.Stat(dir)
	return err == nil
}

func (in *installer) global() error {
	claudeDir := filepath.Join(in.Home, ".claude")
	codexDir := filepath.Join(in.Home, ".codex")
	grokDir := filepath.Join(in.Home, ".grok")
	did := false
	if in.wants("claude", claudeDir) {
		did = true
		if err := in.claude(claudeDir); err != nil {
			return err
		}
	}
	if in.wants("codex", codexDir) {
		did = true
		if err := in.codex(codexDir); err != nil {
			return err
		}
	}
	if in.wants("grok", grokDir) {
		did = true
		if err := in.grok(grokDir); err != nil {
			return err
		}
	}
	if !did {
		in.say("no harness found (no %s, %s, or %s); use -harness claude|codex|grok to force one", claudeDir, codexDir, grokDir)
		return nil
	}
	if err := in.defaultProfile(); err != nil {
		return err
	}
	in.say("done: restart the harness, then run `agentmesh config` inside each repository")
	return nil
}

// defaultProfile writes config.json with profiles.default = {mode: local} when
// the file is absent, and leaves an existing file alone.
func (in *installer) defaultProfile() error {
	dir, err := profile.ConfigDir(in.Environ)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "config.json")
	if _, err := os.Stat(path); err == nil {
		in.say("  %s already present", path)
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if in.DryRun {
		in.say("would write %s", path)
		return nil
	}
	cfg := profile.Config{Path: path, Profiles: map[string]profile.Profile{"default": {Name: "default", Mode: profile.ModeLocal}}}
	if err := cfg.Save(); err != nil {
		return err
	}
	in.say("wrote %s", path)
	return nil
}

func (in *installer) claude(dir string) error {
	in.say("Claude Code:")
	if err := in.mcpEntry("claude", []string{"mcp", "remove", "-s", "user", "agentmesh"}, []string{"mcp", "add", "-s", "user", "agentmesh", "--", "agentmesh", "mcp"},
		`{ "mcpServers": { "agentmesh": { "command": "agentmesh", "args": ["mcp"] } } }`+" in ~/.claude.json"); err != nil {
		return err
	}
	if err := in.hooks(filepath.Join(dir, "settings.json"),
		hookSpec{"SessionStart", sessionStartHookCommand, ""}, hookSpec{"Stop", stopHookCommand, ""},
		hookSpec{"SubagentStart", subagentHookCommand, ""}, hookSpec{"UserPromptSubmit", unparkHookCommand, ""}); err != nil {
		return err
	}
	return in.write(filepath.Join(dir, skillPath), SkillMD)
}

func (in *installer) codex(dir string) error {
	in.say("Codex:")
	if err := in.mcpEntry("codex", []string{"mcp", "remove", "agentmesh"}, []string{"mcp", "add", "agentmesh", "--", "agentmesh", "mcp"},
		"[mcp_servers.agentmesh]\n  command = \"agentmesh\"\n  args = [\"mcp\"]\n  tool_timeout_sec = 300\n  in ~/.codex/config.toml"); err != nil {
		return err
	}
	if err := in.codexTimeout(filepath.Join(dir, "config.toml")); err != nil {
		return err
	}
	if err := in.hooks(filepath.Join(dir, "hooks.json"), hookSpec{"SessionStart", sessionStartHookCommand, codexSessionStartMatcher},
		hookSpec{"Stop", stopHookCommand, ""}, hookSpec{"UserPromptSubmit", unparkHookCommand, ""}); err != nil {
		return err
	}
	if err := in.write(filepath.Join(dir, "prompts", "agentmesh.md"), []byte(codexPrompt)); err != nil {
		return err
	}
	if err := in.write(filepath.Join(in.Home, ".agents", skillPath), SkillMD); err != nil {
		return err
	}
	in.say("  Codex asks you to trust the SessionStart, Stop and UserPromptSubmit hooks the first time they run; accept them")
	return nil
}

func (in *installer) grok(dir string) error {
	in.say("Grok Build:")
	// Default tool_timeout_sec is 6000, already above any receive wait.
	if err := in.mcpEntry("grok",
		[]string{"mcp", "remove", "--scope", "user", "agentmesh"},
		[]string{"mcp", "add", "--scope", "user", "agentmesh", "--", "agentmesh", "mcp"},
		"[mcp_servers.agentmesh]\n  command = \"agentmesh\"\n  args = [\"mcp\"]\n  in ~/.grok/config.toml"); err != nil {
		return err
	}
	// Grok reads Stop hook stdout, and ~/.grok/hooks/*.json is trusted.
	if err := in.hooks(filepath.Join(dir, "hooks", "agentmesh.json"), hookSpec{"Stop", stopHookCommand, ""}, hookSpec{"UserPromptSubmit", unparkHookCommand, ""}); err != nil {
		return err
	}
	if err := in.write(filepath.Join(dir, skillPath), SkillMD); err != nil {
		return err
	}
	if err := in.write(filepath.Join(dir, "commands", "agentmesh.md"), []byte(grokCommand)); err != nil {
		return err
	}
	return in.write(filepath.Join(dir, "rules", "agentmesh.md"), []byte(grokRule))
}

// mcpEntry registers the MCP server through the harness's own CLI so the
// entry lands in the right file and format; without the CLI it prints the
// snippet to add by hand. Remove-then-add leaves the same entry on every run.
func (in *installer) mcpEntry(cli string, remove, add []string, snippet string) error {
	if _, err := in.LookPath(cli); err != nil {
		in.say("  %s CLI not on PATH; add this yourself:\n  %s", cli, snippet)
		return nil
	}
	_ = in.run(cli, remove...) // absent entry is fine
	if err := in.run(cli, add...); err != nil {
		return fmt.Errorf("%s %s: %w", cli, strings.Join(add, " "), err)
	}
	if !in.DryRun {
		in.say("  registered the agentmesh MCP server via %s %s", cli, strings.Join(add, " "))
	}
	return nil
}

// codexTimeout ensures tool_timeout_sec = 300 under [mcp_servers.agentmesh] (a
// text edit; no TOML parser). A long receive wait must not be cut off by
// Codex's default tool timeout.
func (in *installer) codexTimeout(path string) error {
	body, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // codex mcp add did not run (CLI missing); the snippet covers it
		}
		return err
	}
	lines := strings.Split(string(body), "\n")
	start := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == "[mcp_servers.agentmesh]" {
			start = i
			break
		}
	}
	if start < 0 {
		return nil
	}
	for i := start + 1; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if strings.HasPrefix(t, "[") {
			break
		}
		if strings.HasPrefix(t, "tool_timeout_sec") {
			return nil
		}
	}
	out := append([]string{}, lines[:start+1]...)
	out = append(out, "tool_timeout_sec = 300")
	out = append(out, lines[start+1:]...)
	return in.write(path, []byte(strings.Join(out, "\n")))
}

// hookSpec is one event hook for in.hooks.
type hookSpec struct{ event, cmd, matcher string }

// hook merges one event hook; see hooks.
func (in *installer) hook(path, event, cmd, matcher string) error {
	return in.hooks(path, hookSpec{event, cmd, matcher})
}

// hooks merges event hooks running their commands into a Claude Code
// settings.json, Codex hooks.json, or Grok hooks file, leaving everything else
// in the file alone (Go's encoder re-sorts object keys and re-indents; numbers
// keep their text through json.Number). A hook
// already present is not added again; a file that already runs every hook is
// not rewritten at all; otherwise the file is written once, so its .bak holds
// the file as it was before install touched it. A "hooks" value, or an event's
// value, of a shape other than Claude Code's is refused rather than replaced.
func (in *installer) hooks(path string, specs ...hookSpec) error {
	doc := map[string]any{}
	if body, err := os.ReadFile(path); err == nil {
		if doc, err = decodeObject(body); err != nil {
			return fmt.Errorf("%s: %w (fix or remove it, then rerun)", path, err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	hooks := map[string]any{}
	if v, ok := doc["hooks"]; ok && v != nil {
		m, isMap := v.(map[string]any)
		if !isMap {
			return fmt.Errorf("%s: \"hooks\" is not an object (fix or remove it, then rerun)", path)
		}
		hooks = m
	}
	added := false
	for _, sp := range specs {
		var entries []any
		if v, ok := hooks[sp.event]; ok && v != nil {
			list, isList := v.([]any)
			if !isList {
				return fmt.Errorf("%s: hooks.%s is not an array (fix or remove it, then rerun)", path, sp.event)
			}
			entries = list
		}
		present := false
		for _, s := range entries {
			if hasHookCommand(s, sp.cmd) {
				present = true
				break
			}
		}
		if present {
			in.say("  %s hook already present in %s", sp.event, path)
			continue
		}
		entry := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": sp.cmd}}}
		if sp.matcher != "" {
			entry["matcher"] = sp.matcher
		}
		hooks[sp.event] = append(entries, entry)
		in.say("  %s hook: %s", sp.event, sp.cmd)
		added = true
	}
	if !added {
		return nil
	}
	doc["hooks"] = hooks
	body, err := encodeHooksDoc(doc)
	if err != nil {
		return err
	}
	return in.write(path, body)
}

// encodeHooksDoc encodes a hooks file the one way install and uninstall write
// it: two-space indent and no HTML escaping, so the user's other commands keep
// their && and >.
func encodeHooksDoc(doc map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decodeObject decodes one JSON object, numbers as json.Number so that a
// rewrite keeps their text. Anything else at the top level (null, an array, a
// scalar) or trailing data is refused.
func decodeObject(body []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after the JSON object")
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("not a JSON object")
	}
	return m, nil
}

// hasHookCommand reports whether a hook entry already runs cmd (as the whole
// command or followed by arguments, so "agentmesh stop-hook" does not match
// "agentmesh stop-hook-x"). A command holding a shell operator
// ("agentmesh unpark && mine") is the user's own, not agentmesh's: install adds
// its hook beside it and uninstall leaves it.
func hasHookCommand(entry any, cmd string) bool {
	m, _ := entry.(map[string]any)
	inner, _ := m["hooks"].([]any)
	for _, h := range inner {
		hm, _ := h.(map[string]any)
		c, _ := hm["command"].(string)
		if c == cmd || (strings.HasPrefix(c, cmd+" ") && !strings.ContainsAny(c, shellOperators)) {
			return true
		}
	}
	return false
}

// mcpConfigured is a cheap check that some harness knows about agentmesh.
func (in *installer) mcpConfigured() bool {
	for _, p := range []string{
		filepath.Join(in.Home, ".claude.json"),
		filepath.Join(in.Home, ".codex", "config.toml"),
		filepath.Join(in.Home, ".grok", "config.toml"),
	} {
		if body, err := os.ReadFile(p); err == nil && strings.Contains(string(body), "agentmesh") {
			return true
		}
	}
	return false
}
