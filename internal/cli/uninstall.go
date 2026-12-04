package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/ericfitz/agentmesh/internal/procs"
	"github.com/ericfitz/agentmesh/internal/profile"
	"github.com/ericfitz/agentmesh/internal/sessionstate"
)

// UninstallOptions configures Uninstall; it reverses Install (design
// 2026-11-22-uninstall-design.md).
type UninstallOptions struct {
	InstallOptions
	Purge bool // also delete the config and data directories
	// Stdin answers the purge confirmation (nil reads as end of input, which
	// cancels); Procs is the process table the live-session check reads (nil:
	// the real one).
	Stdin io.Reader
	Procs procs.Table
}

// Uninstall removes what Install configured: per harness the MCP entry, the
// agentmesh hooks, the skill and the prompts; with Purge also the config and
// data directories. Everything else in the harness files is kept. A second run
// finds nothing left and succeeds.
func Uninstall(o UninstallOptions, out io.Writer) error {
	if err := o.fill(); err != nil {
		return err
	}
	switch o.Harness {
	case "", "claude", "codex", "grok":
	default:
		return fmt.Errorf("-harness must be claude, codex, or grok, got %q", o.Harness)
	}
	in := &installer{InstallOptions: o.InstallOptions, out: out}
	// Refuse before anything is deleted, including the harness files.
	var purge []purgeDir
	if o.Purge {
		var err error
		if purge, err = in.planPurge(); err != nil {
			return err
		}
	}
	claudeDir := filepath.Join(in.Home, ".claude")
	codexDir := filepath.Join(in.Home, ".codex")
	grokDir := filepath.Join(in.Home, ".grok")
	did := false
	for _, h := range []struct {
		name, dir string
		run       func(string) error
	}{{"claude", claudeDir, in.unClaude}, {"codex", codexDir, in.unCodex}, {"grok", grokDir, in.unGrok}} {
		if in.wants(h.name, h.dir) {
			did = true
			if err := h.run(h.dir); err != nil {
				return err
			}
		}
	}
	if !did {
		in.say("no harness found (no %s, %s, or %s); use -harness claude|codex|grok to force one", claudeDir, codexDir, grokDir)
	}
	if o.Purge {
		var err error
		if purge, err = in.confirmPurge(purge, o.Stdin, o.Procs); err != nil {
			return err
		}
	}
	for _, d := range purge {
		if err := in.remove(d.resolved); err != nil {
			return err
		}
		if d.given != d.resolved {
			if err := in.remove(d.given); err != nil {
				return err
			}
		}
	}
	if o.Purge {
		in.say("server identities stay registered; an administrator removes them")
	}
	exe, err := in.Executable()
	if err != nil {
		exe = "agentmesh"
	}
	in.say("delete the binary: %s", exe)
	if dir := winDir(exe); in.OS == "windows" && in.isScriptInstallDir(dir) {
		in.say("and remove %s from your user PATH", dir)
	}
	in.say("restart the harness")
	return nil
}

// RunUninstall is `agentmesh uninstall [-purge] [-harness H] [-dry-run]`.
func RunUninstall(ctx context.Context, args []string, environ []string, stdin io.Reader, stdout, stderr io.Writer) int {
	_ = ctx
	fs := newFlagSet("uninstall", stderr)
	var o UninstallOptions
	fs.BoolVar(&o.Purge, "purge", false, "also delete the config and data directories (credentials, tokens, local database); refuses while a session is live, asks you to type yes")
	fs.StringVar(&o.Harness, "harness", "", "unconfigure only this harness: claude, codex or grok")
	fs.BoolVar(&o.DryRun, "dry-run", false, "print the actions and change nothing")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "agentmesh uninstall: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	switch o.Harness {
	case "", "claude", "codex", "grok":
	default:
		_, _ = fmt.Fprintf(stderr, "agentmesh uninstall: -harness must be claude, codex, or grok, got %q\n", o.Harness)
		return 2
	}
	o.Environ = environ
	o.Stdin = stdin
	if h, ok := profile.Getenv(environ, "HOME"); ok {
		o.Home = h
	}
	if err := Uninstall(o, stdout); err != nil {
		return fail(stderr, err)
	}
	return 0
}

