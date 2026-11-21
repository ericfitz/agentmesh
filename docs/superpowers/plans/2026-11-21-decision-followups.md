# Decision Follow-ups of 2026-11-21 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build what Eric decided on 2026-11-21 and the ADRs mark "Not built yet": the narrowed verify-linux path rule, a refusal message that names the way past a push with no derivable base, the missing pre-push selftest cases, a reader-side retry in `internal/atomicfile` with every reader moved onto it, four review minors, and a release preflight without its duplicate `vet-tags` step.

**Architecture:** `scripts/pre-push.sh` keeps its structure; one rule narrows and the two no-base refusals share one function. `internal/atomicfile` gains `Read` and `Open`, which share the write side's retry loop through one helper; eleven read sites call them, and a site test with a literal table keeps direct reads out. The minors and the preflight change are local edits with their harness tests.

**Tech Stack:** bash (`set -euo pipefail`), GNU make, Go 1.27 (`go/parser` in one test, `syscall` in the Windows tests), `hdiutil` only for a measurement already taken.

**Spec:** `docs/adr/0020-local-ci.md` and `docs/adr/0021-atomic-file-replacement.md`, sections "Decisions (Eric, 2026-11-21, human-made)", and Eric's comments of 2026-11-21 on GitHub issues #51, #55, #58 and #59 (`gh issue view N --comments`). There is no separate design document. Where this plan decides something those sources leave open, it says "plan ruling" and the task records it in an ADR under a heading that says the ruling is not Eric's.

## Open questions for Eric

None. No gap was found that only Eric can decide. Two findings change what a decision means in practice; both are plan rulings he may overrule, and the report names them:

1. Issue #51 item 1: Eric's comment offers `make pre-push-checks TIP=<sha> BASE=<sha>` "or" `git push --no-verify`. The hook refuses a ref with no derivable base before it looks at any pass record, so the make command alone never opens it. The message therefore gives the two commands as steps of one way through (Task 1, plan ruling 1).
2. Issue #51 item 4: both cases the issue names (`extra-field`, `run-gates-timeout`) have been in `scripts/pre-push-selftest.sh` since ee98d2c, which is older than the decision. Task 1 tightens them and adds four cases for branches nothing tested (plan ruling 3).

## Global Constraints

- Work lands on `main`. No branch, no PR. One commit per task. Do not push: pushing is Eric's or the controller's step after "Completion".
- Done gate of every task: `make verify` ends with `verify: OK` on the task's commit (needs Docker running and `git config core.hooksPath` equal to `.githooks`). Passing a subset is not done. Send the output to a file and print its tail. Tasks name the extra targets they must also run.
- Frozen decisions (Eric, 2026-11-21, human-made). Do not reinterpret or reopen them:
  - Issue #59: the verify-linux rule `scripts/verify-linux*` narrows to `scripts/verify-linux.sh`, as the windows-test rule did in c8d08c0.
  - Issue #58: `internal/atomicfile` gains `Read(path) ([]byte, error)` with the write side's bound (Windows only, errors 5 and 32, 5 retries in 150 ms), reusing the existing retry code, and every reader of a file that `atomicfile.Write` replaces moves onto it.
  - Issue #51 item 1: a new ref with no `origin/main` stays refused (fail-closed); the refusal names `make pre-push-checks TIP=<sha> BASE=<sha>` and `git push --no-verify`.
  - Issue #51 item 4: the selftest gains cases for an extra field in a ref line and for the timeout bound.
  - Issue #55 minors 5 to 8 are fixed in one batch. Minor 9 stays as designed: no work.
  - The release preflight drops its own `vet-tags` step, because `make verify` runs it through `vet-cross` and the preflight runs `verify` first.
- The retry bound, the two error numbers and "Windows only" are not tunable by a task. If a Windows test fails on them, report it; do not loosen the bound or widen `isRetryable`.
- The path rules of `scripts/pre-push.sh` change only as Task 1 states.
- The protocol version stays `1.0.0` (pre-release); Task 3's spec edit is documentation-only and is followed by `make generate`. Never edit `internal/gen` by hand.
- Shell scripts: `#!/usr/bin/env bash`, `set -euo pipefail`, paths built from `ROOT`, `grep -E` (never `rg`), no GNU `timeout` or `sha256sum`. Use only bash constructs the script already uses. Every changed script passes `shellcheck -x`.
- Go: `gofmt`, `golangci-lint run ./...` and `GOOS=windows golangci-lint run ./...` clean. No new module. `internal/atomicfile` imports the standard library only, on every GOOS (`TestImportsStandardLibraryOnly`).
- American English in code, comments and docs. `CLAUDE.md` edits stay brief and project-specific.
- End every commit message with the attribution lines your session's system reminder gives.
- A file under `docs/superpowers/` or `.superpowers/` is not edited by any task, except this plan's checkboxes.
- Every "measured" statement in this plan was taken on 8c10fcc in a throwaway clone with the change applied; if your result differs, stop and report instead of adjusting the expectation.

## Review Focus

1. A user runs the first command of the refusal, then pushes again without `--no-verify`: the hook must refuse again with the same text, because it still has no base. Otherwise a recorded pass would open a hook that cannot tell what it should have checked. Test: Task 1, `new-branch-without-origin-main` (it records the pass first and still expects exit 1).
2. A file that does not exist, read through `atomicfile.Read`: every caller treats absence as a normal state (no `config.json`, no bearer cache, no trust store). The error must still satisfy `errors.Is(err, fs.ErrNotExist)` and arrive with no sleep. Test: Task 2, `TestReadMissingFile`; the callers' own tests run unchanged.
3. A key file on Windows whose access list denies this user's read: error 5 is now retried, so the refusal arrives 150 ms later, and it must be the same error, unwrapped, so `credential.openRegular` still names the fix. Test: Task 2, `TestReadGivesUpAfterFiveRetries` (identity of the error and `fs.ErrPermission`), and the existing `TestLoadFileUnreadableSaysWhatToFix`.
4. `-credential` naming something that is not a regular file, or a huge file: the type, mode and size checks must still run on the opened handle before anything is read. That is why `openRegular` moves to `atomicfile.Open` and not to `Read`. Test: Task 2, `TestLoadFileRefusesDirectory` and `TestLoadRefusesOversizedFile` (both new; no test covered either before) and the existing mode tests of `internal/credential`.
5. `vmrun list` prints the test VM under another spelling of its path while a run starts: the run must refuse, not revert a VM that is running. Test: Task 3, `already-running-other-spelling`.

## File Structure

