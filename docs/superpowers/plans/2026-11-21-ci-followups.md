# Local CI Follow-ups Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build the five follow-ups Eric decided on 2026-11-20: the pre-push hook verifies recorded passes instead of running slow checks, `make verify` gains the harness selftests and `vet-cross`, the windows-test rule matches `*_windows*.go`, and every atomic file replace goes through one helper that retries the rename on Windows.

**Architecture:** `scripts/pre-push.sh` keeps its one selection function and gains a `--run` mode (the `make pre-push-checks` target); the hook mode stops calling runners. A new standard-library-only package `internal/atomicfile` holds the write-temp, sync, rename sequence, and six packages call it. The import rules that constrain those packages allow the new leaf.

**Tech Stack:** bash (`set -euo pipefail`), GNU make, Go 1.27, `go/parser` (a test), perl `alarm` as the time bound.

**Spec:** `docs/adr/0020-local-ci.md`, section "Decisions (Eric, 2026-11-20, human-made)", and Eric's comments on GitHub issues #51, #55, #56 and #57 (`gh issue view N --comments`). There is no separate design document; where this plan decides something those sources leave open, it says "plan ruling" and the task records it in an ADR.

## Global Constraints

- Work lands on `main`. No branch, no PR. One commit per task. Do not push: pushing is Eric's or the controller's step after "Completion".
- Done gate of every task: `make verify` ends with `verify: OK` on the task's commit (needs Docker running and `git config core.hooksPath` equal to `.githooks`). Passing a subset is not done. Send the output to a file and print its tail.
- Frozen decisions (Eric, 2026-11-20). Do not reinterpret them:
  - Issue #57 option (b): `make pre-push-checks [TIP=sha]` runs and records every check the push selects; the hook only verifies the pass records and, on a miss, prints the exact make command and exits 1.
  - Issue #55 item 1: `pre-push-selftest`, `verify-linux-selftest` and `windows-test-selftest` go into `make verify`.
  - Issue #51 item 3: the windows-test rule `*_windows.go` widens to `*_windows*.go`. Item 6: `vet-cross` goes into `make verify`.
  - Issue #56 option A: a standard-library-only leaf `internal/atomicfile` (write, sync, rename with a bounded retry on Windows), allowlisted in the m5 and m7 leaf rules; `profile`, `repoconfig`, `auth/keys`, `pki/rootca`, `sessionstate` and `trust` move onto it.
- Do not change any other path rule of `scripts/pre-push.sh`. Issue #51 item 5 (narrowing) waits for Eric's approval of `.superpowers/sdd/2026-11-21-ci-followups/windows-rules-analysis.md`; the verify-linux rules are not part of any decision.
- Shell scripts: `#!/usr/bin/env bash`, `set -euo pipefail`, paths built from `ROOT`, `grep -E` (never `rg`), no GNU `timeout` or `sha256sum` (bound a command with `perl -e 'alarm shift; exec @ARGV' SECONDS cmd...`). Use only bash constructs `scripts/pre-push.sh` already uses. Every changed script passes `shellcheck -x`.
- Check names stay `windows-test`, `verify-linux`, `gates-selftest`. State directory: `AGENTMESH_DEV_STATE`, else `${XDG_STATE_HOME:-$HOME/.local/state}/agentmesh-dev`, with `logs/<check>/<commit>/` and `passes/<check>/<commit>` (`scripts/lib/devstate.sh`).
- Go: `gofmt`, `golangci-lint run ./...` and `GOOS=windows golangci-lint run ./...` clean. No new module. `internal/atomicfile` imports the standard library only, on every GOOS.
- American English in code, comments and docs. `CLAUDE.md` edits stay brief and project-specific.
- End every commit message with the attribution lines your session's system reminder gives.
- A file under `docs/superpowers/` or `.superpowers/` is not edited by any task, except this plan's checkboxes.

## Review Focus

1. A push to an existing branch whose remote commit is not the merge-base with `origin/main`: the command the hook prints must, run verbatim, record exactly the checks that hook run looks for. Otherwise the user loops between the hook and the target. Test: Task 2, the two `round-trip` cases.
2. `gates-selftest` hangs: `make pre-push-checks` must stop it at its bound, record no pass and say how to clean up. Test: Task 2, `run-gates-timeout`.
3. Two `make pre-push-checks` runs at once: `check-gates-selftest.sh` does not support overlapping runs. The second must be refused, and a dead holder's lock must not block the next run. Test: Task 2, the three `run-lock` cases.
4. A crash between the temp file and the rename leaves `<name>.tmp-<16 hex>` in a credential directory: the credential store must not list it as an identity. The temp name is therefore part of the contract. Test: Task 5, `TestWriteTempName` (and the existing `internal/credential/store_test.go:142`).
5. On Windows a reader that never lets go of the file: the write must fail within about 150 ms, leave the old file whole and leave no temp file. Test: Task 5, `TestWriteFailsWhileReaderHoldsFile` (Windows) and `TestWriteGivesUpAfterFiveRetries` (every platform).

## File Structure

| File | Task | Change |
| --- | --- | --- |
| `scripts/pre-push.sh` | 1, 2 | rule glob (1); `--run` mode, verify-only hook, gates lock, timeout seam, header (2) |
| `scripts/testdata/pre-push/rows.txt` | 1 | three rows |
| `scripts/pre-push-selftest.sh` | 2 | part 2 rewritten for the verify-only hook; `--run` cases |
| `scripts/lib/devstate.sh` | 2 | header documents `gates-selftest.lock.d` |
| `Makefile` | 2, 3, 4 | `pre-push-checks` target (2); three selftests in `verify` (3); `vet-cross` in `verify` (4) |
| `docs/windows-test.md`, `docs/adr/0020-local-ci.md`, `CLAUDE.md` | 1 to 5 | each task updates its own lines |
| `docs/release.md`, `.github/workflows/ci.yml` | 4 | one stale phrase each |
| `internal/atomicfile/atomicfile.go`, `retry_windows.go`, `retry_other.go`, `atomicfile_test.go`, `atomicfile_windows_test.go` | 5 | new package |
| `internal/auth/keys/file.go`, `internal/profile/config.go`, `internal/repoconfig/repoconfig.go`, `internal/pki/rootca/state.go`, `internal/sessionstate/state.go`, `internal/trust/store.go` | 5 | call `atomicfile.Write` |
| `scripts/m5-exit-checks.sh`, `scripts/m7-exit-checks.sh`, `scripts/check-gates-selftest.sh` | 5 | allowlist entries, two probes |
| `docs/adr/0021-atomic-file-replacement.md`, `docs/adr/README.md` | 5 | new ADR and its index row |

---

### Task 1: The windows-test rule matches `*_windows*.go` (issue #51 item 3)

**Files:**
- Modify: `scripts/pre-push.sh` (header line `windows-test    *.ps1, release/**, go.mod, go.sum, *_windows.go, ...` and the `case` pattern `*_windows.go` in `select_checks`)
- Modify: `scripts/testdata/pre-push/rows.txt`
- Modify: `docs/adr/0020-local-ci.md`
- Test: `scripts/pre-push-selftest.sh` (unchanged; it reads the rows)

