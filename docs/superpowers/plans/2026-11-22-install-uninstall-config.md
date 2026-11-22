# install, uninstall and config Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace `agentmesh init` with `agentmesh install` (machine), `agentmesh config` (repository), and their inverses `agentmesh uninstall [-purge]` and `agentmesh config -remove`.

**Architecture:** All code stays in `internal/cli`. Today's `init.go` (repository step) becomes `config.go`, `install.go` keeps the machine step, and the removers go in a new `uninstall.go` (machine) and in `config.go` (repository), each next to the writer it reverses. The `initer` helper struct becomes `installer` and gains removal helpers that share its dry-run and messaging.

**Tech Stack:** Go standard library; existing `internal/profile`, `internal/repoconfig`, `internal/atomicfile`, `internal/credential`.

**Spec:** `docs/superpowers/specs/2026-11-22-uninstall-design.md`

## Global Constraints

- `agentmesh init` no longer exists: an unknown command (exit 2, the generic message). No alias, no targeted hint (pre-release rule: no compatibility paths).
- Exit codes for all four forms: 0 done (including nothing to do), 1 a step failed (message names the file), 2 usage.
- Every form is idempotent and takes `-dry-run` (prints, writes nothing).
- `uninstall` never deletes the binary and never touches a repository; `config -remove` never touches the harnesses.
- Without `-purge`, nothing under the config or data directory is deleted by `uninstall`; `config -remove` deletes only `.local/agentmesh.json` and edits `config.json`.
- Nothing agentmesh did not write is changed: other hooks, other MCP servers, agentbus v1 files (`agentbus.md`, `using-agentbus`, `~/.grok/hooks/agentbus.json`).
- The MCP prompt keeps the name `init`; `agentmesh-mcponly config` keeps its name. Historical plans, specs and ADRs are not edited.
- American English; flags are single-dash Go `flag` style like the other commands.
- Done gate: `make verify` on the final commit; `make pre-push-checks` records; release harness edits also pass `make release-lint` and `make release-check`.

## Review Focus

