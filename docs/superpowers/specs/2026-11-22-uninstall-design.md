# `agentmesh install`, `uninstall` and `config` design

Date: 2026-11-22. Status: proposed.

## Intent

`agentmesh init` does two unrelated jobs: `init -global` configures the harnesses once per machine, and `init` configures one repository. Nothing undoes either: removing agentmesh from a machine today means editing the harness files by hand (done manually on Eric's machine on 2026-11-22). This change splits the two jobs into explicitly named verbs and gives each an inverse.

Goals: one command that leaves no agentmesh entry in any harness; an explicit opt-in for deleting state that cannot be recreated; command names that say what they do; each verb undoes only what its counterpart did.

Non-goals: deregistering identities on a server (a purged credential's identity stays on the server; an administrator removes it); finding every repository on the machine; restoring `.bak` files; an uninstall for `agentmesh-mcponly` (it writes only `config.json` and credentials, which `uninstall -purge` covers, or the user deletes); aliases or a targeted message for the old `init` (pre-release rule: no compatibility paths; `agentmesh init` becomes an unknown command, exit 2).

Anti-goals: deleting credentials or the database without `-purge`; touching anything agentmesh did not write (other hooks, other MCP servers, agentbus v1 files).

## Decisions (Eric, 2026-11-22)

1. `init -global` becomes `agentmesh install`; its inverse is `agentmesh uninstall`. By default `uninstall` removes everything `install` wrote to the harnesses; `-purge` also deletes the config directory and the data directory. The binary is never deleted; `uninstall` prints its path for the user to delete (a running `.exe` cannot delete itself on Windows).
2. The per-repository `init` is renamed `agentmesh config` ("init" is too generic); its inverse is `agentmesh config -remove`. `uninstall` never touches a repository.
3. `-purge` refuses a config or data directory that holds a top-level entry agentmesh does not write, naming the entries, and deletes nothing when either directory is refused (a directory that is empty or missing is fine).
4. `config -remove` removes the selected profile from `config.json` only when its name is the repository's default profile name (the repository directory's base name, what `config` uses without `-profile`); otherwise it deletes `.local/agentmesh.json`, leaves the profile and says it was kept and why.

Later the same day (Eric, 2026-11-22, adopting what the agentbus split chose):

5. `uninstall -purge` refuses, deleting nothing, while any agentmesh session is live or when liveness cannot be verified, and otherwise lists what it will delete and asks for a typed `yes`.
6. The MCP prompt `init` is renamed `config` (superseding the call below that kept `init`).

## Approaches

For the removal:

- A. Mirror each writer, removing what it adds (chosen). Each `install`/`config` writer gets a remover next to it, so the two stay in step and the tests can pair them.
- B. Restore the `.bak` files the writers leave. Rejected: a `.bak` holds the file as it was before the last change, so restoring it discards every edit the user or another tool made since.
- C. Record a manifest of what was written and replay it backwards. Rejected: a new state file and format to keep in step.

For the command shape (Eric chose the split): keeping `init -global`/`init` with `uninstall -global`/`uninstall` mirroring them was the alternative; it ties `uninstall`'s meaning to where it runs and keeps the generic name.

## Behavior

Every command is idempotent: a second run finds nothing to do and says so; a run after a failed one finishes the remainder. `-dry-run` prints what would change and changes nothing. Exit codes: 0 done (including nothing to do), 1 a step failed (the message names the file), 2 usage.

### `agentmesh install [-harness claude|codex|grok] [-dry-run]`

Exactly what `init -global` does today (MCP entries through the harness CLIs, hooks, skill, Codex prompt and `tool_timeout_sec`, Grok command and rule, the default `config.json`, the Windows PATH check), with its texts saying `install` and `config` instead of `init -global` and `init`.

### `agentmesh uninstall [-purge] [-harness claude|codex|grok] [-dry-run]`

Per harness (detected the way `install` detects it: its home directory exists, or forced by `-harness`):

- MCP entry: the harness CLI's remove command (`claude mcp remove -s user agentmesh`, `codex mcp remove agentmesh`, `grok mcp remove --scope user agentmesh`); Codex's `tool_timeout_sec` goes with the table. Without the CLI on PATH it prints the entry to remove by hand, as `install` prints the entry to add.
- Hooks: from `~/.claude/settings.json`, `~/.codex/hooks.json` and `~/.grok/hooks/agentmesh.json`, remove each inner hook whose command is one of the agentmesh hook commands install adds under that event (the `hasHookCommand` match; only those events are examined, so an unrelated event of any shape is left alone); drop an entry left with no hooks, an event left with no entries, and `hooks` if empty. Everything else in the file is kept. The file is written once, with a `.bak`, or deleted when nothing else is left in it (all three files since issue #63; at first only `~/.grok/hooks/agentmesh.json`). A file of a shape `install` would refuse is refused the same way.
- Files: delete the `using-agentmesh` skill directory (`~/.claude/skills`, `~/.agents/skills`, `~/.grok/skills`), `~/.codex/prompts/agentmesh.md`, `~/.grok/commands/agentmesh.md` and `~/.grok/rules/agentmesh.md`, whatever their content (they are agentmesh's files), and the `.bak` copies `install` left of the last four (and of the Grok hooks file once it is gone).

`-purge` then deletes the config directory and the data directory, resolved by `profile.ConfigDir` and `profile.DataDir` (`AGENTMESH_CONFIG_DIR`/`AGENTMESH_DATA_DIR`, XDG, defaults), and warns that server identities stay registered. Before anything is deleted it checks both directories and refuses (exit 1, nothing deleted) a directory that is a filesystem root or the same directory (`os.SameFile`) as a home directory (`HOME` or `USERPROFILE`) or any ancestor of one, or that holds a top-level entry agentmesh does not write (Decision 3; the allowed names are in `internal/cli/uninstall.go`, each with its writer). A symlinked directory is emptied through its target and the link then removed. It prints a request to quit harness sessions first (a running `agentmesh mcp` or hook can recreate the data directory; on Windows open files block the deletion).

Last, it prints the binary's path to delete (on Windows, also the directory to take off the user PATH, when the binary is in `install.ps1`'s directory) and "restart the harness".

### `agentmesh config [-dry-run] [-profile P] [-identity I]` and `config -remove [-dry-run]`

`config` is today's `init` in a repository, renamed, with its texts updated; outside a git repository it is exit 2 (today `init` without `-global` outside a repository: unchanged behavior, new name). `-remove` deletes `<root>/.local/agentmesh.json` and removes the profile it selects from `config.json` (with a `.bak`) when that profile is named like the repository (Decision 4; any other profile is kept and the output says so); `-remove` takes no `-profile` or `-identity` (exit 2). The `.gitignore` line stays (harmless, and the file may be shared). The profile's credential and token files stay; `uninstall -purge` removes them.

## Calls made in the design (not Eric's)

- (Superseded by Decision 6.) The MCP prompt stayed named `init`.
- For Decision 6: one prompt name in both editions (`mcpserver.PromptName`); the full edition's prompt text becomes the config prompt (run `agentmesh config`, register, arm the wait; it was the register steps alone, although the code comment already called the config text the prompt's), the MCP-only edition keeps its register steps; the Codex prompt and Grok command route `config` instead of `init`.
- For Decision 5: a session is live when its state file's MCP server or harness process is alive (the inverse of the start-up sweep; a reused pid with another start time is not), a state file, the sessions directory or a process-table lookup that fails (anything but `procs.ErrGone`) means liveness cannot be verified, the check repeats after the `yes`, and on a platform whose process table cannot be read every pid counts as alive, so the purge refuses. The check and the question come after the harness steps, as in agentbus, so a harness restarted afterwards no longer starts agentmesh. Only an exact `yes` line proceeds (end of input cancels); empty or missing directories are deleted without a question; `-dry-run` checks nothing and asks nothing.
- `agentmesh-mcponly config` (which prints an MCP snippet) keeps its name; it is a different binary and the meaning is close (configuration).
- Without a harness CLI, `uninstall` prints instructions rather than editing the harness file itself, as `install` does.

## Follow-up calls (issue #63, not Eric's)

- A hooks file of any harness left as an empty object is deleted rather than rewritten as `{}` (install creates it when it is missing; deleting writes no `.bak`); the `.bak` of a shared file (`settings.json`, `hooks.json`) stays, since it may hold the user's earlier text.
- After removing its files, `uninstall` deletes the directories it writes into (`~/.codex/prompts`, `~/.agents/skills`, `~/.grok/hooks|commands|rules|skills`, `~/.claude/skills`) when they are empty; a dry run lists only those already empty.
- A hook command holding a shell operator (any of `; & | < > $ ( )`, a backtick or a newline) is the user's, not agentmesh's, for both `install` and `uninstall`.
- `-purge` allows `.DS_Store` in both directories and, in the data directory, the database (and its `-wal`, `-shm`, `-journal` files) of any profile whose `sqlite` setting puts it there and is not a directory (a relative setting resolves against the working directory, as at run time); a `config.json` that does not load allows nothing extra.
- Removing an empty directory is tidying: a path that is not a directory, or that fills meanwhile, is reported and skipped, never a failure; a path under a file counts as absent.

## Left to the builder

File layout (a remover per writer, in or next to `install.go`/`init.go`, renamed as fits), help and usage text, every live reference (`README.md`, `docs/install.md`, `install.sh`, `install.ps1`, `release/agentmesh.rb.tmpl`, `release/windows-zip-README.txt`, `release/notes-v2.0.0.md`, the release test harnesses, CLAUDE.md, the `agentmesh` text embedded in the skill, prompts and rules); historical plans, specs and ADRs keep the old name. Tests: `install` then `uninstall` against a temporary home with fake harness CLIs, checking the files return to their pre-`install` content apart from JSON formatting; `config` then `config -remove`; idempotency (second run), a failed run's leftovers, refusal of malformed hook files and of `-remove` with `-profile`.