// confirmPurge runs after the harness steps, so a harness restarted from here
// on no longer starts agentmesh. It refuses while a session is live, or when it
// cannot tell, then lists what will be deleted and deletes only after an exact
// "yes" line; it returns the directories still to delete (none when there is
// nothing to purge). Empty directories go without a question. A dry run lists
// them and asks nothing.
func (in *installer) confirmPurge(plan []purgeDir, stdin io.Reader, t procs.Table) ([]purgeDir, error) {
	var targets []purgeDir
	ask := false // only a directory with something in it is worth a question
	for _, d := range plan {
		if _, err := os.Lstat(d.given); err != nil {
			continue // missing: nothing to delete
		}
		targets = append(targets, d)
		if entries, err := os.ReadDir(d.resolved); err == nil && len(entries) > 0 {
			ask = true
		}
	}
	if len(targets) == 0 {
		in.say("-purge: nothing to delete (the config and data directories do not exist)")
		return nil, nil
	}
	if !ask {
		return targets, nil // empty directories only
	}
	if in.DryRun {
		return targets, nil // remove prints each "would remove"
	}
	if t == nil {
		t = processTable
	}
	dataDir := plan[len(plan)-1].resolved
	if err := refuseLive(dataDir, t); err != nil {
		return nil, err
	}
	in.say("-purge deletes these directories and everything in them (credentials, bearer caches, session state, logs, the local database):")
	for _, d := range targets {
		in.say("  %s", d.resolved)
		if d.given != d.resolved {
			in.say("  %s (link)", d.given)
		}
	}
	_, _ = fmt.Fprint(in.out, "Type yes to continue: ")
	line := ""
	if stdin != nil {
		line, _ = bufio.NewReader(io.LimitReader(stdin, 4096)).ReadString('\n')
	}
	if !stdinIsTerminal(stdin) {
		_, _ = fmt.Fprintln(in.out) // no echoed Enter: end the prompt's line
	}
	if strings.TrimRight(line, "\r\n") != "yes" {
		in.say("")
		return nil, errors.New("purge cancelled; the harness steps above ran, nothing in the config or data directories was deleted")
	}
	// A session may have started while the question waited.
	if err := refuseLive(dataDir, t); err != nil {
		return nil, err
	}
	return targets, nil
}

// refuseLive is the purge's refusal while a session of dataDir is live.
func refuseLive(dataDir string, t procs.Table) error {
	live, err := liveSessions(dataDir, t)
	if err != nil {
		return err
	}
	if len(live) > 0 {
		return fmt.Errorf("refusing -purge: %d live agentmesh session(s): %s; quit every harness session (run uninstall from a shell outside any harness), then run agentmesh uninstall -purge again (a state file in %s whose processes are gone for good can be deleted by hand); the harness steps above ran, nothing in the config or data directories was deleted", len(live), strings.Join(live, ", "), sessionstate.Dir(dataDir))
	}
	return nil
}

// liveSessions lists the sessions of dataDir's state files whose MCP server or
// harness is still running (what Sweep keeps). A state file it cannot read
// refuses the purge: liveness cannot be verified.
func liveSessions(dataDir string, t procs.Table) ([]string, error) {
	return liveSessionsWith(dataDir, t, os.ReadDir)
}