| File | Task | Change |
| --- | --- | --- |
| `scripts/pre-push.sh` | 1 | Linux rule, `refuse_no_base`, header |
| `scripts/testdata/pre-push/rows.txt` | 1 | two rows |
| `scripts/pre-push-selftest.sh` | 1 | two cases changed, six added |
| `internal/atomicfile/atomicfile.go`, `retry_windows.go` | 2 | `retry`, `Open`, `Read`, seam `open` |
| `internal/atomicfile/read_test.go`, `readers_test.go` | 2 | new tests |
| `internal/atomicfile/atomicfile_windows_test.go` | 2 | three Windows tests extended or added |
| `internal/profile/config.go`, `internal/repoconfig/repoconfig.go`, `internal/credential/{store,source,human}.go`, `internal/pki/rootca/{rootca,state}.go`, `internal/sessionstate/state.go`, `internal/trust/store.go`, `internal/cli/init.go` | 2 | read through `atomicfile` |
| `internal/credential/loadfile_test.go` | 2 | two tests |
| `scripts/windows-test.sh`, `scripts/windows-test-selftest.sh` | 3 | normalized comparison, one case |
| `docs/ops/signing-keys.md` | 3 | file system requirements |
| `api/openapi.yaml`, `internal/gen/gen.go`, `internal/gen/spec/spec.go`, `internal/bus/signingkeys.go` | 3 | stale text removed, regenerated |
| `scripts/testdata/verify-linux/docker`, `scripts/verify-linux.sh` | 3 | strict mode, one comment line |
| `release/release.sh`, `release/test-release.sh`, `docs/release.md` | 4 | preflight without `vet-tags` |
| `docs/adr/0020-local-ci.md` | 1, 3, 4 | each task records what it built |
| `docs/adr/0021-atomic-file-replacement.md`, `docs/adr/README.md` | 2 | the reader side |
| `CLAUDE.md` | 2, 4 | the `internal/atomicfile` bullet; the preflight line and the `vet-tags` mention |

---

### Task 1: The pre-push hook: Linux rule, the no-base refusal, selftest cases (issues #59, #51 items 1 and 4)

**Files:**
- Modify: `scripts/pre-push.sh` (header; the Linux `case` of `select_checks`; a new function; two lines of `main_hook`)
- Modify: `scripts/testdata/pre-push/rows.txt`
- Modify: `scripts/pre-push-selftest.sh`
- Modify: `docs/adr/0020-local-ci.md`

**Interfaces:**
- Consumes: nothing.
- Produces: the verify-linux rule `Dockerfile`, `go.mod`, `go.sum`, `*_linux*.go`, `*_unix*.go`, a `.go` file whose `//go:build` line contains `linux` or `unix`, `scripts/verify-linux.sh`. Task 3 edits `scripts/verify-linux.sh`, which this rule still selects. This task also creates the ADR 0020 section "Plan rulings of the 2026-11-21 decision follow-ups (not Eric's; he may overrule)", which Task 3 extends, and splits the ADR bullet that Task 3 finishes.

**The refusal after this task.** The hook has two refusals for want of a base: a new ref, and a remote sha that is not present locally, each when the tip has no merge-base with `origin/main`. Both keep their first line and gain three (all on stderr, exit 1):

```
pre-push: <rref> is new and there is no merge-base of <tip> with origin/main
pre-push: without a base the hook cannot select or verify the checks, so it refuses; to push anyway, run them against a base you name, then bypass the hook:
  make pre-push-checks TIP=<tip> BASE=<sha>
  git push --no-verify
```

`<tip>` is the full sha of the ref being pushed; `<sha>` is literal text. Nothing else about the hook changes: it still exits at the first such ref and still reads no pass record for it.

**Docs that list the Linux path set.** `rg -n '_linux\*|_unix\*|verify-linux\*' . -g '!docs/superpowers/**'` on 8c10fcc finds the set in two places only: the header of `scripts/pre-push.sh` and ADR 0020. `README.md`, `CLAUDE.md` and `docs/windows-test.md` point to the header and do not repeat it, so they do not change.

**What exists for issue #51 item 4.** `extra-field` (exit 1, `malformed`, no runner call) and `run-gates-timeout` (exit 1, `(exit 142)`, the two cleanup commands, no pass, no lock, under 10 s) landed in ee98d2c, with `run-bad-timeout`, `run-empty-timeout` (ee98d2c) and `run-timeout-zero` (ab06fac). Not tested before this task: a line with too few fields, a bad line after a good one, the bound's value in the message, a rerun from the leftovers of a run the bound killed, and that the bound is `gates-selftest`'s alone.

- [ ] **Step 1: Add two rows to `scripts/testdata/pre-push/rows.txt`**

```
linux-selftest-script | scripts/verify-linux-selftest.sh | none
linux-selftest-testdata | scripts/testdata/verify-linux/docker | none
```

- [ ] **Step 2: Change and add the cases in `scripts/pre-push-selftest.sh`.** All use the file's existing helpers.

Replace the case `extra-field` and add two cases after it:

```bash
setup_hook extra-field
run_hook <<<"refs/heads/feat $TIPW refs/heads/feat $C0 junk"
expect_rc 1
expect_out "malformed ref line"
expect_out "junk"
expect_no_out "no pass recorded"
expect_no_calls
finish

setup_hook missing-field
run_hook <<<"refs/heads/feat $TIPW refs/heads/feat"
expect_rc 1
expect_out "malformed ref line"
expect_no_out "no pass recorded"
expect_no_calls
finish

# A bad line after a good one refuses the whole push: no miss and no command is reported.
setup_hook extra-field-after-valid-line
run_hook <<<"refs/heads/feat $TIPW refs/heads/a $C0
refs/heads/feat $TIPB refs/heads/b $C0 junk"
expect_rc 1
expect_out "malformed ref line"
expect_no_out "no pass recorded"
expect_no_out "make pre-push-checks"
expect_no_calls
finish
```

Replace the case `new-branch-without-origin-main` and add one after it:

```bash
# Fail-closed (issue #51 item 1): a recorded pass does not open the hook when no base can be
# derived, and the refusal names the two commands that get the push through.
setup_hook new-branch-without-origin-main
git -C "$HREPO" update-ref -d refs/remotes/origin/main
make_pass windows-test "$TIPW"
run_hook <<<"refs/heads/feat $TIPW refs/heads/feat $ZERO"
expect_rc 1
expect_out "refs/heads/feat is new and there is no merge-base of $TIPW with origin/main"
expect_line "  make pre-push-checks TIP=$TIPW BASE=<sha>"
expect_line "  git push --no-verify"
expect_no_out "pass recorded"
expect_no_calls
git -C "$HREPO" update-ref refs/remotes/origin/main "$C1"
finish

setup_hook unknown-remote-sha-without-origin-main
git -C "$HREPO" update-ref -d refs/remotes/origin/main
run_hook <<<"refs/heads/feat $TIPW refs/heads/feat 1234567890123456789012345678901234567890"
expect_rc 1
expect_out "is not present locally and there is no merge-base of $TIPW with origin/main"
expect_line "  make pre-push-checks TIP=$TIPW BASE=<sha>"
expect_line "  git push --no-verify"
expect_no_calls
git -C "$HREPO" update-ref refs/remotes/origin/main "$C1"
finish
```