1. `-purge` with `AGENTMESH_CONFIG_DIR` or `AGENTMESH_DATA_DIR` set to the home directory, `/`, or an ancestor of home: refuse (exit 1, naming the setting) before deleting anything. Test in Task 3.
2. A hooks file where an agentmesh hook shares an entry with the user's own command (`{"hooks":[{agentmesh stop-hook},{my-script}]}`): only the agentmesh inner hook goes; the entry and `my-script` stay. Test in Task 3.
3. `config -remove` in a repository whose `.local/agentmesh.json` selects `default`: delete the file, keep the `default` profile (it is the machine's, written by `install`). Test in Task 2.
4. A second `uninstall` run, and a run after a partial one (skill deleted, hooks still present): exit 0, removes what is left, reports the rest as not present. Test in Task 3.
5. A harness CLI's `mcp remove` failing (entry absent, or CLI error): a warning naming the command, not exit 1, and the rest of the harness still cleaned. Test in Task 3.

---

### Task 1: Split `init` into `install` and `config`

Pure rename and split: behavior of each half unchanged, texts updated.

**Files:**
- Rename: `internal/cli/init.go` → `internal/cli/config.go`; `internal/cli/init_test.go` → `internal/cli/config_test.go`
- Modify: `internal/cli/install.go`, `internal/cli/install_test.go`, `internal/cli/homeid_test.go`, `internal/cli/park_test.go`, `internal/cli/cli.go` (dispatch table, `Usage`), `internal/cli/skill.go` (comment), `internal/cli/main_test.go` (comment), `main_test.go` (`TestUsageListsEveryCommand`), `internal/mcpserver/server.go` (`RegisterSteps` text if it names `init`), `internal/mcpserver/server_test.go` and `internal/mcpcli/help_test.go` (banned lists), `internal/mcpserver/run_test.go` (comment)

**Interfaces:**
- Produces:
  - `type InstallOptions struct { Harness string; DryRun bool; Home string; Environ []string; LookPath func(string) (string, error); Run func(name string, args ...string) error; OS string; Executable func() (string, error) }`
  - `func Install(o InstallOptions, out io.Writer) error` — today's `Init` with `Global` true (fills defaults the same way, Windows `requireOnPath`, `global()`).
  - `func RunInstall(ctx context.Context, args []string, environ []string, stdin io.Reader, stdout, stderr io.Writer) int` — flags `-harness`, `-dry-run`.
  - `type ConfigOptions struct { Profile, Identity string; Remove, DryRun bool; Home, Cwd string; Environ []string }` (`Remove` is wired in Task 2; in this task it is refused if set).
  - `func Config(o ConfigOptions, out io.Writer) error` — today's repository step; outside a git repository returns a `*initUsageError` (rename it `usageError`) "not inside a git repository; to configure the harnesses run `agentmesh install`". No Windows PATH check (it guards harness configuration only; plan ruling).
  - `func RunConfig(...) int` — flags `-profile`, `-identity`, `-dry-run` (and `-remove` in Task 2).
  - `type installer struct { out io.Writer; dryRun bool; home string; environ []string; lookPath ...; run ... }` replacing `initer`; its methods (`say`, `write`, `run`, `wants`, `global`, `claude`, `codex`, `grok`, `mcpEntry`, `codexTimeout`, `hooks`, `defaultProfile`, `repo`, `addProfile`, `repoFile`, `gitignore`, `nextStep`, `mcpConfigured`) keep their bodies. Field layout is the implementer's choice; Tasks 2 and 3 add methods to `installer`.
  - Command names in `commands`: `"install": RunInstall`, `"config": RunConfig`, plus `"uninstall"` registered in Task 3; `"init"` removed. `Usage` lists `install|config` in place of `init`; Task 3 adds `uninstall` to `Usage`, the table and `TestUsageListsEveryCommand`.

- [ ] **Step 1: Update the tests first**
  - Every `Init(InitOptions{...})` call becomes `Install(InstallOptions{...})` (calls that passed `Global: true` or used a non-repo `Cwd` for the machine step) or `Config(ConfigOptions{...})` (repository step).
  - `RunInit` calls become `RunInstall` / `RunConfig`.
  - New `TestConfigOutsideRepositoryIsUsage`: `RunConfig` with `Cwd`/working directory outside any git repository → exit 2, stderr contains "agentmesh install".
  - New `TestInitIsGone`: `Main(ctx, []string{"init"}, ...)` → exit 2 and stderr contains `unknown command "init"`.
  - New `TestInstallTextsNameNewCommands`: `InitPrompt`, `codexPrompt`, `grokCommand`, `grokRule` and the output of `Install` contain no `agentmesh init`; `grokRule` and `InitPrompt` contain "agentmesh install"; `InitPrompt` contains "agentmesh config".
  - `main_test.go` `TestUsageListsEveryCommand`: replace `"init"` with `"install"`, `"config"`; adjust the count and its comment.
  - Banned lists in `internal/mcpserver/server_test.go:238` and `internal/mcpcli/help_test.go:68`: replace `"agentmesh init"` with `"agentmesh install"`, `"agentmesh uninstall"`, `"agentmesh config"`.

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/cli/ ./internal/mcpserver/ ./internal/mcpcli/ . 2>&1 | tail -20`
Expected: build failures (`Install`, `Config` undefined).

- [ ] **Step 3: Implement the split** as in Interfaces. Texts: `agentmesh init --global`/`-global` → `agentmesh install`; repository `agentmesh init` → `agentmesh config`; `install`'s closing line "done: restart the harness, then run `agentmesh config` inside each repository"; the repository warning "run `agentmesh install` first"; the Windows PATH errors "run agentmesh install again". The `InitPrompt` step 1 reads "Run `agentmesh config` in a shell."

- [ ] **Step 4: Run the tests**

Run: `go test ./internal/cli/ ./internal/mcpserver/ ./internal/mcpcli/ . && make lint vet fmt-check`
Expected: PASS, no lint findings.

- [ ] **Step 5: Commit** — `refactor(cli): split init into install and config (Eric 2026-11-22)`

### Task 2: `config -remove`

**Files:**
- Modify: `internal/cli/config.go`, `internal/cli/config_test.go`

**Interfaces:**
- Consumes: `ConfigOptions.Remove`, `installer` (Task 1).
- Produces: `func (in *installer) unconfigure(root string) error`.

Behavior: `repoconfig.Find(root)`; no file → say "nothing to remove: <path> not present", return nil. Otherwise remove the selected profile from `config.json` (copy to `config.json.bak` first, as `addProfile` does; skip with a note when the name is `default` or the profile is not defined), then delete `<root>/.local/agentmesh.json`. Say that the `.gitignore` line stays and, when `profile.CredentialDir(cfgDir, name)` exists, that its credentials stay until `agentmesh uninstall -purge`. `-remove` with `-profile` or `-identity` is exit 2. Dry run says "would remove ..." for each.

- [ ] **Step 1: Write the failing tests**
  - `TestConfigRemoveReversesConfig`: run `Config` in a temp git repo (home and config dir in temp dirs), then `Config{Remove: true}`; assert `.local/agentmesh.json` absent, `config.json` has no profile named for the repo, `config.json.bak` holds the pre-removal file, `.gitignore` still has `.local/`.
  - `TestConfigRemoveKeepsDefault`: repo file selects `default` → file deleted, `default` profile still in `config.json`.
  - `TestConfigRemoveTwiceIsNoop`: second run exit 0, output contains "nothing to remove".
  - `TestConfigRemoveDryRun`: nothing changes on disk; output contains "would remove".
  - `TestConfigRemoveRefusesProfileFlags`: `RunConfig -remove -profile x` and `-remove -identity y` → exit 2.
  - `TestConfigRemoveKeepsCredentials`: a server-mode profile with a credential directory → directory still present, output mentions `agentmesh uninstall -purge`.

- [ ] **Step 2: Run them to see them fail** — `go test ./internal/cli/ -run TestConfigRemove` → FAIL.
- [ ] **Step 3: Implement** `unconfigure` and the `-remove` flag.
- [ ] **Step 4: Run** `go test ./internal/cli/ && make lint` → PASS.
- [ ] **Step 5: Commit** — `feat(cli): config -remove undoes config`

### Task 3: `uninstall [-purge]`

**Files:**
- Create: `internal/cli/uninstall.go`, `internal/cli/uninstall_test.go`
- Modify: `internal/cli/cli.go` (register `"uninstall": RunUninstall`, `Usage`), `main_test.go` (`TestUsageListsEveryCommand`: add `"uninstall"`, count and comment)

**Interfaces:**
- Consumes: `InstallOptions`, `installer`, `hookSpec`, `hasHookCommand`, `decodeObject`, `skillPath`, the four hook command constants (Task 1).
- Produces:
  - `type UninstallOptions struct { InstallOptions; Purge bool }`
  - `func Uninstall(o UninstallOptions, out io.Writer) error`
  - `func RunUninstall(...) int` — flags `-purge`, `-harness`, `-dry-run`.
  - `func (in *installer) unhooks(path string, deleteIfEmpty bool, cmds ...string) error`
  - `func (in *installer) mcpUnentry(cli string, remove []string, snippet string)` (warns, never fails)
  - `func (in *installer) remove(path string) error` (file or directory; absent → "  not present <path>")
  - `func purgeTarget(dir, home string) error` (refusal check, Review Focus 1)

Per harness (`wants` as in install), in order: MCP entry via the same remove argv `install` uses (`claude mcp remove -s user agentmesh`, `codex mcp remove agentmesh`, `grok mcp remove --scope user agentmesh`); a failing remove is a warning "  <cli> <args>: <err> (no entry, or remove it by hand: <snippet>)"; CLI not on PATH → print the snippet to remove. Then `unhooks` on `~/.claude/settings.json` (stop, subagent, unpark, session-start), `~/.codex/hooks.json` (session-start, stop, unpark), `~/.grok/hooks/agentmesh.json` (stop, unpark; `deleteIfEmpty` true). Then remove the skill directory (`filepath.Dir` of `skillPath` under `~/.claude`, `~/.agents`, `~/.grok`), `~/.codex/prompts/agentmesh.md`, `~/.grok/commands/agentmesh.md`, `~/.grok/rules/agentmesh.md`. No harness found → same message as `install`, still runs `-purge`.

`unhooks`: decode as `hooks` does (same refusals for non-object `hooks` and non-array events); in each event's entries drop inner hooks for which `hasHookCommand(map{"hooks":[h]}, cmd)` holds for any cmd; drop entries left with an empty `hooks` list, events left empty, `hooks` left empty; if nothing changed, write nothing; if `deleteIfEmpty` and the document is now `{}`, delete the file; else encode exactly as `hooks` does (shared helper) and `in.write` it (the `.bak`). Missing file → nothing.

`-purge` (after the harnesses): resolve `profile.ConfigDir(environ)` and `profile.DataDir(environ)`; `purgeTarget` refuses (before either is deleted) a path that, cleaned and symlink-resolved where it exists, equals the home directory, is a filesystem root, or is an ancestor of the home directory; then `remove` each and say "server identities stay registered; an administrator removes them". Last line in every run: "delete the binary: <o.Executable()>", on Windows also "and remove <dir> from your user PATH", then "restart the harness".

- [ ] **Step 1: Write the failing tests** (temp home, fake `LookPath`/`Run` recording argv as in `install_test.go`)
  - `TestUninstallReversesInstall`: per harness, `Install` then `Uninstall`; recorded runs include the remove argv; seeded user content survives byte-for-byte as JSON values (a `settings.json` with an unrelated key and a user hook, a `~/.grok/hooks/agentbus.json`, `~/.grok/rules/agentbus.md`); every agentmesh file and directory listed above is absent; `~/.grok/hooks/agentmesh.json` is deleted.
  - `TestUninstallKeepsSharedEntry` (Review Focus 2).
  - `TestUninstallTwiceAndAfterPartial` (Review Focus 4): second run exit 0 with "not present"; a run after deleting only the skill by hand still removes the hooks.
  - `TestUninstallMCPRemoveFails` (Review Focus 5): fake `Run` returns an error for `mcp remove` → `Uninstall` returns nil, output has the warning, files still removed.
  - `TestUninstallRefusesMalformedHooks`: `settings.json` with `"hooks": []` → error naming the file, exit 1 via `RunUninstall`.
  - `TestUninstallPurge`: config and data dirs (via `AGENTMESH_CONFIG_DIR`/`AGENTMESH_DATA_DIR` in temp) removed; without `-purge` they remain.
  - `TestUninstallPurgeRefusesHome` (Review Focus 1): config dir = home, = `/`, = parent of home → error, nothing deleted (data dir still present).
  - `TestUninstallDryRun`: nothing changes; recorded runs empty; output has "would".
  - `TestUninstallPrintsBinary`: output contains the fake executable's path; with `OS: "windows"` also "user PATH".
  - `TestRunUninstallFlags`: `-harness vim` → 2; extra argument → 2.

- [ ] **Step 2: Run them to see them fail** — `go test ./internal/cli/ -run Uninstall` → FAIL (undefined).
- [ ] **Step 3: Implement** as above.
- [ ] **Step 4: Run** `go test ./internal/cli/ . && make lint` → PASS.
- [ ] **Step 5: Commit** — `feat(cli): uninstall [-purge] reverses install`

### Task 4: Documentation, installers and release texts

**Files:**
- Modify: `README.md`, `docs/install.md`, `install.sh` (lines 15, 189), `install.ps1` (lines 20, 315), `release/agentmesh.rb.tmpl` (33-34), `release/windows-zip-README.txt` (28-29), `release/notes-v2.0.0.md` (34), `release/test-install.sh` (465: expected text), `release/test-install.ps1` (770: `-WantNotOut 'agentmesh install'`), `release/test-render.sh` (41), `CLAUDE.md` (the `init` command bullet and the "MCP-only text never names ... `init`" line)

Texts: "next: agentmesh install (once per machine), then agentmesh config inside each repository". `docs/install.md` gains an "Uninstall" section: `agentmesh uninstall` (what it removes), `-purge` (config and data directories, credentials and database, server identities stay), `agentmesh config -remove` per repository, deleting the binary (and on Windows the PATH entry), with `-dry-run` first. The CLAUDE.md client-commands bullet for `init` becomes bullets for `install [-harness claude|codex|grok] [-dry-run]`, `uninstall [-purge] [-harness H] [-dry-run]`, `config [-dry-run] [-profile P] [-identity I] | -remove`.

- [ ] **Step 1:** `rg -n -e 'agentmesh init' -e 'init -global' -e 'init --global' --glob '!docs/superpowers/**' --glob '!docs/adr/**' --glob '!graphify-out/**' .` lists every live mention; edit each.
- [ ] **Step 2:** Re-run the `rg`; expected: no output.
- [ ] **Step 3:** `make release-lint && make release-check` → PASS (the install harness and render tests carry the new texts).
- [ ] **Step 4: Commit** — `docs: install, uninstall and config replace init`

### Final: done gate

- [ ] `make verify` passes on the final commit; `make pre-push-checks` records it. Report both outputs.
