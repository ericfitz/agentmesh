# ADR 0021: Atomic file replacement

Status: Accepted (Eric, 2026-11-20, issue #56, option A; two rulings ratified 2026-11-21; the five plan rulings ratified 2026-11-21; the reader-side retry decided 2026-11-21, issue #58; the four reader-side plan rulings ratified 2026-11-30).

Plan: `docs/superpowers/plans/2026-11-21-ci-followups.md` (Task 5); the reader side: `docs/superpowers/plans/2026-11-21-decision-followups.md` (Task 2).

## Context

On Windows a rename over a file that another handle holds open fails, because Go opens files without `FILE_SHARE_DELETE`. `internal/sessionstate` met this in its hooks and retried the rename (dace31e); `internal/trust` retried any rename error from its first commit (ff12f46). Four other packages that replace files had no retry: `internal/profile` (`Config.Save`), `internal/repoconfig` (`Write`), `internal/auth/keys` (`WriteFile`, which also serves the credential files and both bearer caches of `internal/credential`) and `internal/pki/rootca` (`writeFileAtomic`). Each carried its own copy of the temp-file code. A shared helper was barred by the leaf rules: `internal/auth/...`, `internal/keyprovider`, `internal/pki/rootca` and `internal/trust` may import only the packages their rule lists (`scripts/m5-exit-checks.sh`, `scripts/m7-exit-checks.sh`).

## Decision (Eric, 2026-11-20, human-made)

From his comment on issue #56: option A. New standard-library-only leaf `internal/atomicfile` (write, sync, rename with a bounded retry on Windows), allowlisted in the m5 and m7 leaf rules; the four sites plus sessionstate and trust move onto it.

## Decisions (Eric, 2026-11-21, human-made)

- One temp-name scheme for all six sites: `<name>.tmp-<16 lowercase hex>`, the one `keys.WriteFile` had. `internal/credential/store.go` skips leftovers by the pattern `\.tmp-[0-9a-f]{16}$`, so the name is part of the contract; `sessionstate.List` (suffix `.json`) and the trust store's `leaf-*.crl` glob do not match it either.
- The retry narrows to Windows and to errors 5 (`ERROR_ACCESS_DENIED`) and 32 (`ERROR_SHARING_VIOLATION`). Before, `internal/trust` retried any rename error on every platform and `internal/sessionstate` any rename error on Windows.
- `internal/atomicfile/**` joins the windows-test path set (ADR 0020).
- The reader-side retry of issue #56 is out of scope; it has its own issue (#58).
- Issue #58: `internal/atomicfile` gains `Read(path)` with the same bound (Windows only, errors 5 and 32, 5 retries in 150 ms), and every reader of a file that `atomicfile.Write` replaces moves onto it. Built 2026-11-21 (51537f5).

## Plan rulings (ratified by Eric 2026-11-21)

- The retry bound stays 5 retries and 150 ms (waits of 10, 20, 30, 40 and 50 ms): `internal/sessionstate` chose it to fit the hooks' 500 ms budget.
- `profile`, `repoconfig`, `auth/keys` and `pki/rootca` gain the retry. Through `keys.WriteFile` so do the credential files and both bearer caches of `internal/credential`.
- Modes are unchanged: 0644 for `.local/agentmesh.json`, 0600 for the five others.
- `keys.WriteFile` errors become `keys: write: <cause>` (the cause, a path error, names the path once; #60 item 4); they named the step before, and no test or caller reads the step.
- `keyprovider.CreateKeyFile` and `rootca.createKeyFile` are not moved: they create exclusively with `os.Link` and never replace.

## Plan rulings of the reader side (ratified by Eric 2026-11-30)

1. `internal/atomicfile` also exports `Open(path) (*os.File, error)` with the same retry. `credential.openRegular` checks the type, the mode and the size of the file on the handle it opened, before it reads; `Read` would read a file it has not checked. `Read` is `Open` plus `io.ReadAll`.
2. What moves is every content read (`os.ReadFile`, `os.Open`) of a file `atomicfile.Write` replaces: eleven sites. `profile.Load` and `cli.addProfile` (`config.json`), `repoconfig.load` (`.local/agentmesh.json`), `credential.openRegular` (credential key files, the pending key, a `-credential` file), `Cache.Load` (bearer cache), `HumanCache.Load` (human session cache), `rootca.loadState` (`state.json`), `rootca.Root` (`root.pem`), `rootca.currentCRL` (`root.crl`), `sessionstate.Read` (`<session>.json`) and `trust.Store.readFile` (the pin, the intermediates, the CRLs, `revoked.json`, the state file). Not moved: `root.key` (created with `os.Link`), the lock files, `os.Stat`, `os.Lstat` and `os.ReadDir`, and files the operator places or names.
3. `internal/cli/init.go` (`addProfile`) moves although `internal/cli` is not one of the packages Eric listed: it reads `config.json`.
4. `TestReadersGoThroughAtomicfile` holds the direct reads that stay, each with its reason. It has no mutation block in `scripts/check-gates-selftest.sh`: the block would select `gates-selftest` (about an hour) for a unit test this task showed failing on the nine files.

## Addendum: bounded client log files (issue #71, 2026-11-30)

Superseded by ADR 0022 (diagnostic logging).

Decisions (Eric, 2026-11-30, human-made):

- The client's three diagnostic logs (`hook.log`, `trust.log`, `provenance.log`) are bounded by a rotator of our own, `internal/logfile` (standard library and `internal/filelock` only), not by a new module.
- Size and file count are configurable (`AGENTMESH_LOG_MAX_BYTES`, `AGENTMESH_LOG_FILES`), default 1 MiB by 2 files.
- The trust store's `leaves.pem` cache is pruned (it was unbounded; ADR 0019 plan ruling 26).

Plan rulings (implementation choices, NOT Eric's decisions; Eric may overrule):

- At most 10 files, a larger setting is lowered to 10, so a rotation stays inside a hook's 500 ms budget.
- On Windows a rename of a file another process holds open fails; a rotation retries for at most 100 ms in all, then is skipped and the writer keeps appending (the file can pass its cap).
- A rotation moves the active file aside (`<name>.rotating`) before it shifts the older files, so a refused rename loses no history; a rotation that cannot finish leaves `<name>.rotating` and the next one completes it.
- A cached leaf certificate is dropped once expired for more than an hour, the grace the server uses.
- An unset, malformed or non-positive `AGENTMESH_LOG_MAX_BYTES` or `AGENTMESH_LOG_FILES` silently uses the default: a hook must exit 0 and has no place to report (`docs/install.md` says so).
- `mcp-<pid>.log` is not rotated (one file per process, deleted on a clean exit); a crashed server leaves it behind.

## Consequences

- `internal/atomicfile.Write(path, data, perm)` is the one place that renames over a file. It imports the standard library only (`TestImportsStandardLibraryOnly`), and its error is the failing call's own, so each caller adds its prefix.
- Allowlist entries: `internal/atomicfile` joins the allowlist of `./internal/auth/...` in the m5 script, and the rules `keyprovider-leaf` (both lines; the allowlist is transitive through `internal/auth/keys`), `pki-leaf` (`internal/pki/rootca` only) and `trust-leaf` in the m7 script. `internal/pki` stays standard-library only.
- `scripts/check-gates-selftest.sh` gains two probes: block 16 (`m5-deps-rule-fires`) puts an `internal/oidctest` import into `internal/atomicfile` and expects the m5 rule to name `internal/auth/keys`; block 41 (`trust-gates-fire`) does the same through the new helper `m7_probe_rules` and requires the m7 rules to be exactly `keyprovider-leaf`, `pki-leaf` and `trust-leaf`.
- Not moved: the two `os.Link` creators above and the plain `os.WriteFile` calls in `internal/cli/install.go`, `internal/cli/init.go` and `internal/server/cmd/ca.go`.
- A rename that Windows refuses for longer than 150 ms fails the write, leaves the old file whole and leaves no temp file; `TestWriteFailsWhileReaderHoldsFile` (Windows) and `TestWriteGivesUpAfterFiveRetries` (every platform) cover it.
- A process killed between the temp write and the rename leaves `<path>.tmp-<16 hex>` behind (mode 0600 if the crash came before the chmod, else the `perm` the caller passed; in `<data dir>/sessions` it holds a resume token at 0600). Nothing sweeps it, no reader lists it (`internal/credential` skips the pattern, and the `.json` and `leaf-*.crl` readers do not match it), and it is the same situation as before the helper, when the old names were `.state-*.tmp` and the like.
- `Read` and `Open` return the failing call's own error after the last attempt. On Windows a read the system truly denies (error 5) now fails 150 ms later with the same error. A missing file is not retried. The Windows tests hold the file with share mode 0 (`TestReadWhileFileHeldBriefly`, `TestReadFailsWhileFileHeldExclusively`) and so prove error 32 and the bound; error 5 is covered by `TestRetryableErrnos` only.