In `run-gates-timeout` add `expect_out "gates-selftest hit its 1 s bound"` after `expect_out "(exit 142)"`. Add two cases directly after `run-gates-timeout` (the first reuses its state directory, so it must follow it):

```bash
# Leftovers of a run its bound killed: the next run of the same tip runs the check again and passes.
setup_hook run-rerun-after-timeout run-gates-timeout
run_run -- "$TIPG" "$TIPB"
expect_rc 0
expect_calls "gates-selftest $TIPG"
expect_pass gates-selftest "$TIPG"
expect_no_lock
finish

# The bound is gates-selftest's alone: a slower windows-test is not cut off.
setup_hook run-timeout-bounds-gates-only
run_run AGENTMESH_PREPUSH_GATES_TIMEOUT=1 PP_SLEEP_windows_test=2 -- "$TIPW"
expect_rc 0
expect_calls "windows-test $TIPW"
expect_pass windows-test "$TIPW"
finish
```

- [ ] **Step 3: Run the selftest and see three cases fail**

Run: `make pre-push-selftest`
Expected (measured): exit 1, `cases: 110 passed: 107 failed: 3`, the failed names `row linux-selftest-script` (`selected 'verify-linux', want 'none'`), `new-branch-without-origin-main` and `unknown-remote-sha-without-origin-main` (each: no line `  make pre-push-checks TIP=<tip> BASE=<sha>` and no line `  git push --no-verify`). The other new cases pass already: they pin behavior that exists.