// liveSessionsWith is liveSessions over an injectable directory read. The
// sessions path is checked first: absent means no sessions; anything that is
// not a directory (a symlink is followed, as the rest of the purge follows a
// symlinked directory; a dangling one is not a directory) refuses, and so does
// any read error once the directory is known to exist. The check is needed
// because on Windows reading a regular file as a directory reports a
// not-exist error, which would otherwise read as "no sessions".
func liveSessionsWith(dataDir string, t procs.Table, readDir func(string) ([]os.DirEntry, error)) ([]string, error) {
	dir := sessionstate.Dir(dataDir)
	li, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("refusing -purge: cannot tell whether a session is live: %w", err)
	}
	if li.Mode()&os.ModeSymlink != 0 {
		if li, err = os.Stat(dir); err != nil {
			return nil, fmt.Errorf("refusing -purge: cannot tell whether a session is live: %w", err)
		}
	}
	if !li.IsDir() {
		return nil, fmt.Errorf("refusing -purge: cannot tell whether a session is live: %s is not a directory", dir)
	}
	entries, err := readDir(dir)
	if err != nil {
		return nil, fmt.Errorf("refusing -purge: cannot tell whether a session is live: %w", err)
	}
	var live []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		f, err := sessionstate.ReadHeader(dataDir, strings.TrimSuffix(name, ".json"))
		if err != nil {
			return nil, fmt.Errorf("refusing -purge: cannot tell whether %s is a live session (%v); delete it yourself if no harness uses it, then rerun", filepath.Join(sessionstate.Dir(dataDir), name), err)
		}
		mcpLive, err := pidLive(t, f.MCPPID, 0)
		if err != nil {
			return nil, err
		}
		harnessLive, err := pidLive(t, f.HarnessPID, f.HarnessStart)
		if err != nil {
			return nil, err
		}
		if mcpLive || harnessLive {
			label := f.DisplayName
			if label == "" {
				label = f.Session
			}
			live = append(live, fmt.Sprintf("%s (harness pid %d, mcp pid %d)", label, f.HarnessPID, f.MCPPID))
		}
	}
	return live, nil
}

// pidLive is procs.Alive without its fail-open: only procs.ErrGone means the
// process is not running; any other error reading the process table means
// liveness cannot be verified, which refuses the purge. A zero pid (none
// recorded) is not live; a start of 0 (not recorded) matches any process.
func pidLive(t procs.Table, pid int, start int64) (bool, error) {
	if pid <= 0 {
		return false, nil
	}
	got, err := t.StartTime(pid)
	if errors.Is(err, procs.ErrGone) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("refusing -purge: cannot tell whether process %d of a session is running: %w", pid, err)
	}
	return start == 0 || got == 0 || got == start, nil
}

// purgeDir is one directory -purge deletes: as the setting names it (given,
// possibly a symlink) and with its symlinks resolved (resolved, what is
// checked and emptied first).
type purgeDir struct{ given, resolved string }

// Names agentmesh writes at the top level of its two directories. Sources:
// config.json (internal/profile, atomicfile), credentials/ (profile.CredentialDir,
// internal/credential), trust/ (internal/trust.Dir); agentmesh.sqlite and its
// -wal, -shm and -journal files (profile.SQLitePath, the SQLite engine),
// tokens/ (internal/client/server.go, internal/credential), sessions/
// (internal/sessionstate.Dir, with .state.lock and .register.lock inside),
// logs/ (internal/diaglog: the per-process mcp, tui and hook
// files). A name may also carry atomicfile's ".tmp-<16 hex>" suffix or a
// ".bak" suffix (config.json.bak). Finder's .DS_Store is allowed in both. A
// profile's "sqlite" database in the data directory (any name) is allowed by
// profileDatabases.
var (
	configDirNames = []string{"config.json", "credentials", "trust", "deploy", ".DS_Store"}
	dataDirNames   = []string{"agentmesh.sqlite", "agentmesh.sqlite-wal", "agentmesh.sqlite-shm", "agentmesh.sqlite-journal", "tokens", "sessions", "logs", ".DS_Store"}
	purgeSuffix    = regexp.MustCompile(`(\.bak|\.tmp-[0-9a-f]{16})$`)
)