**Interfaces:**
- Consumes: nothing.
- Produces: the rule text `*_windows*.go` that Task 2 leaves untouched.

- [ ] **Step 1: Add the failing rows** after the `windows-suffix` row of `scripts/testdata/pre-push/rows.txt`:

```
windows-test-suffix | internal/x/io_windows_test.go | windows-test
windows-arch-suffix | internal/x/io_windows_arm64.go | windows-test
windows-in-name-only | internal/x/windowsutil.go | none
```

- [ ] **Step 2: Run the selftest and see the two new rows fail**

Run: `make pre-push-selftest`
Expected: exit 1, `cases: 64 passed: 62 failed: 2`, the failed names `row windows-test-suffix` and `row windows-arch-suffix` (each `selected 'none', want 'windows-test'`).

- [ ] **Step 3: Widen the glob.** In `select_checks` replace the pattern `*_windows.go` with `*_windows*.go`; in the header replace `*_windows.go` with `*_windows*.go`. Change nothing else in the rule list.

- [ ] **Step 4: Run the selftest and lint**

Run: `make pre-push-selftest && shellcheck -x scripts/pre-push.sh`
Expected: `cases: 64 passed: 64 failed: 0`, no shellcheck output.

- [ ] **Step 5: Update ADR 0020.** In "Decisions (Eric, 2026-11-20, human-made)" split the issue #51 bullet into three bullets, one per item, and end item 3's with "Built <date of this task's commit> (`scripts/pre-push.sh`, three rows in `scripts/testdata/pre-push/rows.txt`)." Items 5 and 6 keep "Not yet built."

- [ ] **Step 6: Done gate**

Run: `make verify >"$TMPDIR/verify-t1.log" 2>&1; echo "exit $?"; tail -n 3 "$TMPDIR/verify-t1.log"`
Expected: `exit 0`, last line `verify: OK`.

- [ ] **Step 7: Commit**

```bash
git add scripts/pre-push.sh scripts/testdata/pre-push/rows.txt docs/adr/0020-local-ci.md
git commit -m "fix(ci): the windows-test rule matches *_windows*.go (issue #51 item 3)"
```

---

### Task 2: `make pre-push-checks`; the hook only verifies pass records (issue #57 option b)

**Files:**
- Modify: `scripts/pre-push.sh`
- Modify: `scripts/pre-push-selftest.sh`
- Modify: `scripts/lib/devstate.sh` (header comment only)
- Modify: `Makefile`
- Modify: `docs/windows-test.md`, `docs/adr/0020-local-ci.md`, `CLAUDE.md`
- Not modified: `.githooks/pre-push` (it already `exec`s `scripts/pre-push.sh "$@"`)

**Interfaces:**
- Consumes: `select_checks BASE TIP` (prints `<check> <reason>` lines), `devstate_passed`, `devstate_record_pass`, `devstate_logdir`, `devstate_dir`.
- Produces:
  - `pre-push.sh --run [TIP [BASE]]`: exit 0 nothing selected, or every selected check passed or already has a pass; exit 1 a check failed, the gates lock is held, or no base can be derived; exit 2 usage, TIP or BASE not a commit, or a bad timeout value.
  - `make pre-push-checks [TIP=rev] [BASE=rev]` runs `bash scripts/pre-push.sh --run $(TIP) $(BASE)` with `TIP ?= HEAD` and `BASE ?=` (empty).
  - Hook mode (`pre-push.sh [REMOTE URL]`): exit 0 nothing selected or every selected check has a pass; exit 1 a pass is missing or the input is not understood. It never calls a runner.
  - Seams: `AGENTMESH_PREPUSH_RUNNERS` (unchanged), `AGENTMESH_PREPUSH_GATES_TIMEOUT` (whole seconds, default 5400), `AGENTMESH_DEV_STATE`.

**Selection semantics (plan rulings; Eric decided the target and `TIP`, not these):**
- `TIP` defaults to `HEAD` and is resolved to a full commit SHA.
- `BASE`, when not given, is `git merge-base TIP origin/main`: everything in TIP that `origin/main` lacks. This is the hook's own rule for a new ref, and equals the hook's base for an ordinary push to `main`.
- With no `origin/main` and no `BASE`, `--run` exits 1 with `pre-push: there is no merge-base of <tip> with origin/main; name the base: make pre-push-checks TIP=<tip> BASE=<sha>`.
- The hook computes its base per ref as today (remote SHA; the merge-base for a new ref or a remote SHA missing locally). For each ref with a missing pass it prints `make pre-push-checks TIP=<tip>` when its base equals the default base of that tip, else `make pre-push-checks TIP=<tip> BASE=<base>`. Each distinct command is printed once.
- `--run` records the pass itself (`devstate_record_pass`) for every check whose runner exits 0. `windows-test.sh` and `verify-linux.sh` also record their own; recording twice is harmless.
- The first failing check ends `--run` (as the hook did). Issue #55 minor 3 is not decided here.

**Output contract (the selftest greps these; `<tip>` and `<base>` are full SHAs):**

| Situation | Stream | Text |
| --- | --- | --- |
| hook, pass present | stdout | `pre-push: <check> at <tip>: pass recorded` |
| hook, pass missing | stderr | `pre-push: <check> at <tip>: no pass recorded (<reason>)` |
| hook, after all misses | stderr | `pre-push: run the checks, then push again:` then one line per command: two spaces, `make pre-push-checks TIP=<tip>` or `make pre-push-checks TIP=<tip> BASE=<base>` |
| hook or run, nothing selected | stdout | `pre-push: no check selected` |
| run, selected | stdout | `pre-push: <check> selected for <tip>: <reason>` |
| run, pass present | stdout | `pre-push: <check> at <tip>: already passed` |
| run, runner exit 0 | stdout | `pre-push: <check> passed at <tip>` |
| run, runner exit N | stderr | `pre-push: FAILED: <check> at <tip> (exit N); logs: <logdir>` |
| run, gates-selftest exit 142 | stderr | also `pre-push: gates-selftest hit its <S> s bound; a killed run leaves a worktree and maybe a container: git worktree prune; docker rm -f agentmesh-ci-sim-selftest` |
| run, TIP or BASE not a commit (exit 2) | stderr | `pre-push: TIP '<arg>' is not a commit` or `pre-push: BASE '<arg>' is not a commit` |
| run, lock held by a live PID | stderr | `pre-push: gates-selftest is already running (PID <n>); wait for it` |
| run, lock directory without a readable PID | stderr | `pre-push: <dir> holds no PID (a run is starting, or a killed run left it); remove the directory if no run is active` |
| run, lock of a dead PID | stdout | `pre-push: clearing the stale gates-selftest lock of dead PID <n>` |

