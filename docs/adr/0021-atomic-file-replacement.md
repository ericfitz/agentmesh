# ADR 0021: Atomic file replacement

Status: Accepted (Eric, 2026-11-20, issue #56, option A; two rulings ratified 2026-11-21; the five plan rulings ratified 2026-11-21; the reader-side retry decided 2026-11-21, issue #58).

Plan: `docs/superpowers/plans/2026-11-21-ci-followups.md` (Task 5).

## Context

On Windows a rename over a file that another handle holds open fails, because Go opens files without `FILE_SHARE_DELETE`. `internal/sessionstate` met this in its hooks and retried the rename (dace31e); `internal/trust` retried any rename error from its first commit (ff12f46). Four other packages that replace files had no retry: `internal/profile` (`Config.Save`), `internal/repoconfig` (`Write`), `internal/auth/keys` (`WriteFile`, which also serves the credential files and both bearer caches of `internal/credential`) and `internal/pki/rootca` (`writeFileAtomic`). Each carried its own copy of the temp-file code. A shared helper was barred by the leaf rules: `internal/auth/...`, `internal/keyprovider`, `internal/pki/rootca` and `internal/trust` may import only the packages their rule lists (`scripts/m5-exit-checks.sh`, `scripts/m7-exit-checks.sh`).

## Decision (Eric, 2026-11-20, human-made)

From his comment on issue #56: option A. New standard-library-only leaf `internal/atomicfile` (write, sync, rename with a bounded retry on Windows), allowlisted in the m5 and m7 leaf rules; the four sites plus sessionstate and trust move onto it.

## Decisions (Eric, 2026-11-21, human-made)

- One temp-name scheme for all six sites: `<name>.tmp-<16 lowercase hex>`, the one `keys.WriteFile` had. `internal/credential/store.go` skips leftovers by the pattern `\.tmp-[0-9a-f]{16}$`, so the name is part of the contract; `sessionstate.List` (suffix `.json`) and the trust store's `leaf-*.crl` glob do not match it either.
- The retry narrows to Windows and to errors 5 (`ERROR_ACCESS_DENIED`) and 32 (`ERROR_SHARING_VIOLATION`). Before, `internal/trust` retried any rename error on every platform and `internal/sessionstate` any rename error on Windows.
- `internal/atomicfile/**` joins the windows-test path set (ADR 0020).
- The reader-side retry of issue #56 is out of scope; it has its own issue (#58).
- Issue #58: `internal/atomicfile` gains `Read(path)` with the same bound (Windows only, errors 5 and 32, 5 retries in 150 ms), and every reader of a file that `atomicfile.Write` replaces moves onto it. Not built yet.

## Plan rulings (ratified by Eric 2026-11-21)

- The retry bound stays 5 retries and 150 ms (waits of 10, 20, 30, 40 and 50 ms): `internal/sessionstate` chose it to fit the hooks' 500 ms budget.
- `profile`, `repoconfig`, `auth/keys` and `pki/rootca` gain the retry. Through `keys.WriteFile` so do the credential files and both bearer caches of `internal/credential`.
- Modes are unchanged: 0644 for `.local/agentmesh.json`, 0600 for the five others.
- `keys.WriteFile` errors become `keys: write <path>: <cause>`; they named the step before, and no test or caller reads the step.
- `keyprovider.CreateKeyFile` and `rootca.createKeyFile` are not moved: they create exclusively with `os.Link` and never replace.

## Consequences

- `internal/atomicfile.Write(path, data, perm)` is the one place that renames over a file. It imports the standard library only (`TestImportsStandardLibraryOnly`), and its error is the failing call's own, so each caller adds its prefix.
- Allowlist entries: `internal/atomicfile` joins the allowlist of `./internal/auth/...` in the m5 script, and the rules `keyprovider-leaf` (both lines; the allowlist is transitive through `internal/auth/keys`), `pki-leaf` (`internal/pki/rootca` only) and `trust-leaf` in the m7 script. `internal/pki` stays standard-library only.
- `scripts/check-gates-selftest.sh` gains two probes: block 16 (`m5-deps-rule-fires`) puts an `internal/oidctest` import into `internal/atomicfile` and expects the m5 rule to name `internal/auth/keys`; block 41 (`trust-gates-fire`) does the same through the new helper `m7_probe_rules` and requires the m7 rules to be exactly `keyprovider-leaf`, `pki-leaf` and `trust-leaf`.
- Not moved: the two `os.Link` creators above and the plain `os.WriteFile` calls in `internal/cli/install.go`, `internal/cli/init.go` and `internal/server/cmd/ca.go`.
- A rename that Windows refuses for longer than 150 ms fails the write, leaves the old file whole and leaves no temp file; `TestWriteFailsWhileReaderHoldsFile` (Windows) and `TestWriteGivesUpAfterFiveRetries` (every platform) cover it.
- A process killed between the temp write and the rename leaves `<path>.tmp-<16 hex>` behind (mode 0600 if the crash came before the chmod, else the `perm` the caller passed; in `<data dir>/sessions` it holds a resume token at 0600). Nothing sweeps it, no reader lists it (`internal/credential` skips the pattern, and the `.json` and `leaf-*.crl` readers do not match it), and it is the same situation as before the helper, when the old names were `.state-*.tmp` and the like.