// planPurge resolves and checks the config and data directories: neither may
// be the home directory, a root or an ancestor of home (as an identity, not a
// spelling), and neither may hold a top-level entry agentmesh does not write.
// Nothing is deleted here; any refusal covers both directories.
func (in *installer) planPurge() ([]purgeDir, error) {
	cfg, err := profile.ConfigDir(in.Environ)
	if err != nil {
		return nil, err
	}
	data, err := profile.DataDir(in.Environ)
	if err != nil {
		return nil, err
	}
	homes := []string{in.Home}
	if up, ok := profile.Getenv(in.Environ, "USERPROFILE"); ok && up != "" {
		homes = append(homes, up)
	}
	var plan []purgeDir
	for _, d := range []struct {
		dir     string
		allowed []string
	}{{cfg, configDirNames}, {data, dataDirNames}} {
		// Absolute first, so what is checked is what is removed.
		abs, err := filepath.Abs(d.dir)
		if err != nil {
			return nil, err
		}
		if err := purgeTarget(abs, homes...); err != nil {
			return nil, fmt.Errorf("%w (setting value %q)", err, d.dir)
		}
		resolved := resolveExisting(abs)
		allowed := d.allowed
		if d.dir == data {
			allowed = append(slices.Clone(allowed), profileDatabases(cfg, resolved)...)
		}
		if d.dir == cfg {
			names, err := deployments(resolved)
			if err != nil {
				return nil, err
			}
			if len(names) > 0 {
				return nil, fmt.Errorf("refusing -purge: %s holds agentmesh-deploy deployments (%s): remove each with agentmesh-deploy down -purge -name NAME first; nothing was deleted", filepath.Join(resolved, "deploy"), strings.Join(names, ", "))
			}
		}
		strangers, err := unexpectedEntries(resolved, allowed)
		if err != nil {
			return nil, err
		}
		if len(strangers) > 0 {
			return nil, fmt.Errorf("refusing -purge: %s holds entries agentmesh does not write: %s (check AGENTMESH_CONFIG_DIR, AGENTMESH_DATA_DIR, XDG_CONFIG_HOME and XDG_DATA_HOME; move or delete them yourself); nothing was deleted", resolved, strings.Join(strangers, ", "))
		}
		plan = append(plan, purgeDir{given: abs, resolved: resolved})
	}
	return plan, nil
}