**gates-selftest under `--run`:**
- Command: `perl -e 'alarm shift; exec @ARGV' "$GATES_TIMEOUT" bash "$runner" "$tip" </dev/null >"$logdir/run.log" 2>&1`, with and without the runner seam (today the seam skips the alarm). Then `tail -n 5 "$logdir/run.log"`.
- `GATES_TIMEOUT=${AGENTMESH_PREPUSH_GATES_TIMEOUT:-5400}`; empty or a non-digit is exit 2 (`pre-push: AGENTMESH_PREPUSH_GATES_TIMEOUT must be a whole number, got '<v>'`), checked before any runner starts.
- Lock: the directory `<state>/gates-selftest.lock.d` made with `mkdir` (atomic), holding the file `pid`. Taken just before the gates-selftest runner starts, removed by an EXIT trap only when its `pid` is this process's. The lock is global, not per commit, because the selftest uses one fixed container name and port.
- The two other runners keep their own per-commit locks; `--run` adds none.

**State (Definition of Done D), to copy into the script header:**
- Second run of a passed tip: every check prints `already passed`; nothing runs. To force a rerun, run the runner itself (`make windows-test COMMIT=<sha>`, `make verify-linux COMMIT=<sha>`) or delete `passes/<check>/<sha>`.
- Overlap: `windows-test` and `verify-linux` refuse a second run of one commit (exit 2, which `--run` reports as FAILED); `gates-selftest` is refused by the lock above.
- Leftovers: a failed check leaves no pass. A killed `--run` leaves the lock directory with a dead PID, which the next run clears. Two runs that both find a dead PID both remove the directory; `mkdir` lets one through and the other is refused. A `gates-selftest` killed by the bound leaves what its own header names; the message above gives the two commands.
- The hook writes nothing.

