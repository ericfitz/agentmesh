# Deferred minors: issues #48, #49, #50, #52, #53, #54, #60, #64

The issues are the requirements: read each with `gh issue view N` (item numbers below refer to the numbered items in each issue body). Eric asked for these to be done autonomously; the rulings below are the controller's, not Eric's.

Controller rulings (ratified by Eric 2026-11-30, with the implementer rulings recorded in the closing report: the RedactURL/KeyName "@" rule and the rootca read hook):

- #48 item 4 (package order differs from go list): accept; add a one-line comment where packages are sorted. Cost if wrong: two violation lines print in another order.
- #49 item 3 (ConvertFrom-Json per line): change only if a single-pass rewrite is small and keeps the output identical; otherwise leave it and say so. #49 "unproven until the first real run": `make windows-test` has since passed (2026-11-20, 77e9947); the controller's final `make pre-push-checks` runs it again.
- #50 item 6: the controller's final `make pre-push-checks` runs the real container run.
- #53: extend the open check to columns (one catalog query per engine: `pragma_table_info` on SQLite, `information_schema.columns` on Postgres), refusing with `ErrUpgradeNeeded` naming the table and missing columns. Cost if wrong: one query at open.
- #54 item 7 (stale wake number within Decision 51 (g)) and item 9 (recompute cost): accept, no change. Item 13: document in `docs/ops/signing-keys.md` (the hidden `.root.key-*` leftover and how to remove it).
- #60 item 1: watch only, no change. Item 8 is Eric's path set and item 9 a ruling to leave: no change; these stay open in a new issue. Item 7: measure the three selftests and correct the number in ADR 0020.

## Global Constraints

- Work lands on `main`; commit subjects `fix(<area>): ... (#N)` or `test(...)`, `docs(...)`; end with the attribution lines the controller gives. Never push, never `--no-verify`.
- Done gate: `make verify` passes on the task's final commit; quote its last lines. A run that skips the Postgres suites is not a pass. For a script or tool, also run that tool's own selftest (`make pre-push-selftest`, `make verify-linux-selftest`, `make windows-test-selftest`, `make release-check`, `make release-lint`, `make cats-selftest` as relevant) and quote it.
- Every bug fix needs a regression test (or, for shell scripts, a selftest case) that fails without the fix and passes with it; report both. After a fix, search for other instances of the pattern and fix or list them. Reject unrecognized inputs with a test.
- Shell: `set -euo pipefail`, absolute or repo-relative paths as the script already does, shellcheck clean (SC1091 expected for sourced files). Stateful scripts (locks): state what happens on a second run, overlapping runs and a failed run's leftovers, and test what can be tested.
- Gate anchors: `scripts/check-gates-selftest.sh` mutates literal lines of scripts and Go files. Before changing a line, `rg -nF '<line>' scripts/check-gates-selftest.sh`; keep anchors byte-identical or update the block in the same commit and say so. Do not run `make check-gates-selftest` (about 25 minutes; the controller's pre-push run covers it) unless you changed a block.
- Exit counts and literal tables: do not add subtests to counted tests (`TestBothModes`, `TestReplicas*`, `TestAuthEndToEnd`, `TestMCPOnly`, `TestHelpExamples`, the e2e sequence); update `TestAccessRuleSites`, `TestToolCoverage` and similar tables in the same commit when a counted site moves.
- golangci-lint holds one lock per machine. American English. No compatibility shims or migrations (pre-release).
- Close no issue; the controller does.

## Task 1: m7-exit-checks.sh hardening (#48, #60 item 3)

#48 items 1-4 (item 4 per the ruling). #60 item 3: rewrap the long comments in `scripts/m7-exit-checks.sh` and `scripts/check-gates-selftest.sh` and the `internal/trust/store.go` package comment. Item 1 and 2 need cases in whatever selftest covers the m7 script (find it: `rg -n m7-exit-checks scripts Makefile`); if none exists, add the cases to `scripts/check-gates-selftest.sh` only when a block already exercises the script, else write a small selftest next to it and wire it where the other script selftests are wired, and say so.

## Task 2: local CI scripts (#49, #50, #60 item 6)

#49 items 1, 2, 4, 5, 6 and item 3 per the ruling; #50 items 1-5 (item 5: move the shared lock logic of `scripts/windows-test.sh` and `scripts/verify-linux.sh` into `scripts/lib/devstate.sh`, keeping both scripts' messages and selftests passing; #49 item 1 (PID reuse via start time) and #50 item 4 (EPERM means alive) then land once, in the shared code). #60 item 6: `scripts/pre-push.sh` leaks `<lock>.clearing` on SIGINT/SIGTERM inside the stale-lock guard; trap and clean it, with a selftest case. Run `make windows-test-selftest`, `make verify-linux-selftest` and `make pre-push-selftest`.

## Task 3: release preflight (#52)

#52 items 1-5. Run `make release-check` and `make release-lint`.

## Task 4: Store open detects missing columns (#53)

Per the ruling. Both engines; the Store conformance suite gets a test that drops a column from a fresh version-1 database (or creates a table without one) and expects `ErrUpgradeNeeded` naming the table and column; RED before, GREEN after. Also the #53 minor: make `createTableRE` in `internal/store/sqlstore/migrate.go` robust to quoted or qualified names, or document its limits in a comment next to it if the schema files never use them. Update `docs/ops/upgrade.md` if it describes what open detects.

## Task 5: #54 batch A (items 1-6)

1. `KeyName` (`internal/keyprovider`) and `profile.RedactURL`: a raw `?` or `#` in the password leaks `user:partial`; redact the whole userinfo whenever one is present, with tests for both functions.
2. `internal/core/signingkeys/reload.go`: `reloadAtStart` duplicates `Reload` and `Trust.check` runs twice at start; deduplicate (test that check runs once, if observable cheaply).
3. `docs/ops/signing-keys.md` (around 40 and 312): state what `ca sign`/`ca revoke` do when stdout fails (exit 1, the certificate stays recorded, a rerun prints it); check the claim against `internal/pki/rootca` and `internal/cli/ca.go` first.
4. `internal/server/cmd/admin.go` `parseFlags` discards the `-h` usage write error: return it; the `ca csr` write-error path skips `committedHint` although a key file may exist: print it.
5. `login`, `register` (both binaries) and `check`'s `next:` hint ignore stdout write errors: handle them the way the other commands do (find the established pattern from issue #44's fixes, commits 1801bda and 3fd0106).
6. A not-yet-valid root is not caught by `Trust.check` (start logs root_expired, then fails in issue): catch it with the right reason and a test.