// deployments lists the deployment state directories under <cfg>/deploy
// (agentmesh-deploy's; its lock files are plain files and do not count).
func deployments(cfg string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(cfg, "deploy"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// profileDatabases names the SQLite files (with their -wal, -shm and -journal
// companions) of the profiles in cfg's config.json whose "sqlite" setting puts
// the database directly in dataDir, when it is not a directory (a database
// never is; a profile naming a user's directory must not make it pass). A
// relative setting resolves against the working directory, as at run time. A
// config.json that does not load adds nothing, so its databases count as
// strangers (the refusal fails safe).
func profileDatabases(cfg, dataDir string) []string {
	c, err := profile.Load(filepath.Join(cfg, "config.json"))
	if err != nil {
		return nil
	}
	dirInfo, err := os.Stat(dataDir)
	if err != nil {
		return nil
	}
	var names []string
	for _, p := range c.Profiles {
		if p.SQLite == "" {
			continue
		}
		abs, err := filepath.Abs(p.SQLite)
		if err != nil {
			continue
		}
		if parent, err := os.Stat(filepath.Dir(abs)); err != nil || !os.SameFile(parent, dirInfo) {
			continue
		}
		if fi, err := os.Lstat(abs); err == nil && fi.IsDir() {
			continue
		}
		base := filepath.Base(abs)
		names = append(names, base, base+"-wal", base+"-shm", base+"-journal")
	}
	return names
}

// unexpectedEntries lists the top-level names of dir that are not allowed (a
// missing directory has none).
func unexpectedEntries(dir string, allowed []string) ([]string, error) {
	st, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		// On Windows reading a regular file as a directory reports not-exist,
		// which would read as an empty directory.
		return nil, fmt.Errorf("refusing -purge: %s is not a directory; nothing was deleted", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !slices.Contains(allowed, purgeSuffix.ReplaceAllString(e.Name(), "")) {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

// purgeTarget refuses a directory whose deletion would take a home directory
// with it: the directory is a filesystem root, or is the same directory
// (os.SameFile, so a case variant or an alias such as macOS's
// /System/Volumes/Data counts) as a home or any of its ancestors. Homes and
// ancestors are checked as spelled and with symlinks resolved; a directory that
// does not exist is compared by cleaned path only.
func purgeTarget(dir string, homes ...string) error {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("refusing -purge: cannot make %s absolute", dir)
	}
	d := resolveExisting(absDir)
	dInfo, dErr := os.Stat(d)
	refuse := fmt.Errorf("refusing -purge: %s is your home directory, a filesystem root, or contains your home directory (check AGENTMESH_CONFIG_DIR, AGENTMESH_DATA_DIR, XDG_CONFIG_HOME and XDG_DATA_HOME); nothing was deleted", dir)
	if filepath.Dir(d) == d {
		return refuse
	}
	for _, home := range homes {
		if home == "" {
			continue
		}
		absHome, err := filepath.Abs(home)
		if err != nil {
			return fmt.Errorf("refusing -purge: cannot make %s absolute", home)
		}
		for _, start := range []string{filepath.Clean(absHome), resolveExisting(absHome)} {
			for cur := start; ; cur = filepath.Dir(cur) {
				if cur == d {
					return refuse
				}
				if dErr == nil {
					if ci, err := os.Stat(cur); err == nil && os.SameFile(dInfo, ci) {
						return refuse
					}
				}
				if filepath.Dir(cur) == cur {
					break
				}
			}
		}
	}
	return nil
}

// resolveExisting cleans p and resolves its symlinks; a path that does not
// exist (yet) is only cleaned.
func resolveExisting(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// winDir is the directory part of a Windows path, whatever the host's
// separator.
func winDir(p string) string {
	if i := strings.LastIndexAny(p, `\/`); i >= 0 {
		return p[:i]
	}
	return "."
}

// isScriptInstallDir reports whether dir is where install.ps1 puts the binary:
// AGENTMESH_INSTALL_DIR, else %LocalAppData%\Programs\agentmesh. Any other
// location (Scoop, winget, a manual copy) is not on a PATH entry agentmesh added.
func (in *installer) isScriptInstallDir(dir string) bool {
	norm := func(p string) string { return strings.ToLower(strings.TrimRight(strings.ReplaceAll(p, "/", `\`), `\`)) }
	if v, ok := profile.Getenv(in.Environ, "AGENTMESH_INSTALL_DIR"); ok && v != "" {
		return norm(dir) == norm(v)
	}
	if v, ok := profile.Getenv(in.Environ, "LOCALAPPDATA"); ok && v != "" {
		return norm(dir) == norm(v+`\Programs\agentmesh`)
	}
	return false
}

func (in *installer) unClaude(dir string) error {
	in.say("Claude Code:")
	in.mcpUnentry("claude", []string{"mcp", "remove", "-s", "user", "agentmesh"}, `the "agentmesh" entry under mcpServers in ~/.claude.json`)
	if _, err := in.unhooks(filepath.Join(dir, "settings.json"),
		hookSpec{event: "SessionStart", cmd: sessionStartHookCommand}, hookSpec{event: "Stop", cmd: stopHookCommand},
		hookSpec{event: "SubagentStart", cmd: subagentHookCommand}, hookSpec{event: "UserPromptSubmit", cmd: unparkHookCommand}); err != nil {
		return err
	}
	if err := in.remove(filepath.Dir(filepath.Join(dir, skillPath))); err != nil {
		return err
	}
	in.removeIfEmpty(filepath.Join(dir, "skills"))
	return nil
}

func (in *installer) unCodex(dir string) error {
	in.say("Codex:")
	in.mcpUnentry("codex", []string{"mcp", "remove", "agentmesh"}, "the [mcp_servers.agentmesh] table in ~/.codex/config.toml")
	if _, err := in.unhooks(filepath.Join(dir, "hooks.json"),
		hookSpec{event: "SessionStart", cmd: sessionStartHookCommand}, hookSpec{event: "Stop", cmd: stopHookCommand}, hookSpec{event: "UserPromptSubmit", cmd: unparkHookCommand}); err != nil {
		return err
	}
	for _, p := range []string{filepath.Join(dir, "prompts", "agentmesh.md"), filepath.Join(dir, "prompts", "agentmesh.md.bak")} {
		if err := in.remove(p); err != nil {
			return err
		}
	}
	if err := in.remove(filepath.Dir(filepath.Join(in.Home, ".agents", skillPath))); err != nil {
		return err
	}
	in.removeIfEmpty(filepath.Join(dir, "prompts"), filepath.Join(in.Home, ".agents", "skills"))
	return nil
}

func (in *installer) unGrok(dir string) error {
	in.say("Grok Build:")
	in.mcpUnentry("grok", []string{"mcp", "remove", "--scope", "user", "agentmesh"}, "the [mcp_servers.agentmesh] table in ~/.grok/config.toml")
	hooksFile := filepath.Join(dir, "hooks", "agentmesh.json")
	gone, err := in.unhooks(hooksFile,
		hookSpec{event: "Stop", cmd: stopHookCommand}, hookSpec{event: "UserPromptSubmit", cmd: unparkHookCommand})
	if err != nil {
		return err
	}
	// The hooks file is agentmesh's own: once it is gone (or, in a dry run,
	// would be) so is its backup. A file the user added hooks to stays, and so
	// does the .bak of its old text.
	if gone {
		if err := in.remove(hooksFile + ".bak"); err != nil {
			return err
		}
	}
	for _, p := range []string{
		filepath.Dir(filepath.Join(dir, skillPath)),
		filepath.Join(dir, "commands", "agentmesh.md"),
		filepath.Join(dir, "commands", "agentmesh.md.bak"),
		filepath.Join(dir, "rules", "agentmesh.md"),
		filepath.Join(dir, "rules", "agentmesh.md.bak"),
	} {
		if err := in.remove(p); err != nil {
			return err
		}
	}
	in.removeIfEmpty(filepath.Join(dir, "hooks"), filepath.Join(dir, "commands"), filepath.Join(dir, "rules"), filepath.Join(dir, "skills"))
	return nil
}

// removeIfEmpty deletes each directory that holds nothing (install creates
// these; one the user keeps files in stays). A dry run, which removes nothing,
// reports only directories that are empty already. It is tidying: a path that
// cannot be read or removed (not a directory, filled meanwhile) is reported and
// skipped, never a failure that stops the rest of uninstall.
func (in *installer) removeIfEmpty(dirs ...string) {
	for _, d := range dirs {
		entries, err := os.ReadDir(d)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			in.say("  left %s: %v", d, err)
			continue
		}
		if len(entries) > 0 {
			continue
		}
		if in.DryRun {
			in.say("would remove empty %s", d)
			continue
		}
		if err := os.Remove(d); err != nil {
			in.say("  left %s: %v", d, err)
			continue
		}
		in.say("removed empty %s", d)
	}
}

// mcpUnentry removes the MCP entry through the harness's own CLI. It warns and
// goes on when the CLI fails (the entry may be absent); without the CLI it
// prints what to remove by hand.
func (in *installer) mcpUnentry(cli string, remove []string, snippet string) {
	if _, err := in.LookPath(cli); err != nil {
		in.say("  %s CLI not on PATH; remove this yourself: %s", cli, snippet)
		return
	}
	if err := in.run(cli, remove...); err != nil {
		in.say("  %s %s: %v (no entry, or remove it by hand: %s)", cli, strings.Join(remove, " "), err, snippet)
		return
	}
	if !in.DryRun {
		in.say("  removed the agentmesh MCP server via %s %s", cli, strings.Join(remove, " "))
	}
}

// remove deletes a file or a directory tree; an absent path (or one under a
// file, which cannot exist) is reported, not an error.
func (in *installer) remove(path string) error {
	if _, err := os.Lstat(path); err != nil {
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			in.say("  not present %s", path)
			return nil
		}
		return err
	}
	if in.DryRun {
		in.say("would remove %s", path)
		return nil
	}
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	in.say("removed %s", path)
	return nil
}

// unhooks removes, for each spec, the inner hooks under spec.event that run
// spec.cmd from a hooks file and drops the entries, events and "hooks" object
// they leave empty; everything else stays. A file that does not change is not
// rewritten; one that changes is written once with a .bak, or deleted when
// nothing is left in it (install creates these files when they are missing, so
// an empty object left behind is install's, and deleting it writes no .bak).
// It reports whether the file is absent afterwards (in a dry run: would be). A
// missing file is nothing to do; a file, a "hooks" value or one of these events' values of a shape install
// would refuse is refused the same way (install checks only its own events, and
// so does this).
func (in *installer) unhooks(path string, specs ...hookSpec) (bool, error) {
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	doc, err := decodeObject(body)
	if err != nil {
		return false, fmt.Errorf("%s: %w (fix or remove it, then rerun)", path, err)
	}
	var hooks map[string]any
	if v, ok := doc["hooks"]; ok && v != nil {
		m, isMap := v.(map[string]any)
		if !isMap {
			return false, fmt.Errorf("%s: \"hooks\" is not an object (fix or remove it, then rerun)", path)
		}
		hooks = m
	}
	var events []string
	cmdsOf := map[string][]string{}
	for _, sp := range specs {
		if _, seen := cmdsOf[sp.event]; !seen {
			events = append(events, sp.event)
		}
		cmdsOf[sp.event] = append(cmdsOf[sp.event], sp.cmd)
	}
	changed := false
	for _, event := range events {
		v := hooks[event]
		if v == nil {
			continue
		}
		entries, isList := v.([]any)
		if !isList {
			return false, fmt.Errorf("%s: hooks.%s is not an array (fix or remove it, then rerun)", path, event)
		}
		kept := make([]any, 0, len(entries))
		eventChanged := false
		for _, entry := range entries {
			e, dropped := withoutHookCommands(entry, cmdsOf[event])
			if dropped {
				eventChanged = true
				if in.DryRun {
					in.say("  would remove %s hook from %s", event, path)
				} else {
					in.say("  removed %s hook from %s", event, path)
				}
			}
			if e != nil {
				kept = append(kept, e)
			}
		}
		if !eventChanged {
			continue
		}
		changed = true
		if len(kept) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = kept
		}
	}
	if !changed {
		return false, nil
	}
	if len(hooks) == 0 {
		delete(doc, "hooks")
	}
	if len(doc) == 0 {
		return true, in.remove(path)
	}
	out, err := encodeHooksDoc(doc)
	if err != nil {
		return false, err
	}
	return false, in.write(path, out)
}

// withoutHookCommands returns entry without the inner hooks that run any of
// cmds, and whether it dropped one. It returns nil when that leaves the entry
// with no hooks; an entry that is not an object, or that had none to drop, is
// returned as it was.
func withoutHookCommands(entry any, cmds []string) (any, bool) {
	m, ok := entry.(map[string]any)
	if !ok {
		return entry, false
	}
	inner, ok := m["hooks"].([]any)
	if !ok {
		return entry, false
	}
	kept := make([]any, 0, len(inner))
	for _, h := range inner {
		drop := false
		for _, c := range cmds {
			if hasHookCommand(map[string]any{"hooks": []any{h}}, c) {
				drop = true
				break
			}
		}
		if !drop {
			kept = append(kept, h)
		}
	}
	if len(kept) == len(inner) {
		return entry, false
	}
	if len(kept) == 0 {
		return nil, true
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	out["hooks"] = kept
	return out, true
}

// stdinIsTerminal reports whether r is a character device (a terminal echoes
// the Enter that answers the prompt; a pipe or a file does not).
func stdinIsTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