- [ ] **Step 1: Rewrite part 2 of `scripts/pre-push-selftest.sh` first (failing tests).** Keep part 1, the `--hooks-check` cases and the option cases. Add `make` to the tool check. Changes to the fixture and helpers:
  - The fake runner also prints `fake <check> ran <tip>` and, when `PP_SLEEP_<check with underscores>` is set, ends with `exec sleep "$value"` after it has logged its call (so the alarm kills the sleep itself).
  - `setup_hook NAME` gives each case a fresh state directory; a case that says "again" reuses the state of the case before it.
  - `run_hook` stays; add `run_run [VAR=VALUE]... -- [ARG]...` (runs `bash "$SCRIPT" --run ARG...` in `$HREPO` with the same environment as `run_hook`), `expect_line TEXT` (`grep -qxF`), `expect_no_out TEXT`, `expect_ordered_calls LINE...` (the calls file equals the lines in order, unsorted).
  - Every hook case asserts `expect_no_calls`.

  Hook cases (fixture: `C0`, `origin/main` at `C1`, branch `feat` at `TIPW`, `TIPB`, `TIPG`, as today):

  | Case | stdin | Exit | Asserts |
  | --- | --- | --- | --- |
  | `deletion`, `tag-push`, `zero-stdin-lines`, `nothing-selected`, `malformed-line`, `unknown-local-sha`, `new-branch-without-origin-main` | as today | as today | as today |
  | `extra-field` | `refs/heads/feat $TIPW refs/heads/feat $C0 junk` | 1 | output has `malformed` |
  | `new-branch` | `refs/heads/feat $TIPW refs/heads/feat $ZERO` | 1 | `merge-base with origin/main ($C0)`; `windows-test at $TIPW: no pass recorded`; line `  make pre-push-checks TIP=$TIPW` |
  | `unknown-remote-sha` | remote SHA `1234567890123456789012345678901234567890` | 1 | `not present locally`; line `  make pre-push-checks TIP=$TIPW` |
  | `remote-sha-is-default-base` | `refs/heads/feat $TIPW refs/heads/feat $C0` | 1 | line `  make pre-push-checks TIP=$TIPW`; no `BASE=` anywhere |
  | `existing-branch-uses-remote-sha` | `refs/heads/feat $TIPB refs/heads/feat $TIPW` | 1 | misses for `windows-test` and `verify-linux` at `$TIPB`; line `  make pre-push-checks TIP=$TIPB BASE=$TIPW` |
  | `existing-branch-without-origin-main` | `refs/heads/feat $TIPW refs/heads/feat $C0`, `origin/main` deleted for the case | 1 | line `  make pre-push-checks TIP=$TIPW BASE=$C0` |
  | `two-refs-same-tip` | two lines, tip `$TIPW`, remote SHA `$C0` | 1 | the command line appears exactly once (`grep -c`) |
  | `two-tips` | `$TIPW` and `$TIPB`, remote SHA `$C0` | 1 | both command lines, no `BASE=` |
  | `all-recorded` | `$TIPW` over `$C0`, pass file `passes/windows-test/$TIPW` made first | 0 | `windows-test at $TIPW: pass recorded`; no `make pre-push-checks` |
  | `partly-recorded` | `$TIPB` over `$C0`, only the windows-test pass made | 1 | `verify-linux at $TIPB: no pass recorded`; no `windows-test at $TIPB: no pass recorded` |

  `--run` cases:

  | Case | Arguments and environment | Exit | Asserts |
  | --- | --- | --- | --- |
  | `run-default-tip` | none (`HEAD` is `$TIPG`) | 0 | ordered calls `windows-test $TIPG`, `verify-linux $TIPG`, `gates-selftest $TIPG`; three pass files; `logs/gates-selftest/$TIPG/run.log` holds `fake gates-selftest ran $TIPG`; no `gates-selftest.lock.d` afterwards |
  | `run-already-passed` | the same run again, in the state directory of `run-default-tip` | 0 | no calls; `already passed` |
  | `run-explicit-base` | `$TIPG $TIPB` | 0 | calls exactly `gates-selftest $TIPG` |
  | `run-nothing-selected` | `$C0 $C0` | 0 | no calls; `no check selected` |
  | `run-tip-on-origin-main` | `$C1` | 0 | no calls; `no check selected` |
  | `run-failing-runner` | `$TIPB`, `PP_RC_windows_test=1` | 1 | calls exactly `windows-test $TIPB`; `FAILED: windows-test at $TIPB (exit 1); logs: $STATE/logs/windows-test/$TIPB`; no pass file |
  | `run-failing-gates-leaves-no-pass` | `$TIPG $TIPB`, `PP_RC_gates_selftest=1` | 1 | `$STATE/logs/gates-selftest/$TIPG`; no pass file; no lock directory |
  | `run-gates-timeout` | `$TIPG $TIPB`, `AGENTMESH_PREPUSH_GATES_TIMEOUT=1`, `PP_SLEEP_gates_selftest=20` | 1 | `(exit 142)`; `git worktree prune`; `docker rm -f agentmesh-ci-sim-selftest`; no pass file; the case took under 10 s (`SECONDS`) |
  | `run-bad-timeout` | `$TIPG $TIPB`, `AGENTMESH_PREPUSH_GATES_TIMEOUT=abc` | 2 | `must be a whole number`; no calls |
  | `run-lock-live` | `$TIPG $TIPB`; `gates-selftest.lock.d/pid` holds the selftest's own `$$` | 1 | `already running (PID $$)`; no calls; the directory is still there |
  | `run-lock-stale` | `$TIPG $TIPB`; `pid` holds the PID of a process that has exited | 0 | `stale`; calls `gates-selftest $TIPG`; no lock directory afterwards |
  | `run-lock-no-pid` | `$TIPG $TIPB`; the directory exists and is empty | 1 | the directory's path in the output; no calls |
  | `run-without-origin-main` | `$TIPW`, `origin/main` deleted for the case | 1 | output has `BASE=`; no calls. Then `$TIPW $C0`: exit 0, calls `windows-test $TIPW` |
  | `run-bad-tip`, `run-bad-base`, `run-three-arguments` | `nope`; `$TIPW nope`; `$TIPW $C0 extra` | 2 | `TIP 'nope' is not a commit`; `BASE 'nope' is not a commit`; `usage: pre-push.sh --run`; no calls in each |
  | `round-trip-default-base` | hook with `$TIPB` over `$C0` (exit 1); take each printed line with `sed -n 's/^  make pre-push-checks //p'`, split it into `TIP=` and `BASE=`, call `run_run` with those values; hook again | 1, 0, 0 | the second hook run makes no call and prints no `make pre-push-checks` |
  | `round-trip-explicit-base` | the same with `refs/heads/feat $TIPB refs/heads/feat $TIPW` | 1, 0, 0 | the same; the printed line carried `BASE=$TIPW` |
  | `make-target-maps-to-run` | `env -u MAKEFLAGS -u MAKELEVEL -u TIP -u BASE make -n -C "$ROOT" pre-push-checks TIP=aaa BASE=bbb`, then the same without the two variables (the selftest runs inside `make verify`, so it must not inherit that make's flags) | 0 | output has `bash scripts/pre-push.sh --run aaa bbb`, then `bash scripts/pre-push.sh --run HEAD` |

- [ ] **Step 2: Run the selftest and see the new cases fail**

Run: `make pre-push-selftest`
Expected: exit 1; part 1 rows pass; the failed list names the new hook cases (runners were called, exit 0 where 1 is wanted) and every `run-` case (today `--run` is `unknown option '--run'`, exit 2, so the cases that expect exit 2 fail on their message assertion).

- [ ] **Step 3: Implement in `scripts/pre-push.sh`.**
  - `default_base TIP`: prints `git merge-base TIP origin/main`, returns 1 when there is none.
  - `main_hook`: builds the plan as today but keeps the base per line; for each distinct tip and check in `CHECKS` order prints the pass or the miss; after the loop prints the command block and exits 1 when any pass is missing. Remove every runner call from this path.
  - `main_run TIP [BASE]`: validates the timeout, resolves both commits (exit 2), derives the base, selects, and per check in `CHECKS` order skips a recorded pass or calls `run_check`.
  - `run_check CHECK TIP`: as today, plus the alarm under the seam, the lock around gates-selftest, the bound message for exit 142, and `devstate_record_pass` for every check.
  - Dispatch: `--run` takes zero, one or two arguments; anything else is `usage: pre-push.sh --run [TIP [BASE]]`, exit 2.
  - Rewrite the header: the four invocations, the base rule, the selection semantics above, the path rules (unchanged text), the exit codes per mode, the seams and the State paragraph.

- [ ] **Step 4: Add the target to `Makefile`.** Add `pre-push-checks` to `.PHONY`, and beside `pre-push-selftest`:

```make
TIP ?= HEAD
BASE ?=
pre-push-checks: ## Run and record every check a push of TIP (default HEAD) selects: windows-test, verify-linux, gates-selftest by changed path since BASE (default: the merge-base with origin/main). The pre-push hook only verifies these records (issue #57)
	bash scripts/pre-push.sh --run $(TIP) $(BASE)
```

  Change the `pre-push-selftest` help text to `scripts/pre-push.sh: the path-rule table, the hook on stdin and --run with fake runners`.

- [ ] **Step 5: Run the selftest and lint**

Run: `make pre-push-selftest && shellcheck -x scripts/pre-push.sh scripts/pre-push-selftest.sh scripts/lib/devstate.sh`
Expected: `failed: 0`, no shellcheck output. Run it a second time to confirm it leaves nothing behind that changes the result.

- [ ] **Step 6: Try the real target without running a slow check**

Run: `make pre-push-checks TIP=origin/main`
Expected: `pre-push: no check selected`, exit 0 (the merge-base of `origin/main` with itself is the tip).

Run: `printf 'refs/heads/main %s refs/heads/main %s\n' "$(git rev-parse HEAD)" "$(git rev-parse origin/main)" | bash scripts/pre-push.sh origin x; echo "exit $?"`
Expected: either `no check selected` and `exit 0`, or miss lines, one `make pre-push-checks TIP=<HEAD sha>` line and `exit 1`. No runner starts in either case.

- [ ] **Step 7: Update the docs.**
  - `scripts/lib/devstate.sh` header: add `gates-selftest.lock.d/pid   PID of a running make pre-push-checks gates-selftest step` to the layout list.
  - `docs/windows-test.md`: replace the sentence that starts "It is not part of `make verify`." with: "It is not part of `make verify`. `make pre-push-checks` runs it when the commits to push touch the Windows path set, and `release/release.sh`'s preflight runs it. The pre-push hook starts no VM: it checks that the pushed commit has a recorded pass and, when it has none, prints the `make pre-push-checks TIP=<sha>` command to run first (GitHub closes the connection of a push that waits on a long hook)."
  - `docs/adr/0020-local-ci.md`: end the issue #57 bullet with "Built <date of this task's commit>." Add a section "## Plan rulings of the 2026-11-21 follow-ups (not Eric's; he may overrule)" with one bullet each for: the `BASE` parameter and its default; the hook printing `BASE=` only when its base differs; `--run` recording every pass; the global gates-selftest lock; the `AGENTMESH_PREPUSH_GATES_TIMEOUT` seam; the bound message naming the cleanup commands (issue #51 item 2); the first failure ending the run. Replace the Consequences bullet that starts "The done rule stays" with: "The done rule: `make verify` passes locally on the final commit, and `make pre-push-checks` has recorded a pass of every check the push selects, which the pre-push hook verifies."
  - `CLAUDE.md`, Commands: rewrite the pre-push bullet to say the hook runs nothing, verifies the pass records of the checks a push selects, and on a miss prints `make pre-push-checks TIP=<sha>` and exits 1; add `make pre-push-checks [TIP=x] [BASE=x]` (base: the merge-base with `origin/main`; gates-selftest bounded at 5400 s; `git push --no-verify` still bypasses). In the Done gate bullet change "the pre-push hook (...) passed for the pushed commit" to "`make pre-push-checks` recorded every check the push selects (the pre-push hook verifies the records)". Keep both edits to the length of the lines they replace.

- [ ] **Step 8: Done gate**

Run: `make verify >"$TMPDIR/verify-t2.log" 2>&1; echo "exit $?"; tail -n 3 "$TMPDIR/verify-t2.log"`
Expected: `exit 0`, `verify: OK`.

- [ ] **Step 9: Commit**

```bash
git add scripts/pre-push.sh scripts/pre-push-selftest.sh scripts/lib/devstate.sh Makefile docs/windows-test.md docs/adr/0020-local-ci.md CLAUDE.md
git commit -m "feat(ci): make pre-push-checks runs and records the selected checks; the hook only verifies the records (issue #57)"
```

---

### Task 3: The three harness selftests run in `make verify` (issue #55 item 1)

**Files:**
- Modify: `Makefile` (the `verify` recipe and four help texts)
- Modify: `docs/adr/0020-local-ci.md`, `docs/windows-test.md`, `CLAUDE.md`

**Interfaces:**
- Consumes: the `pre-push-selftest` of Task 2 (it must already pass).
- Produces: a `verify` recipe whose last steps before the final `echo` are, in this order after `$(MAKE) pen-check`: `$(MAKE) pre-push-selftest`, `$(MAKE) verify-linux-selftest`, `$(MAKE) windows-test-selftest`. Task 4 inserts its line between `pen-check` and these.

The steps go at the end so that the two `make verify` runs inside `check-gates-selftest.sh` (blocks 5 and 6, which fail at the conformance suites and at the build) do not pay for them.

- [ ] **Step 1: Show the gap**

Run: `make -n verify | grep -c -E 'scripts/(pre-push|verify-linux|windows-test)-selftest\.sh'`
Expected: `0`.

- [ ] **Step 2: Add the three lines** to the `verify` recipe as described under Interfaces. Extend the `verify` help text with ", the three local CI harness selftests". Add "(part of verify)" to the help text of `pre-push-selftest`, `verify-linux-selftest` and `windows-test-selftest`.

- [ ] **Step 3: Show the steps are in**

Run: `make -n verify | grep -c -E 'scripts/(pre-push|verify-linux|windows-test)-selftest\.sh'`
Expected: `3`.

- [ ] **Step 4: Prove a failing selftest fails the gate.** Without committing, add the row `mutation | docs/guide.md | windows-test` to `scripts/testdata/pre-push/rows.txt`, then:

Run: `make pre-push-selftest verify-linux-selftest windows-test-selftest >"$TMPDIR/t3-mut.log" 2>&1; echo "exit $?"; grep -E '^cases:' "$TMPDIR/t3-mut.log"`
Expected: a non-zero exit and `cases: N passed: N-1 failed: 1`. Then `git checkout -- scripts/testdata/pre-push/rows.txt` and confirm `git status --short` shows only the Makefile.

- [ ] **Step 5: Prove the selftests pass from a worktree.** `release/release.sh`'s preflight runs `make -C $SRC verify` in a throwaway worktree of the tag, so the three selftests now run there too. (On dd33723 they passed that way: 61, 11 and 18 cases.) Commit nothing; save this as a script file in your scratch directory and run it with `bash` after committing Task 2:

```bash
#!/usr/bin/env bash
set -euo pipefail
ROOT=$(git rev-parse --show-toplevel)
WT=$(mktemp -d "${TMPDIR:-/tmp}/t3-wt.XXXXXX")
trap 'git -C "$ROOT" worktree remove --force "$WT/src" >/dev/null 2>&1 || true; git -C "$ROOT" worktree prune; rm -rf "$WT"' EXIT
git -C "$ROOT" worktree add -q --detach "$WT/src" HEAD
for t in pre-push-selftest verify-linux-selftest windows-test-selftest; do
  rc=0; make -C "$WT/src" "$t" >"$WT/$t.log" 2>&1 || rc=$?
  echo "$t: exit $rc: $(grep -E '^cases:' "$WT/$t.log" || tail -n 2 "$WT/$t.log")"
done
```

Expected: three lines, each `exit 0` and `failed: 0`; `git worktree list` shows one worktree afterwards.

- [ ] **Step 6: Update the docs.**
  - `docs/adr/0020-local-ci.md`: end the issue #55 bullet with "Built <date of this task's commit>." Replace the last Consequences bullet with "The three harness selftests (`windows-test-selftest`, `verify-linux-selftest`, `pre-push-selftest`) run in `make verify` (issue #55 item 1; about 45 s)."
  - `docs/windows-test.md`, section "Tests": add "It is part of `make verify`." after the first sentence.
  - `CLAUDE.md`, Done gate bullet: add "the three harness selftests (`pre-push-selftest`, `verify-linux-selftest`, `windows-test-selftest`)" to the list, after `pen-check`.

- [ ] **Step 7: Done gate**

Run: `make verify >"$TMPDIR/verify-t3.log" 2>&1; echo "exit $?"; grep -E '^cases:' "$TMPDIR/verify-t3.log"; tail -n 1 "$TMPDIR/verify-t3.log"`
Expected: `exit 0`, three `cases:` lines each with `failed: 0`, `verify: OK`.

- [ ] **Step 8: Commit**

```bash
git add Makefile docs/adr/0020-local-ci.md docs/windows-test.md CLAUDE.md
git commit -m "ci: make verify runs the pre-push, verify-linux and windows-test selftests (issue #55 item 1)"
```

---

### Task 4: `vet-cross` runs in `make verify` (issue #51 item 6)

**Files:**
- Modify: `Makefile` (the `verify` recipe, the `verify` and `vet-cross` help texts)
- Modify: `docs/adr/0020-local-ci.md`, `CLAUDE.md`, `docs/release.md`, `.github/workflows/ci.yml` (one comment)

**Interfaces:**
- Consumes: Task 3's recipe order.
- Produces: `$(MAKE) vet-cross` in the `verify` recipe, directly after `$(MAKE) pen-check` and before `$(MAKE) pre-push-selftest`. Task 5 relies on it: its Windows-only Go files are type-checked and linted for `GOOS=windows` by `make verify`.

`release-check` keeps its own `$(MAKE) vet-cross` line: Eric decided to add it to `verify`, not to move it.

- [ ] **Step 1: Show the gap**

Run: `make -n verify | grep -c 'GOOS=windows GOARCH=arm64 go vet'`
Expected: `0`.

- [ ] **Step 2: Add the line** as described under Interfaces. Extend the `verify` help text with ", cross-platform vet (vet-cross)". Change the `vet-cross` help text to end with "(part of verify and of release-check)".

- [ ] **Step 3: Prove the gate fires.** Without committing, create `internal/version/zz_probe_windows.go`:

```go
package version

var _ int = "not an int"
```

Run: `make vet >/dev/null 2>&1; echo "vet exit $?"; make vet-cross >"$TMPDIR/t4-mut.log" 2>&1; echo "vet-cross exit $?"`
Expected: `vet exit 0` (the host build does not see the file), `vet-cross exit 2`, and the log names `zz_probe_windows.go`. Then `rm internal/version/zz_probe_windows.go` and confirm `git status --short` shows only the Makefile.

- [ ] **Step 4: Show the step is in**

Run: `make -n verify | grep -c 'GOOS=windows GOARCH=arm64 go vet'`
Expected: `1`.

- [ ] **Step 5: Update the docs.**
  - `docs/adr/0020-local-ci.md`: end the issue #51 item 6 bullet with "Built <date of this task's commit> (`release-check` keeps its own run)."
  - `CLAUDE.md`, Done gate bullet: add "`vet-cross`" to the list after `pen-check`.
  - `docs/release.md`, the `make release-check` paragraph: change "and `make vet-cross`" to "and `make vet-cross` (which `make verify` also runs)".
  - `.github/workflows/ci.yml`: the `signing-key-tags` comment says "(not part of make verify)"; change it to "(the tagged tests are not part of make verify; vet-tags is, through vet-cross)". Run `actionlint .github/workflows/ci.yml` and expect no output.

- [ ] **Step 6: Done gate**

Run: `make verify >"$TMPDIR/verify-t4.log" 2>&1; echo "exit $?"; grep -c '^vet-tags: ok' "$TMPDIR/verify-t4.log"; tail -n 1 "$TMPDIR/verify-t4.log"`
Expected: `exit 0`, `1`, `verify: OK`.

- [ ] **Step 7: Commit**

```bash
git add Makefile docs/adr/0020-local-ci.md CLAUDE.md docs/release.md .github/workflows/ci.yml
git commit -m "ci: make verify runs vet-cross (issue #51 item 6)"
```

---

### Task 5: `internal/atomicfile`; six packages write through it (issue #56 option A)

**Files:**
- Create: `internal/atomicfile/atomicfile.go`, `internal/atomicfile/retry_windows.go`, `internal/atomicfile/retry_other.go`
- Test: `internal/atomicfile/atomicfile_test.go`, `internal/atomicfile/atomicfile_windows_test.go`
- Modify: `internal/auth/keys/file.go`, `internal/profile/config.go` (the tail of `Save`), `internal/repoconfig/repoconfig.go` (`Write`), `internal/pki/rootca/state.go` (`writeFileAtomic`), `internal/sessionstate/state.go` (`writeLocked`, `writeAtomic`, `renameOver`, the package comment), `internal/trust/store.go` (`writeFile`, the package comment)
- Modify: `scripts/m5-exit-checks.sh`, `scripts/m7-exit-checks.sh`, `scripts/check-gates-selftest.sh`
- Create: `docs/adr/0021-atomic-file-replacement.md`; Modify: `docs/adr/README.md`, `CLAUDE.md`

**Interfaces:**
- Consumes: Task 4 (`vet-cross` in `verify`).
- Produces:

```go
// Package atomicfile replaces a file through a temporary file in the same
// directory. It imports the standard library only (ADR 0021).
package atomicfile

// Write replaces path with data: it creates "<path>.tmp-<16 lowercase hex>"
// (O_CREATE|O_EXCL|O_WRONLY, 0600), sets perm with Chmod (errors.ErrUnsupported
// is ignored), writes, syncs, closes and renames over path. On Windows a rename
// refused with ERROR_ACCESS_DENIED (5) or ERROR_SHARING_VIOLATION (32) is tried
// again up to 5 times, after 10, 20, 30, 40 and 50 ms (150 ms in all). The
// temporary file is removed on every error. The error is the failing call's
// own (*fs.PathError or *os.LinkError), unwrapped: callers add their prefix.
// The directory must exist.
func Write(path string, data []byte, perm fs.FileMode) error
```

  Unexported seams in `atomicfile.go`, for the tests of this package only: `var rename = os.Rename`, `var sleep = time.Sleep`, `var retryable = isRetryable`. `isRetryable(err error) bool` is defined in `retry_windows.go` (true when `errors.As` finds a `syscall.Errno` equal to `syscall.ERROR_ACCESS_DENIED` or to the package constant `errorSharingViolation syscall.Errno = 32`; package `syscall` exports no name for 32) and in `retry_other.go` (`//go:build !windows`, always false).

**Plan rulings (to record in ADR 0021; Eric decided the package, its leaf status, the retry and the six sites):**
- One temp-name scheme for all six sites: the one `keys.WriteFile` has today, because `internal/credential/store.go` skips leftovers by the pattern `\.tmp-[0-9a-f]{16}$`. `sessionstate.List` (suffix `.json`) and the trust store's `leaf-*.crl` glob do not match the new names either.
- The retry bound stays 5 retries and 150 ms: `internal/sessionstate` chose it to fit the hooks' 500 ms budget.
- The retry narrows. Today `internal/trust` retries any rename error on every platform and `internal/sessionstate` any rename error on Windows. After this task both retry only on Windows and only for errors 5 and 32.
- `profile`, `repoconfig`, `auth/keys` and `pki/rootca` gain the retry. Through `keys.WriteFile` so do the credential files and both bearer caches of `internal/credential`.
- Modes are unchanged: 0644 for `.local/agentmesh.json`, 0600 for the five others.
- `keys.WriteFile` errors become `keys: write <path>: <cause>` (they named the step before; no test or caller reads the step).
- `keyprovider.CreateKeyFile` and `rootca.createKeyFile` are not moved: they create exclusively with `os.Link` and never replace.

- [ ] **Step 1: Write the portable tests** in `internal/atomicfile/atomicfile_test.go` (package `atomicfile`; a helper `swap(t, &seam, value)` restores a seam with `t.Cleanup`; a helper `temps(t, dir)` lists entries whose name contains `.tmp-`):

  | Test | Setup | Asserts |
  | --- | --- | --- |
  | `TestWriteCreatesAndReplaces` | `Write` "one" then "two" to `f` with 0600 | content is "two"; one directory entry; off Windows the mode is 0600 |
  | `TestWriteSetsMode` | `Write` with 0644 (skip on Windows) | mode is 0644 |
  | `TestWriteTempName` | `rename` seam records its `from` and calls `os.Rename` | `filepath.Dir(from)` is the target's directory; `filepath.Base(from)` matches `^f\.json\.tmp-[0-9a-f]{16}$` for target `f.json` |
  | `TestWriteRetriesRenameThenSucceeds` | `retryable` always true; `rename` fails 3 times with a sentinel, then calls `os.Rename`; `sleep` records | 4 rename calls; sleeps are exactly 10, 20, 30 ms; content written; no temp |
  | `TestWriteGivesUpAfterFiveRetries` | an old file "old"; `retryable` always true; `rename` always fails with a sentinel | 6 rename calls; sleeps are exactly 10, 20, 30, 40, 50 ms; `errors.Is(err, sentinel)`; content still "old"; no temp |
  | `TestWriteDoesNotRetryOtherErrors` | `retryable` always false; `rename` fails | 1 rename call; no sleep; no temp |
  | `TestWriteMissingDirectory` | target in a directory that does not exist | `errors.Is(err, fs.ErrNotExist)` |
  | `TestWriteOverNonEmptyDirectory` | the target is a directory with a child | an error; no temp; the child is still there |
  | `TestRetryableOffWindows` | skip on Windows | `isRetryable` is false for `&os.LinkError{Err: syscall.EACCES}` and for `nil` |
  | `TestImportsStandardLibraryOnly` | parse every `.go` file of the package directory with `go/parser` (`parser.ImportsOnly`), whatever its build constraint | at least 5 files parsed, `retry_windows.go` among them; the first path element of every import has no dot |

- [ ] **Step 2: Write the Windows tests** in `internal/atomicfile/atomicfile_windows_test.go` (the file name is its build constraint; they run only in `make windows-test`):

  | Test | Setup | Asserts |
  | --- | --- | --- |
  | `TestRetryableErrnos` | none | true for `&os.LinkError{Err: syscall.ERROR_ACCESS_DENIED}` and for `&os.LinkError{Err: syscall.Errno(32)}`; false for `syscall.ERROR_FILE_NOT_FOUND` and for `errors.New("x")` |
  | `TestWriteWhileReaderHoldsFileBriefly` | `Write` "one"; `os.Open` the file; a goroutine closes it after 40 ms; `Write` "two" | no error; content "two"; no temp |
  | `TestWriteFailsWhileReaderHoldsFile` | `Write` "one"; `os.Open` the file and keep it open until the test ends; `Write` "two" | an error for which `isRetryable` is true; the call took at least 140 ms and under 2 s; content still "one"; no temp |

- [ ] **Step 3: Run and see them fail**

Run: `go test ./internal/atomicfile/ 2>&1 | tail -n 5`
Expected: a build failure (`undefined: Write`, `undefined: rename`).

Run: `GOOS=windows go vet ./internal/atomicfile/ 2>&1 | tail -n 3`
Expected: the same kind of failure for the Windows file.

- [ ] **Step 4: Implement the package** to the Interfaces block (three files).

- [ ] **Step 5: Run the package's tests and the cross checks**

Run: `go test -count=1 ./internal/atomicfile/ && GOOS=windows go vet ./internal/atomicfile/ && GOOS=linux go vet ./internal/atomicfile/ && go list -deps -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./internal/atomicfile/ | grep -v '^$'`
Expected: `ok`, no vet output, and the last command prints only `github.com/ericfitz/agentmesh/internal/atomicfile`.

- [ ] **Step 6: Allow the leaf in the import rules** (before the callers, so the rules never fail on a committed tree).
  - `scripts/m5-exit-checks.sh`: `check_allowlist './internal/auth/...' "$MOD/internal/auth" "$MOD/internal/atomicfile" github.com/go-jose/go-jose/v4`; add `internal/atomicfile` to the header's sentence about `./internal/auth/...`.
  - `scripts/m7-exit-checks.sh`: add `"$MOD/internal/atomicfile"` to both `keyprovider-leaf` lines (the allowlist is transitive and `internal/keyprovider` imports `internal/auth/keys`), to the `pki-leaf` line of `./internal/pki/rootca` and to the `trust-leaf` line. Leave the `pki-leaf` line of `./internal/pki` as it is. Update the header's rule descriptions, and its sentence about the selftest: every probe trips exactly one rule, except the `internal/atomicfile` probe, which trips exactly `keyprovider-leaf`, `pki-leaf` and `trust-leaf`.
  - The m4, m6, m8 and m10 scripts need no change: they forbid named packages or list modules, and `internal/atomicfile` adds no module. Step 9 proves it.

- [ ] **Step 7: Move the six sites.** Each keeps its exported behavior, its mode and its own error prefix:

  | Site | After |
  | --- | --- |
  | `keys.WriteFile(path, pem)` | `atomicfile.Write(path, pem, 0o600)`, error wrapped as `keys: write %s: %w` |
  | `profile.(*Config).Save` | after `os.MkdirAll(dir, 0o700)`: `return atomicfile.Write(c.Path, append(body, '\n'), 0o600)` |
  | `repoconfig.Write` | `atomicfile.Write(p, append(body, '\n'), 0o644)`, then the same return value as today |
  | `rootca.writeFileAtomic(path, data)` | keeps its name and callers; body is `atomicfile.Write(path, data, 0o600)` wrapped as `rootca: write %s: %w` |
  | `sessionstate.writeLocked` | calls `atomicfile.Write(path(dataDir, f.Session), append(data, '\n'), 0o600)`; delete `writeAtomic` and `renameOver`; move the sentence about the hooks' 500 ms budget into a comment at the call |
  | `trust.Store.writeFile(name, data)` | `atomicfile.Write(s.path(name), data, 0o600)` wrapped as `trust: write %s: %w` |

  Remove the imports each file no longer uses. Update the package comments of `internal/sessionstate` and `internal/trust` (each lists what the package imports) and the comment of `keys.WriteFile`. Leave `internal/credential/store.go` alone: its `tempName` comment and pattern stay true.

- [ ] **Step 8: Run the tests of every touched package and its direct callers**

Run: `go test -count=1 ./internal/atomicfile/ ./internal/auth/... ./internal/profile/ ./internal/repoconfig/ ./internal/pki/... ./internal/sessionstate/ ./internal/trust/ ./internal/credential/ ./internal/keyprovider/... 2>&1 | tail -n 15`
Expected: every line starts with `ok`.

Run: `rg -n 'os\.Rename' --glob '*.go' --glob '!*_test.go' .`
Expected: hits in `internal/atomicfile/atomicfile.go` only (the `var rename = os.Rename` seam and its comments). The comments in `internal/pki/rootca/state.go` and the package comment of `internal/trust` say "os.Rename" today: reword them to name `atomicfile.Write`.

- [ ] **Step 9: Run the import rules**

Run: `for s in m4 m5 m6 m7 m8 m10; do bash "scripts/$s-exit-checks.sh" --deps-only | tail -n 1; done`
Expected: `deps_ok=1` from m4, m5, m6, m7 and m8, and `modules=13` from m10.

- [ ] **Step 10: Add two probes to `scripts/check-gates-selftest.sh`.** The existing probes still hold (each imports `internal/oidctest` or `internal/filelock` into a constrained package and trips one rule). What the allowlist entries add is a new way in: a dependency that `internal/atomicfile` itself grows must still trip the rules of the packages above it.
  - Block 16 (`block_m5_deps_rule_fires`), one line: `deps_probe "$label" internal/atomicfile/probe_m5.go "$m/internal/oidctest" "deps_violation=$m/internal/auth/keys imports $m/internal/oidctest" m5-exit-checks.sh`.
  - A new helper beside `m7_probe`: `m7_probe_rules LABEL FILE IMPORT RULE...` writes the probe file, runs `m7-exit-checks.sh --deps-only`, requires exit 1 and requires that the sorted, distinct `[rule NAME]` tags of the `deps_violation=` lines equal the sorted RULE list exactly; then removes the file.
  - Block 41 (`block_trust_gates_fire`), after the three `m7_probe` lines: `m7_probe_rules "$label" internal/atomicfile/probe_m7.go "$m/internal/oidctest" keyprovider-leaf pki-leaf trust-leaf`.
  - Update the comment above block 41 and the header comment of `m7_probe`.

- [ ] **Step 11: Prove both probes by hand** (the full selftest takes about an hour and runs in "Completion"). Save this as a script file in your scratch directory and run it with `bash`; it puts a probe file into the tree and its EXIT trap removes it:

```bash
#!/usr/bin/env bash
set -euo pipefail
ROOT=$(git rev-parse --show-toplevel)
OUT=$(mktemp -d "${TMPDIR:-/tmp}/t5-probe.XXXXXX")
PROBE=$ROOT/internal/atomicfile/zz_probe.go
trap 'rm -f "$PROBE"' EXIT
printf 'package atomicfile\n\nimport _ "github.com/ericfitz/agentmesh/internal/oidctest"\n' >"$PROBE"
rc=0; bash "$ROOT/scripts/m5-exit-checks.sh" --deps-only >"$OUT/m5.log" 2>&1 || rc=$?; echo "m5 exit $rc"
rc=0; bash "$ROOT/scripts/m7-exit-checks.sh" --deps-only >"$OUT/m7.log" 2>&1 || rc=$?; echo "m7 exit $rc"
grep -c 'internal/auth/keys imports github.com/ericfitz/agentmesh/internal/oidctest' "$OUT/m5.log"
grep -o '\[rule [a-z-]*\]' "$OUT/m7.log" | sort -u
```

Expected: `m5 exit 1`, `m7 exit 1`, `1`, and exactly the three lines `[rule keyprovider-leaf]`, `[rule pki-leaf]`, `[rule trust-leaf]`. Then `git status --short` must not list `zz_probe.go`. (A throwaway worktree with a stand-in package gave this result on dd33723 when this plan was written.)

- [ ] **Step 12: Write ADR 0021 and update the index and `CLAUDE.md`.**
  - `docs/adr/0021-atomic-file-replacement.md`, in the form of ADR 0020: Status "Accepted (Eric, 2026-11-20, issue #56, option A)"; Context (the Windows rename over an open file, f0414d9 and dace31e, the four sites without a retry, the leaf rules that barred a shared helper); "Decision (Eric, 2026-11-20, human-made)" with the text of his issue comment; "Plan rulings (not Eric's; he may overrule)" with the seven rulings above; Consequences (the allowlist entries by rule name, the two selftest probes, what is not moved: the two `os.Link` creators and the plain `os.WriteFile` calls in `internal/cli/install.go`, `internal/cli/init.go` and `internal/server/cmd/ca.go`; the reader side of issue #56 is open).
  - `docs/adr/README.md`: the row `| [0021](0021-atomic-file-replacement.md) | Atomic file replacement | Accepted (Eric, 2026-11-20); plan rulings pending his review |`.
  - `CLAUDE.md`, Design: one bullet for `internal/atomicfile` (what it is, `Write(path, data, perm)`, the temp name, the Windows retry, the six callers, ADR 0021). In the Milestone 7 bullet add `internal/atomicfile` to what `pki-leaf` allows for `internal/pki/rootca` and to what `trust-leaf` allows; in the signing key provider bullet add it to the `keyprovider-leaf` list; in the `internal/auth` leaf bullet say the m5 allowlist is the standard library, `internal/auth`, `internal/atomicfile` and go-jose.

- [ ] **Step 13: Lint and done gate**

Run: `shellcheck -x scripts/m5-exit-checks.sh scripts/m7-exit-checks.sh scripts/check-gates-selftest.sh && make verify >"$TMPDIR/verify-t5.log" 2>&1; echo "exit $?"; tail -n 1 "$TMPDIR/verify-t5.log"`
Expected: `exit 0`, `verify: OK` (this run includes `GOOS=windows go vet` and `GOOS=windows golangci-lint` over the Windows files).

- [ ] **Step 14: Commit**

```bash
git add internal/atomicfile internal/auth/keys/file.go internal/profile/config.go internal/repoconfig/repoconfig.go internal/pki/rootca/state.go internal/sessionstate/state.go internal/trust/store.go scripts/m5-exit-checks.sh scripts/m7-exit-checks.sh scripts/check-gates-selftest.sh docs/adr/0021-atomic-file-replacement.md docs/adr/README.md CLAUDE.md
git commit -m "feat(atomicfile): one atomic replace with a bounded Windows rename retry; six packages write through it (issue #56)"
```

---

## Completion (after Task 5; the controller runs it, not a task implementer)

The per-task gate cannot run three things this plan changes: the Windows-only tests of `internal/atomicfile` (they run only in the VM), the two new probes of `check-gates-selftest.sh`, and the new target against real runners. One run covers all three.

- [ ] **Step 1: `make verify` on the final commit**, output to a file; expect `verify: OK`.

- [ ] **Step 2: `make pre-push-checks`** (needs the test VM, the two Keychain items and Docker; gates-selftest alone takes about an hour; start it with `run_in_background` and wait for the notification).

Expected selection, from `bash scripts/pre-push.sh --select "$(git merge-base HEAD origin/main)" HEAD`: `windows-test` (Task 5's `_windows` files and `internal/sessionstate`) and `gates-selftest` (the `verify` recipe, `scripts/m5-exit-checks.sh`, `scripts/m7-exit-checks.sh`, `scripts/check-gates-selftest.sh`). `verify-linux` is not expected. The run ends with `pre-push: gates-selftest passed at <sha>` and exit 0. In `<state>/logs/windows-test/<sha>/guest/` check that `go-test-arm64.log` and `go-test-amd64.log` show `ok` for `internal/atomicfile`; in `<state>/logs/gates-selftest/<sha>/run.log` check `selftest: ok m5-deps-rule-fires` and `selftest: ok trust-gates-fire`.

- [ ] **Step 3: Verify the hook without pushing**

Run: `printf 'refs/heads/main %s refs/heads/main %s\n' "$(git rev-parse HEAD)" "$(git rev-parse origin/main)" | bash scripts/pre-push.sh origin x; echo "exit $?"`
Expected: two `pass recorded` lines and `exit 0`.

- [ ] **Step 4: Report and stop.** Pushing `main` is Eric's or the controller's decision. After the push lands: close issues #56 and #57; comment on #51 (items 3 and 6 built, item 5 awaits the analysis approval) and on #55 (item 1 built) and leave both open for their remaining items.

## Open items (not decided by Eric; this plan does not decide them)

1. Whether `release-check` drops its own `vet-cross` now that `verify` runs it (the release preflight runs `verify`, `release-check` and `vet-tags`, so `vet-tags` runs three times per release).
2. Whether the three selftests pass on Linux: the dispatch-only `ci.yml` `verify` job will run them on `ubuntu-latest`, where they have never run.
3. The verify-linux rule has the gap item 3 closed for Windows: `*_linux.go` and `*_unix.go` do not match `_linux_test.go` or `_unix_arm64.go` (issue #55 minor 4).
4. Whether `internal/atomicfile/**` joins the windows-test path set ("rule change 6" in the analysis file).
5. The reader side of issue #56: a `Read` that opens a file during a replace can fail briefly on Windows.
6. Issue #55 minor 3: whether `make pre-push-checks` should run the remaining checks after one fails.
7. The plan rulings of Task 2 (the `BASE` parameter and its default) and Task 5 (the temp name, the narrowed retry in `internal/trust`) are recorded in ADR 0020 and ADR 0021 for Eric to confirm or overrule.