## Task 6: #54 batches B and C (items 8, 10-13)

8. `watchLoop` prints "0 new message(s)" on a trust wake: print nothing (or the established trust line) for a trust-only wake, with a test.
10. `checkOwnerOnlyKey` (`internal/cli/ca.go`) stats then reads: check the open file descriptor, as the server does.
11. `rootca` `Revoke` refuses a nil check only when it reads the key: move the nil test to the top of `Sign` and `Revoke`, with a test (repeat revoke with a current CRL and a nil check is refused).
12. `checkOwnerOnlyKey` duplicates `internal/server/cmd/keyfile.go` `readOwnerOnly`: share one helper in a new `internal/fileacl` package (respect the import rules: `pki/rootca` may import only the standard library, `internal/pki` and `internal/atomicfile`, so if `rootca` would need it, keep the helper's consumers to `internal/cli` and `internal/server/cmd`; check `scripts/m7-exit-checks.sh` and `scripts/m6-exit-checks.sh` rules for both consumers). Windows behavior must stay identical (the Windows variants live in `_windows.go` files; keep both platforms building: `make vet-cross`).
13. Per the ruling: document.

## Task 7: #60 Go items and #64

#60 item 2: `internal/sessionstate/state_test.go` (around 314-316) comment names the deleted `writeAtomic`; fix. Item 4: `internal/auth/keys/file.go` (around 25-26) error repeats the path; fix the message (and any test that pins it). Item 5: add `internal/atomicfile` tests of two concurrent `Write`s to one path and of a pre-existing leftover temp file. Item 7 per the ruling (measure `make pre-push-selftest verify-linux-selftest windows-test-selftest` and correct ADR 0020 line 76).

#64 item 1: a test that the liveness re-check after the typed `yes` refuses the purge when a session starts between question and answer. Item 2: when stdin is not a terminal, print a newline after "Type yes to continue: " once the answer is read, with a test.