- [ ] **Step 4: Change `scripts/pre-push.sh`.**
  - In `select_checks`, the Linux pattern list becomes `Dockerfile | go.mod | go.sum | *_linux*.go | *_unix*.go | scripts/verify-linux.sh`.
  - Add `refuse_no_base TIP MESSAGE...` before the gates-lock functions: it prints `MESSAGE` with `err`, then the second line above with `err`, then the two command lines to stderr with `printf '%s\n'`, then `exit 1`. Its comment says the hook stays closed whether or not passes are recorded (issue #51 item 1).
  - In `main_hook`, the two `|| die 1 "... there is no merge-base of $tip with origin/main"` calls become `|| refuse_no_base "$tip" "<the same message>"`. The messages do not change.

- [ ] **Step 5: Update the header of `scripts/pre-push.sh`.**
  - "Path rules", verify-linux: `scripts/verify-linux*` becomes `scripts/verify-linux.sh`, followed by the sentence `scripts/verify-linux-selftest.sh and scripts/testdata/verify-linux/** never run in the container; make verify runs the selftest.`
  - "Base per ref in the hook": after the sentence that ends "uses the merge-base of the tip and origin/main" add: `When there is no such merge-base the hook refuses the push whatever passes are recorded (fail-closed) and prints the way through: make pre-push-checks TIP=<tip> BASE=<sha>, then git push --no-verify.`
  - "Exit codes", hook: `1 a pass is missing, no base can be derived or the input is not understood`.
  - "State": rewrap the two merged lines (lines 59 and 67 on 8c10fcc, 156 and 140 characters: the one that starts "verify-linux refuse a second run" and the last line, "The hook records no pass ...") at the header's width, words unchanged. It is the same defect as issue #55 minor 8's comment line in `scripts/verify-linux.sh`.

- [ ] **Step 6: Run the selftest and lint**

Run: `make pre-push-selftest && shellcheck -x scripts/pre-push.sh scripts/pre-push-selftest.sh`
Expected (measured): `cases: 110 passed: 110 failed: 0`, no shellcheck output.

- [ ] **Step 7: Prove the cases that passed in Step 3 can fail.** Copy `Makefile` and `scripts/` into a scratch directory (never mutate the working tree) and run `bash scripts/pre-push-selftest.sh` there after each mutation of the copy's `scripts/pre-push.sh`:

| Mutation of the copy | Expected (measured) |
| --- | --- |
| delete ` && -z ${extra:-}` from the malformed-line test | `cases: 110 passed: 108 failed: 2`: `extra-field`, `extra-field-after-valid-line` |
| in `run_check`, put `perl -e 'alarm shift; exec @ARGV' "$GATES_TIMEOUT"` in front of the `bash "$runner" "$tip"` of the non-gates branch | `cases: 110 passed: 109 failed: 1`: `run-timeout-bounds-gates-only` |

- [ ] **Step 8: Update `docs/adr/0020-local-ci.md`.**
  - "Decisions (Eric, 2026-11-21, human-made)": end the issue #59 bullet and the issue #51 item 1 bullet with "Built <date of this task's commit>." in place of "Not built yet."
  - Split the bullet "Issue #51 item 4 and issue #55 minors 5 to 8 are fixed in one batch; ..." into two. First: "Issue #51 item 4: the selftest covers an extra field in a ref line and the timeout bound. The two cases the issue names, `extra-field` and `run-gates-timeout`, were already there (ee98d2c, before this decision); `missing-field`, `extra-field-after-valid-line`, `run-rerun-after-timeout` and `run-timeout-bounds-gates-only` were added. Built <date>." Second: "Issue #55 minors 5 to 8 are fixed in one batch; issue #55 minor 9 (a late preflight failure reruns every step) stays as designed. Not built yet."
  - Add, after the section "Plan rulings of the 2026-11-21 follow-ups (ratified by Eric 2026-11-21)", a section "## Plan rulings of the 2026-11-21 decision follow-ups (not Eric's; he may overrule)" that names this plan's path and holds:
    1. The no-base refusal gives its two commands as steps of one way through (run the checks against a named base, then `git push --no-verify`), not as alternatives: the hook refuses before it reads a pass record, so `make pre-push-checks` alone does not open it. Eric's comment on issue #51 says "or".
    2. The second no-base refusal (a remote sha that is not present locally) carries the same lines.
    3. The four added selftest cases of issue #51 item 4 are this plan's choice; they pass before and after the change and were shown to fail under a mutation.

- [ ] **Step 9: Done gate**

Run: `make verify >"$TMPDIR/verify-t1.log" 2>&1; echo "exit $?"; tail -n 1 "$TMPDIR/verify-t1.log"`
Expected: `exit 0`, `verify: OK` (the gate runs `pre-push-selftest`).

- [ ] **Step 10: Commit**

```bash
git add scripts/pre-push.sh scripts/pre-push-selftest.sh scripts/testdata/pre-push/rows.txt docs/adr/0020-local-ci.md
git commit -m "fix(ci): pre-push: verify-linux rule names its runner only, the no-base refusal names the way through, selftest cases (issues #59, #51)"
```

Pre-push checks this commit selects: none (no path of it is in a rule).

---

### Task 2: `atomicfile.Read` and `Open`; every reader of a replaced file goes through them (issue #58)

**Files:**
- Modify: `internal/atomicfile/atomicfile.go`, `internal/atomicfile/retry_windows.go` (comment only), `internal/atomicfile/atomicfile_windows_test.go`
- Create: `internal/atomicfile/read_test.go`, `internal/atomicfile/readers_test.go`
- Modify: the ten reader files of the table below; `internal/credential/loadfile_test.go`
- Modify: `docs/adr/0021-atomic-file-replacement.md`, `docs/adr/README.md`, `CLAUDE.md`

**Interfaces:**
- Consumes: the existing seams `rename`, `sleep`, `retryable`, the constant `maxRetries` and `isRetryable` of `internal/atomicfile`. `isRetryable` already matches a `*fs.PathError` (it uses `errors.As` to `syscall.Errno`); it does not change.
- Produces:
  - `func Read(path string) ([]byte, error)`: the content of `path`, like `os.ReadFile`, opened through `Open`.
  - `func Open(path string) (*os.File, error)`: like `os.Open`; on Windows an open refused with error 5 or 32 is tried again up to 5 times, after 10, 20, 30, 40 and 50 ms. Plan ruling 1 below.
  - `func retry(op func() error) error` (unexported): runs `op`, and while it fails with a `retryable` error runs it again, up to `maxRetries` more times, sleeping `n*10 ms` before retry `n`; returns the last attempt's own error. `Write`'s rename loop becomes a call to it, and `Open` calls it: one loop, two users.
  - A new seam `open = os.Open` beside `rename`.
  - Both functions return the failing call's own error (`*fs.PathError`), unwrapped, so `errors.Is(err, fs.ErrNotExist)` and `errors.Is(err, fs.ErrPermission)` answer as before at every call site. `Read` does not retry a failure of the read itself: errors 5 and 32 come from the open.

**The readers** (found with `rg -n 'os\.(ReadFile|Open|OpenFile)\(' internal cmd -g '!*_test.go'` on 8c10fcc). These eleven move:

| # | Site | File it reads | Becomes |
| --- | --- | --- | --- |
| 1 | `internal/profile/config.go:249` `Load` | `config.json` | `atomicfile.Read` |
| 2 | `internal/cli/init.go:238` `addProfile` | `config.json` (for the `.bak` copy) | `atomicfile.Read` |
| 3 | `internal/repoconfig/repoconfig.go:71` `load` | `.local/agentmesh.json` | `atomicfile.Read` |
| 4 | `internal/credential/store.go:124` `openRegular` (behind `Store.Load` and `LoadFile`) | credential key files, the pending key, a `-credential` file | `atomicfile.Open` |
| 5 | `internal/credential/source.go:52` `Cache.Load` | the bearer cache | `atomicfile.Read` |
| 6 | `internal/credential/human.go:51` `HumanCache.Load` | the human session cache | `atomicfile.Read` |
| 7 | `internal/pki/rootca/state.go:35` `loadState` | `state.json` | `atomicfile.Read` |
| 8 | `internal/pki/rootca/rootca.go:94` `Root` | `root.pem` | `atomicfile.Read` |
| 9 | `internal/pki/rootca/rootca.go:342` `currentCRL` | `root.crl` | `atomicfile.Read` |
| 10 | `internal/sessionstate/state.go:166` `Read` (and `List` through it) | `<session>.json` | `atomicfile.Read` |
| 11 | `internal/trust/store.go:135` `Store.readFile` (behind `pin.go:65`, `apply.go:164` and `:188`, `store.go:157`, `:175` and `:229`) | the pin, the intermediates, the CRLs, `revoked.json`, the state file | `atomicfile.Read` |

`internal/auth/keys` has no reader: it only writes (`WriteFile`) and parses; the key files it writes are read at site 4. Nothing changes there.

These do not move, and plan ruling 2 says why:

| Site | Reason |
| --- | --- |
| `internal/pki/rootca/rootca.go:151` `rootKey` (`root.key`) | created once with `os.Link` (`createKeyFile`), never replaced; ADR 0021 already lists the creator as not moved |
| `internal/trust/store.go:101` and `:107`, `internal/sessionstate/state.go:89`, `internal/pki/rootca/lock.go:24` | lock files, never replaced |
| `os.Stat`, `os.Lstat`, `os.ReadDir` in the same packages (`repoconfig.go:58`, `rootca.go:63`, `credential/store.go:45`, `:68` and `:236`, `sessionstate/state.go:195`, `trust/store.go:86`) | they do not open the file's content |
| `internal/server/cmd/keyfile.go:18` (intermediate key, created with `os.Link`), `internal/server/cmd/trust.go:29`, `internal/server/cmd/ca.go:110`, `internal/cli/ca.go:97`, `internal/server/config/load.go:72`, `internal/mcpcli/flags.go:107` | files the operator places or names; `atomicfile.Write` never writes them |
| `internal/server/cmd/cmd.go:310` and `:349` | the inspection API key file and the Slack token files: the operator's |
| `internal/cli/install.go:150`, `:346`, `:397` and `:499`, `internal/cli/init.go:284` | harness files (skills, prompts, hook and MCP settings) and `.gitignore`, written with `os.WriteFile` through `initer.write` |

**Import rules (checked in the throwaway clone with all eleven moves applied):** `scripts/m4-`, `m5-`, `m6-`, `m7-`, `m8-` and `m10-exit-checks.sh --deps-only` all exit 0. `internal/credential` and `internal/cli` gain a direct import of `internal/atomicfile`; their m6 groups are deny lists that do not name it. `internal/pki/rootca`, `internal/trust`, `internal/profile`, `internal/repoconfig` and `internal/sessionstate` import it already. No script changes, so this task selects no `gates-selftest`.

- [ ] **Step 1: Write `internal/atomicfile/read_test.go`.** It uses `swap`, `errSentinel` and `Write` from `atomicfile_test.go`. The tests mirror the write side's, with `open` in place of `rename`:

| Test | Setup | Assertions |
| --- | --- | --- |
| `TestReadReturnsContent` | `Write(f, "content", 0o600)` | `Read(f)` is `"content"`, nil |
| `TestOpenReturnsReadableFile` | same file | `Open(f)`: `Stat()` is regular with size 7, `io.ReadAll` gives `"content"`; close it |
| `TestReadMissingFile` | `sleep` counts its calls; path does not exist | `Read`: `errors.Is(err, fs.ErrNotExist)`, `errors.As` to `*fs.PathError` with `Op == "open"` and `Path == p`; `Open`: `fs.ErrNotExist`; zero sleeps |
| `TestReadRetriesOpenThenSucceeds` | `retryable` always true; `open` returns `errSentinel` three times, then `os.Open` | content read; 4 `open` calls; sleeps exactly 10, 20, 30 ms |
| `TestReadGivesUpAfterFiveRetries` | subtests `Read` and `Open`; `retryable` always true; `open` always returns one `denied := &fs.PathError{Op: "open", Path: p, Err: fs.ErrPermission}` | `err == error(denied)` (the same value, unwrapped) and `errors.Is(err, fs.ErrPermission)`; 6 `open` calls; sleeps exactly 10, 20, 30, 40, 50 ms |
| `TestReadDoesNotRetryOtherErrors` | `retryable` always false; `open` returns `errSentinel` | `errors.Is(err, errSentinel)`; 1 call; zero sleeps |

- [ ] **Step 2: Write `internal/atomicfile/readers_test.go`: `TestReadersGoThroughAtomicfile`.** With `go/parser` (mode 0) and `ast.Inspect`, count the calls whose function is the selector `os.ReadFile` or `os.Open` in every non-test `.go` file of `../profile`, `../repoconfig`, `../auth/keys`, `../credential`, `../pki/rootca`, `../sessionstate` and `../trust` (fail if a directory yields no file). Key each count as `"<slash path of the file> os.<Name>"`. Compare with this literal table and fail on any difference in either direction, naming the sites in sorted order (a site over its count: "read through atomicfile.Read or Open, or add the site with its reason"; a table entry over what was found: "stale table entry"):

```go
stay := map[string]int{
	// root.key is created once with os.Link and never replaced (ADR 0021).
	"../pki/rootca/rootca.go os.ReadFile": 1,
	// The .lock file, opened read-only when the directory is not writable.
	"../trust/store.go os.Open": 1,
}
```

- [ ] **Step 3: Extend `internal/atomicfile/atomicfile_windows_test.go`.** Add `"io/fs"` to its imports. At the end of `TestRetryableErrnos` add:

```go
	if !isRetryable(&fs.PathError{Op: "open", Err: syscall.ERROR_ACCESS_DENIED}) || !isRetryable(&fs.PathError{Op: "open", Err: syscall.Errno(32)}) {
		t.Error("a refused open must retry")
	}
	if isRetryable(&fs.PathError{Op: "open", Err: syscall.ERROR_FILE_NOT_FOUND}) {
		t.Error("a missing file must not retry")
	}
```

and add (this code compiles under `GOOS=windows go test -c`; no task can run it, see "Completion"):

```go
// holdExclusive opens path with no sharing, so every other open fails with
// ERROR_SHARING_VIOLATION until the handle is closed.
func holdExclusive(t *testing.T, path string) syscall.Handle {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestReadWhileFileHeldBriefly(t *testing.T) {
	f := filepath.Join(t.TempDir(), "f")
	if err := Write(f, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := holdExclusive(t, f)
	go func() {
		time.Sleep(40 * time.Millisecond)
		_ = syscall.CloseHandle(h)
	}()
	b, err := Read(f)
	if err != nil || string(b) != "one" {
		t.Fatalf("Read = %q, %v", b, err)
	}
}

func TestReadFailsWhileFileHeldExclusively(t *testing.T) {
	f := filepath.Join(t.TempDir(), "f")
	if err := Write(f, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := holdExclusive(t, f)
	defer func() { _ = syscall.CloseHandle(h) }()
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"Read", func() error { _, err := Read(f); return err }},
		{"Open", func() error { _, err := Open(f); return err }},
	} {
		start := time.Now()
		err := tc.call()
		took := time.Since(start)
		var errno syscall.Errno
		if !errors.As(err, &errno) || errno != syscall.Errno(32) {
			t.Fatalf("%s: err %v, want ERROR_SHARING_VIOLATION", tc.name, err)
		}
		if took < 140*time.Millisecond || took >= 2*time.Second {
			t.Fatalf("%s: took %v", tc.name, took)
		}
	}
}
```

- [ ] **Step 4: Add two tests to `internal/credential/loadfile_test.go`.** `TestLoadFileRefusesDirectory`: `LoadFile(dir)` for `dir := t.TempDir()` fails with an error that contains `dir + " is not a regular file"`. `TestLoadRefusesOversizedFile`: a file `big` of `64*1024+1` zero bytes at mode 0600 in `dir`; `Store{Dir: dir}.Load("big")` fails with an error that contains `<its path> + " is larger than 65536 bytes"` (`Store.Load`, not `LoadFile`, so that no Windows access-list check runs first). Both pass before and after the move (measured); they pin Review Focus 4, which no test covered.

- [ ] **Step 5: Run and see the package fail to compile**

Run: `go test ./internal/atomicfile/`
Expected: a build failure naming `undefined: Read`, `undefined: Open` and `undefined: open`.

- [ ] **Step 6: Implement in `internal/atomicfile/atomicfile.go`** as the Interfaces block states: the seam, `retry`, `Open`, `Read` (close with `defer func() { _ = f.Close() }()`, read with `io.ReadAll`), and `Write` calling `retry(func() error { return rename(tmp, path) })`. The package comment gains "and reads a file that is replaced that way"; the `maxRetries` comment says "a rename or an open". `Open`'s comment states the retry, the unwrapped error and that it is for a reader that must check the file it opened (type, mode, size) before reading. In `retry_windows.go` the `isRetryable` comment says "a rename or an open".

- [ ] **Step 7: Run and see only the site test fail**

Run: `go test ./internal/atomicfile/`
Expected (measured): every test passes except `TestReadersGoThroughAtomicfile`, which names nine sites: `os.ReadFile` in `../profile/config.go`, `../repoconfig/repoconfig.go`, `../credential/source.go`, `../credential/human.go`, `../pki/rootca/state.go`, `../sessionstate/state.go`, `../trust/store.go` (1 each, 0 allowed) and `../pki/rootca/rootca.go` (3, 1 allowed), and `os.Open` in `../credential/store.go` (1, 0 allowed); plus one `stale table entry` line for `../pki/rootca/rootca.go os.ReadFile` (3 found, want 1).

- [ ] **Step 8: Move the eleven readers** of the table. Each is a one-call replacement plus the import; error handling and messages stay as they are. `internal/pki/rootca/state.go` loses its `os` import. In `internal/sessionstate/state.go`, extend the comment in `writeLocked` with: "`Read` retries its open the same way through `atomicfile.Read`; the hooks' 500 ms timer (`runHook`) bounds both."

- [ ] **Step 9: Run the tests, the Windows build and the import rules**

Run:
```bash
go test ./internal/atomicfile/ ./internal/profile/ ./internal/repoconfig/ ./internal/credential/ ./internal/pki/rootca/ ./internal/sessionstate/ ./internal/trust/ ./internal/cli/
GOOS=windows go test -c -o /dev/null ./internal/atomicfile/
for s in m4 m5 m6 m7 m8 m10; do bash scripts/$s-exit-checks.sh --deps-only >/dev/null 2>&1; echo "$s exit $?"; done
```
Expected (measured): eight `ok` lines; the Windows test binary builds; six `exit 0` lines.

- [ ] **Step 10: Update the docs.**
  - `docs/adr/0021-atomic-file-replacement.md`:
    - "Plan:" line: add "; the reader side: `docs/superpowers/plans/2026-11-21-decision-followups.md` (Task 2)".
    - The issue #58 bullet ends "Built <date of this task's commit>." in place of "Not built yet."
    - Add a section "## Plan rulings of the reader side (not Eric's; he may overrule)":
      1. `internal/atomicfile` also exports `Open(path) (*os.File, error)` with the same retry. `credential.openRegular` checks the type, the mode and the size of the file on the handle it opened, before it reads; `Read` would read a file it has not checked. `Read` is `Open` plus `io.ReadAll`.
      2. What moves is every content read (`os.ReadFile`, `os.Open`) of a file `atomicfile.Write` replaces: the eleven sites (list them with the files they read). Not moved: `root.key` (created with `os.Link`), the lock files, `os.Stat`, `os.Lstat` and `os.ReadDir`, and files the operator places or names.
      3. `internal/cli/init.go` (`addProfile`) moves although `internal/cli` is not one of the packages Eric listed: it reads `config.json`.
      4. `TestReadersGoThroughAtomicfile` holds the direct reads that stay, each with its reason. It has no mutation block in `scripts/check-gates-selftest.sh`: the block would select `gates-selftest` (about an hour) for a unit test this task showed failing on the nine files.
    - "Consequences": add that `Read` and `Open` return the failing call's own error after the last attempt; that on Windows a read the system truly denies (error 5) now fails 150 ms later with the same error; that a missing file is not retried; that the Windows tests hold the file with share mode 0 (`TestReadWhileFileHeldBriefly`, `TestReadFailsWhileFileHeldExclusively`) and so prove error 32 and the bound, while error 5 is covered by `TestRetryableErrnos` only.
  - `docs/adr/README.md`, row 0021: the status becomes "Accepted (Eric, 2026-11-20 and 2026-11-21); the plan rulings of the write side ratified 2026-11-21; four of the reader side pending his review".
  - `CLAUDE.md`, the `internal/atomicfile` bullet: after the sentence on `Write` add "`Read(path)` and `Open(path)` retry a refused open the same way (issue #58)"; change "write through it" to "write through it and read those files through it (`TestReadersGoThroughAtomicfile` holds the direct reads that stay)".

- [ ] **Step 11: Lint and done gate**

Run: `make verify >"$TMPDIR/verify-t2.log" 2>&1; echo "exit $?"; tail -n 1 "$TMPDIR/verify-t2.log"`
Expected: `exit 0`, `verify: OK` (the gate includes `GOOS=windows go vet` and `GOOS=windows golangci-lint` over the Windows test file).

- [ ] **Step 12: Commit**

```bash
git add internal/atomicfile internal/profile/config.go internal/repoconfig/repoconfig.go internal/credential/store.go internal/credential/source.go internal/credential/human.go internal/credential/loadfile_test.go internal/pki/rootca/rootca.go internal/pki/rootca/state.go internal/sessionstate/state.go internal/trust/store.go internal/cli/init.go docs/adr/0021-atomic-file-replacement.md docs/adr/README.md CLAUDE.md
git commit -m "feat(atomicfile): Read and Open retry a refused open on Windows; eleven readers go through them (issue #58)"
```

Pre-push checks this commit selects: `windows-test` (`internal/atomicfile/**`, `internal/credential/**`, `internal/sessionstate/**`). Its Windows tests run for the first time in "Completion".

---

### Task 3: Issue #55 minors 5 to 8

**Files:**
- Modify: `scripts/windows-test.sh`, `scripts/windows-test-selftest.sh` (minor 5)
- Modify: `docs/ops/signing-keys.md` (minor 6)
- Modify: `api/openapi.yaml`, `internal/bus/signingkeys.go`; regenerate `internal/gen/gen.go` and `internal/gen/spec/spec.go` (minor 7)
- Modify: `scripts/testdata/verify-linux/docker`, `scripts/verify-linux.sh` (minor 8)
- Modify: `docs/adr/0020-local-ci.md`

**Interfaces:**
- Consumes: the ADR 0020 bullet "Issue #55 minors 5 to 8 ... Not built yet." and the plan-rulings section, both left by Task 1.
- Produces: nothing a later task uses.

**Minor 5: the already-running check compares normalized paths.**

- [ ] **Step 1: Add the case to `scripts/windows-test-selftest.sh`** before `case_stale_lock`, and add `already_running_other_spelling` after `already_running` in the list of the final `for` loop:

```bash
# vmrun lists the VM under another spelling of its path (here: the real path, while the script was
# given a symlinked one): it is still the running test VM (issue #55 minor 5).
case_already_running_other_spelling() {
  setup_case already-running-other-spelling already-running
  ln -s "$CDIR" "$TMP/already-running-link"
  plant_files
  WT_VMX_OVERRIDE=$TMP/already-running-link/test.vmx run_script
  unset WT_VMX_OVERRIDE
  expect_rc 2
  expect_msg "already running"
  expect_msg "vmrun stop"
  expect_not_called revertToSnapshot
  expect_not_called start
  expect_no_lock
  expect_planted
  finish_case
}
```

- [ ] **Step 2: Run and see it fail**

Run: `make windows-test-selftest`
Expected (measured): exit 1, `cases: 19 passed: 18 failed: 1`, `failed: already-running-other-spelling` (the run does not see the VM as running and goes on to revert it; a `warning: command substitution: ignored null byte in input` line from `expect_planted` belongs to this failure).

- [ ] **Step 3: Change `scripts/windows-test.sh`.** Replace `grep -qxF "$VMX" "$WORK/list.out" && RUNNING=1` with a loop over the lines of `$WORK/list.out` that sets `RUNNING=1` when a line that starts with `/` has `norm` equal to `$vmx_norm` (both already exist above it):

```bash
while IFS= read -r listed || [ -n "$listed" ]; do
  case "$listed" in /*) [ "$(norm "$listed")" != "$vmx_norm" ] || RUNNING=1 ;; esac
done <"$WORK/list.out"
```

- [ ] **Step 4: Run the selftest and lint**

Run: `make windows-test-selftest && shellcheck -x scripts/windows-test.sh scripts/windows-test-selftest.sh`
Expected (measured): `cases: 19 passed: 19 failed: 0`, no shellcheck output.

**Minor 6: `docs/ops/signing-keys.md` states what the key files need from the file system.**

- [ ] **Step 5: Add one paragraph** to the section "A first start", after the bullet list that describes `ca init`, `ca sign`, `ca revoke` and `ca csr`. Every claim in it is from source or was measured; keep them as stated:

> The root directory and `intermediate.key` need a file system with hard links and per-file permissions. `ca init` and `ca csr` create a key file under a temporary name and hard-link it into place, and on Unix `ca sign`, `ca revoke` and the server read a key only at mode 0600 or narrower. FAT and exFAT, the usual formats of removable media, have neither, on any operating system. On macOS `ca init -dir` on such a volume fails with `agentmesh ca: rootca: link <dir>/.root.key-<digits> <dir>/root.key: operation not supported` (exit 1) and leaves an empty directory. A root copied onto one shows mode 0700 on every file, `chmod 600` reports success and changes nothing, and `ca sign` refuses the key: `root.key has mode 0700, which other accounts can read or write, and holds the root private key; chmod 600 ...`. Keep a root on a file system that has both (APFS, ext4, XFS; NTFS on Windows), and format removable media that way before `ca init`.

Sources: `internal/pki/rootca/rootca.go:133` and `internal/keyprovider/file.go:146` (`os.Link`); `internal/cli/ca.go:150` and `internal/server/cmd/keyfile.go:37` (the mode test `perm&^0o600 != 0`). Measured on macOS (Darwin 27.2) on 2026-11-21 with `hdiutil create -fs ExFAT` and `-fs MS-DOS` images: both gave the `ca init` error above; the copied-root refusal was measured on the exFAT image. Linux was not measured: say nothing about what a Linux mount shows.

**Minor 7: the stale "old key set" text.**

- [ ] **Step 6: Edit four descriptions in `api/openapi.yaml`** (schemas `SigningKey`, the signing key list and the rotation result; lines 5519, 5522, 5569, 5616 on 8c10fcc). Delete the stale clause and add nothing:

| Line | Delete |
| --- | --- |
| 5519 (`serial`), 5522 (`issuer_thumbprint`) | the sentence ` Empty while the server still answers from its old key set.` |
| 5569, 5616 (`trust_number`) | the clause `, 0 while the server answers from its old key set` |

Why deletion is right: the old key set and the adapter that answered from it are gone (ADR 0019 Ruling 14, "removed since"); `busLeaf` (`internal/core/signingkeys/revoke.go`) always fills `Serial` and `IssuerThumbprint` from the certificate. No `minimum`, `required` or example changes: the diff is documentation-only.

- [ ] **Step 7: Fix the same wording in `internal/bus/signingkeys.go`.** In the `SigningKey` comment delete "; the last two are empty while the old key set answers (until Task 23)". In the `SigningKeyList` comment, "(0 until the trust material is wired)" becomes "(0 until the trust material first changes: the schema seeds the row with 0)" (`internal/store/sqlite/schema/0001_initial.sql:201` and `:208`).

- [ ] **Step 8: Regenerate and check**

Run: `make generate && rg -c 'old key set' api/openapi.yaml internal/gen internal/bus; git status --short`
Expected: `rg` prints nothing (no match); `git status` lists `api/openapi.yaml`, `internal/gen/gen.go`, `internal/gen/spec/spec.go` and `internal/bus/signingkeys.go` among this task's files. Measured: `go run ./tools/catscheck changed-paths <old> <new>` exits 0 for this diff, so the pre-commit hook prints `cats-precommit: documentation-only change to api/openapi.yaml; skipping CATS` and does not fuzz.

**Minor 8: the fake docker and one comment line.**

- [ ] **Step 9: In `scripts/testdata/verify-linux/docker` change `set -u` to `set -euo pipefail`. In the header of `scripts/verify-linux.sh` rewrap the one over-long line (line 22 on 8c10fcc)** so that it reads:

```
# overlap safely (same commit: the second is refused, exit 2, naming the first's PID; a dead
# holder's lock is cleared): names carry the PID, and the Go module and build caches are the
```

The other fakes are strict already (`scripts/testdata/cats-fake/cats`, `scripts/testdata/windows-test/vmrun` and `security` each have `set -euo pipefail`), so there is no further instance.

Run: `make verify-linux-selftest && shellcheck -x scripts/testdata/verify-linux/docker scripts/verify-linux.sh`
Expected (measured with the strict mode): `cases: 11 passed: 11 failed: 0`, no shellcheck output.

- [ ] **Step 10: Update `docs/adr/0020-local-ci.md`.** The bullet "Issue #55 minors 5 to 8 are fixed in one batch; ..." ends "Built <date of this task's commit>." In "Plan rulings of the 2026-11-21 decision follow-ups" add:
  4. Minor 5: the already-running check compares `norm` of each absolute line of `vmrun list` with `norm` of the configured path. `norm` lowercases, so two paths that differ only in case count as one VM; the error is on the refusing side.
  5. Minor 6: the paragraph also covers `ca csr` and the server's read of `intermediate.key`, which have the same two needs, and quotes macOS output only.
  6. Minor 7: the stale clauses were deleted, not replaced, and the same wording in `internal/bus/signingkeys.go` was fixed with them.

- [ ] **Step 11: Done gate**

Run: `make verify >"$TMPDIR/verify-t3.log" 2>&1; echo "exit $?"; tail -n 1 "$TMPDIR/verify-t3.log"`
Expected: `exit 0`, `verify: OK` (the gate runs `spec-lint`, `generate-check`, `windows-test-selftest` and `verify-linux-selftest`).

- [ ] **Step 12: Commit**

```bash
git add scripts/windows-test.sh scripts/windows-test-selftest.sh docs/ops/signing-keys.md api/openapi.yaml internal/gen/gen.go internal/gen/spec/spec.go internal/bus/signingkeys.go scripts/testdata/verify-linux/docker scripts/verify-linux.sh docs/adr/0020-local-ci.md
git commit -m "fix: issue #55 minors 5 to 8: normalized VMX comparison, key file system needs, stale key set text, strict fake docker"
```

Pre-push checks this commit selects: `windows-test` (`scripts/windows-test.sh`) and `verify-linux` (`scripts/verify-linux.sh`, which Task 1's rule still names; the comment fix is its only cause).

---

### Task 4: The release preflight drops its own `vet-tags` step

**Files:**
- Modify: `release/release.sh` (the `steps` array of `preflight`), `release/test-release.sh` (`pf_names`, line 554 on 8c10fcc)
- Modify: `docs/release.md` (lines 71 and 98 on 8c10fcc), `CLAUDE.md`, `docs/adr/0020-local-ci.md`

**Interfaces:**
- Consumes: nothing.
- Produces: a preflight of ten steps, in this order: `verify`, `verify-linux`, `windows-test`, `release-check`, `release-lint`, `release-install-check`, `tagged-tests`, `pen-check`, `docker-smoke`, `m9-exit-checks`.

Searched on 8c10fcc with `rg -n 'vet-tags' .` and for a step count: the only harness that knows the preflight's steps is `pf_names` in `release/test-release.sh`. `release/test-pipeline.sh` replaces `preflight` with a stub, `scripts/m9-exit-checks.sh` does not mention it, and no file counts the steps ("11 steps" in `docs/windows-test.md` is the guest job's). `make vet-tags`, `scripts/vet-tags.sh`, the `vet-cross` recipe and the `ci.yml` job `signing-key-tags` stay as they are.

- [ ] **Step 1: Check the premise**

Run: `env -u MAKEFLAGS make -n verify | grep -c 'bash scripts/vet-tags.sh'`
Expected: `1` (`verify` reaches `vet-tags` through `vet-cross`). If it is 0, stop and report.

- [ ] **Step 2: Remove `vet-tags` from `pf_names` in `release/test-release.sh`** so that it is the ten names of the Interfaces block, space-separated.

- [ ] **Step 3: Run and see one check fail**

Run: `bash release/test-release.sh >"$TMPDIR/t4.log" 2>&1; echo "exit $?"; grep -E '^FAIL|^test-release:' "$TMPDIR/t4.log" | cut -c1-80`
Expected (measured): `exit 1`, `FAIL preflight-all-pass-order: ...`, `test-release: 218 passed, 1 failed`.

- [ ] **Step 4: Delete the line `"vet-tags|make -C $SRC vet-tags"`** from the `steps` array in `release/release.sh`.

- [ ] **Step 5: Run again**

Run: `bash release/test-release.sh | tail -n 1 && shellcheck -x release/release.sh release/test-release.sh`
Expected (measured): `test-release: 219 passed, 0 failed`, no shellcheck output.

- [ ] **Step 6: Update the docs.**
  - `docs/release.md`, line 71: remove "`make vet-tags`, " from the list, and after "in that order." add "`make vet-tags` is not a step of its own: `make verify` runs it through `vet-cross`." Line 98: remove "`vet-tags`, " from the list and, after "preflight (above)", add ", and `vet-tags` runs inside its `make verify`".
  - `CLAUDE.md`, the preflight bullet (Commands): remove "`vet-tags`, ". The signing key provider bullet: "(it runs in `make verify` through `vet-cross` and in the release preflight; ..." becomes "(it runs in `make verify` through `vet-cross`, which is how the release preflight reaches it; ...".
  - `docs/adr/0020-local-ci.md`: the bullet "The release preflight drops its own `vet-tags` step ..." ends "Built <date of this task's commit>. Section 6 of the design still lists `make vet-tags`; this decision supersedes that line." in place of "Not built yet."

- [ ] **Step 7: Done gate**

Run: `make verify >"$TMPDIR/verify-t4.log" 2>&1; echo "exit $?"; tail -n 1 "$TMPDIR/verify-t4.log"; make release-check >"$TMPDIR/rc-t4.log" 2>&1; echo "exit $?"; tail -n 3 "$TMPDIR/rc-t4.log"; bash scripts/m9-exit-checks.sh --real-only >"$TMPDIR/m9-t4.log" 2>&1; echo "exit $?"; grep -c '^FAIL' "$TMPDIR/m9-t4.log"`
Expected: `exit 0` and `verify: OK`; `exit 0` for `release-check` (it needs the tools its help text names); `exit 0` and `0` for the m9 checks.

- [ ] **Step 8: Commit**

```bash
git add release/release.sh release/test-release.sh docs/release.md CLAUDE.md docs/adr/0020-local-ci.md
git commit -m "fix(release): the preflight drops its own vet-tags step; verify runs it through vet-cross"
```

Pre-push checks this commit selects: none.

---

## Completion (after Task 4; the controller runs it, not a task implementer)

No task can run the Windows-only tests of Task 2: they compile on macOS and run only in the test VM. One run covers them.

- [ ] **Step 1: `make verify` on the final commit**, output to a file; expect `verify: OK`.

- [ ] **Step 2: `make pre-push-checks`** (needs the test VM, the two Keychain items and Docker; start it with `run_in_background` and wait for the notification).

Expected selection, from `bash scripts/pre-push.sh --select "$(git merge-base HEAD origin/main)" HEAD` (measured on the code changes of all four tasks in the throwaway clone; `origin/main..HEAD` held no other commit when this plan was written): `windows-test` and `verify-linux`. `gates-selftest` is not expected: no task touches a gate script or a gate recipe of the `Makefile`. If it is selected, find out which path selected it before running an hour-long check.

The guest runs `go test -json` and writes each event's output to the step log, so passing tests are named. In `go-test-arm64.log` and `go-test-amd64.log` under `<state>/logs/windows-test/<sha>/guest/`, check for `--- PASS: TestReadWhileFileHeldBriefly`, `--- PASS: TestReadFailsWhileFileHeldExclusively` and the `ok` line of `internal/atomicfile` (a skipped or missing test is not a pass). If one fails on the error number or on the timing, do not change `isRetryable`, the bound or the test's limits: those are Eric's decision. Report the log lines; a wrong test setup (for example the hold not being exclusive) is a fix to the test, anything else goes to Eric.

- [ ] **Step 3: Verify the hook without pushing**

Run: `printf 'refs/heads/main %s refs/heads/main %s\n' "$(git rev-parse HEAD)" "$(git rev-parse origin/main)" | bash scripts/pre-push.sh origin x; echo "exit $?"`
Expected: two `pass recorded` lines and `exit 0`.

- [ ] **Step 4: Report and stop.** Pushing `main` is Eric's or the controller's decision. After the push lands: close issues #58 and #59; close #51 (items 1 and 4 built, the rest built earlier) and #55 (minors 5 to 8 built, minor 9 closed as designed), each with a comment that names the commits. The plan rulings recorded in ADR 0020 and ADR 0021 wait for Eric's review; list them in the report.

## Open items (not decided by Eric; this plan does not decide them)

1. Plan rulings waiting for Eric: three of Task 1 and three of Task 3 (ADR 0020), four of Task 2 (ADR 0021). The two he is most likely to want to see are in "Open questions for Eric" above.
2. Error 5 on an open during a replace is covered by the errno test only; no test reproduces a real rename racing a real open, because it cannot be made deterministic.
3. `docs/ops/signing-keys.md` now says what FAT and exFAT do on macOS; Linux and Windows were not measured.
4. The design document's section 6 still lists `make vet-tags` as a preflight step; plans do not edit files under `docs/superpowers/`, and ADR 0020 records the supersession.
