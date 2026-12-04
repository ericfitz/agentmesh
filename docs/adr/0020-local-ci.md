# ADR 0020: Local CI

Status: Accepted (Eric, 2026-11-15; decisions 1 to 7 and the fresh-VM deviation). The builder's calls below are plan rulings that Eric ratified on 2026-11-19, which makes them his. `make windows-test` passed its first real run on 2026-11-20 (77e9947), and `windows.yml` was deleted then.

Design: `docs/superpowers/specs/2026-11-15-local-ci-design.md`. Plan: `docs/superpowers/plans/2026-11-15-local-ci.md`. Operator guide for the Windows run: `docs/windows-test.md`.

## Context

One person works on agentmesh from one machine. Cloud CI repeated on GitHub's paid runners what `make verify` already proves locally: about $26 of Actions spend from 2026-11-01 to 2026-11-14, about 94% of it `ci.yml` and `windows.yml`, and the largest job, `gates-selftest`, took 57.6 minutes a run. Eric's goal: GitHub costs as near zero as possible, with every check that ran in cloud CI still running somewhere locally at a defined moment.

## Decisions (Eric, 2026-11-15, human-made)

1. Cloud CI does not run on push. Release checks run only at release.
2. The Windows tests run locally on the Windows 11 arm64 VM in VMware Fusion, fully automated: no manual start, interaction, copying or shutdown, and the VM is not kept running.
3. The slow local checks run from a git pre-push hook, only when the push touches files that matter to them. (changed 2026-11-20: the hook now only verifies the pass records and `make pre-push-checks` runs the checks, issue #57; see below)
4. Linux test coverage: a Linux container target runs at release and from the pre-push hook when Linux-specific files change. (changed 2026-11-20: the hook now only verifies the pass records and `make pre-push-checks` runs the checks, issue #57; see below)
5. `gates-selftest` is not in the CI path or the release path: it runs as its own pre-push check whenever a gate script is modified (changed 2026-11-20: the hook now only verifies the pass records and `make pre-push-checks` runs the checks, issue #57; see below). A moved mutation anchor surfaces at the next gate change.
6. The existing Windows VM is Eric's general-use VM; testing uses a VM dedicated to testing, and everything in it is eligible for deletion. Superseded in its means by the deviation below.
7. Windows and Linux test runs are, in practice, release-only for platform-neutral code. Accepted.

## Deviation (Eric, 2026-11-15, human-made; supersedes Decision 6's clone)

The test VM is a fresh Windows 11 arm64 install named `Windows 11 Test VM`, not a clone of Eric's VM: guest account `test`, encrypted, snapshot `Baseline` (powered off). The clone and strip steps of the spec are void. `scripts/windows-test.sh` refuses any `.vmx` inside Eric's general-use VM.

## Builder's calls (plan rulings, ratified by Eric 2026-11-19)

- Keychain: service `agentmesh-windows-test`, accounts `vm-encryption` and `guest-test`; passwords never leave the Keychain except on `vmrun`'s command line (accepted by the spec) and are redacted from every log.
- State directory: `AGENTMESH_DEV_STATE`, else `${XDG_STATE_HOME:-$HOME/.local/state}/agentmesh-dev`, holding `logs/<check>/<commit>/`, `passes/<check>/<commit>` and the VM lock; a pass is recorded only after full success.
- Path rules of the hook: pinned in the header of `scripts/pre-push.sh` and encoded in `scripts/pre-push-selftest.sh` (changed by Eric's decisions of 2026-11-20 and 2026-11-21).
- `make verify-linux` runs the suites in a linux/arm64 container with a sibling Postgres container (the Chainguard image of `scripts/ci-sim.sh`).
- `hooks-check`: the first step of `make verify` refuses a clone whose `core.hooksPath` is not `.githooks`; it passes under `GITHUB_ACTIONS=true`.

## Decisions (Eric, 2026-11-20, human-made)

- `windows-test` ignores VMware Tools' status field: it waits until a guest operation (`fileExistsInGuest` on the guest's PowerShell) succeeds, because in the test VM `checkToolsState` stays `installed` after boot while guest operations already work (89ed168).
- Issue #57: a `make pre-push-checks [TIP=sha]` target runs and records every check a push selects; the hook only verifies the pass records and, on a miss, prints that command and exits 1 (option b). Built 2026-11-21.
- Issue #55 item 1: the three harness selftests go into `make verify`. Built 2026-11-21.
- Issue #51 item 3: the windows-test path rule widens to `*_windows*.go`. Built 2026-11-21.
- Issue #51 item 5: the windows-test path rules are narrowed after an analysis; decided 2026-11-21, below.
- Issue #51 item 6: `vet-cross` goes into `make verify`. Built 2026-11-21.

## Decisions (Eric, 2026-11-21, human-made)

- Issue #51 item 5: the windows-test rules narrow by three changes. The build-line rule skips `internal/e2e/` (all 8 files there are `//go:build !windows`); `release/**` becomes `release/testdata/stub/**` and `release/agentmesh-release-ed25519.pub`; `scripts/windows-test*` becomes `scripts/windows-test.sh` and `scripts/windows-test/**`. Measured per commit over `git log -n 150 5bb9695`: 19 selections become 10 (13 of the 19 were selected only by a `//go:build !windows` line, 9 of those only by `internal/e2e` files). Two further narrowings were offered and not adopted: a `!windows`-only build line never selecting, and dropping `scripts/windows-test.sh`. Built 2026-11-21.
- `internal/atomicfile/**` joins the windows-test path set (the package of issue #56). Built 2026-11-21.
- Issue #56: the atomic-file decisions (the `internal/atomicfile` leaf, the shared temp name, the narrowed Windows retry) are in ADR 0021.
- The verify-linux globs widen to `*_linux*.go` and `*_unix*.go` (issue #55 minor 4; 9 to 13 selections over the same walk). Built 2026-11-21.
- `make pre-push-checks` takes an optional `BASE`; its default is the merge-base of `TIP` and `origin/main` (the hook's own rule for a new ref), and the hook prints `BASE=` only when its base differs, so the printed command records exactly the checks the hook looks for (ratified). Built 2026-11-21.
- `gates-selftest` runs under one global lock (`<state>/gates-selftest.lock.d`, the selftest uses one container name and port), and the message after its 5400 s bound names the cleanup commands (`git worktree prune; docker rm -f agentmesh-ci-sim-selftest`); this closes issue #51 item 2 (ratified). Built 2026-11-21.
- `release-check` drops its own `vet-cross`: `verify` runs it, and the release preflight runs `verify` first. Built 2026-11-21.
- `make pre-push-checks` runs every selected check even after a failure, then reports all failures and exits 1 (issue #55 minor 3). Built 2026-11-21.
- Issue #59: the verify-linux rule `scripts/verify-linux*` narrows to `scripts/verify-linux.sh`, as the windows-test rule did; the selftest and its testdata never run in the container and the selftest runs in `make verify`. Built 2026-11-21.
- Issue #51 item 1: a new ref with no `origin/main` stays refused (fail-closed); the refusal message names the ways past it (`make pre-push-checks TIP=<sha> BASE=<sha>`, or `git push --no-verify`). Built 2026-11-21.
- Issue #51 item 4: the selftest covers an extra field in a ref line and the timeout bound. The two cases the issue names, `extra-field` and `run-gates-timeout`, were already there (ee98d2c, before this decision); `missing-field`, `extra-field-after-valid-line`, `run-rerun-after-timeout` and `run-timeout-bounds-gates-only` were added. Built 2026-11-21.
- Issue #55 minors 5 to 8 are fixed in one batch; issue #55 minor 9 (a late preflight failure reruns every step) stays as designed. Built 2026-11-21.
- The release preflight drops its own `vet-tags` step: `verify` runs it through `vet-cross`, and the preflight runs `verify` first (overrules controller ruling 2 below). Built 2026-11-21. Section 6 of the design still lists `make vet-tags`; this decision supersedes that line.

## Decisions (Eric, 2026-11-30, human-made)

- Issue #72, path set (the `internal/logfile/**` part: Superseded by ADR 0022 (diagnostic logging).): `internal/trust/**`, `internal/profile/**`, `internal/repoconfig/**`, `internal/auth/keys/**`, `internal/pki/rootca/**` and `internal/logfile/**` join the windows-test path set (they depend on the Windows retry in `internal/atomicfile`; `logfile` rotation renames files, which can fail on Windows). `scripts/lib/devstate.sh` selects both windows-test and verify-linux.
- Issue #72, bounds: `stop_child` in `scripts/pre-push.sh` sends TERM, waits `AGENTMESH_PREPUSH_STOP_GRACE` seconds, then KILL, so a runner that ignores TERM cannot hang a push (the bound is Eric's decision; the value is a plan ruling below). `scripts/check-gates-selftest.sh` traps TERM, INT, HUP and ALRM (the 5400 s bound is a perl alarm that signals only the outer process) and also terminates its foreground child (`make check-gates-signal-selftest`, part of `verify`).
- Issue #72's other items (#60 item 1 windows test timing, #54 and the rest) are accepted or leftover and unchanged.

## Decisions (Eric, 2026-12-04, human-made)

- Issue #87 (Eric, 2026-12-04): `api/arazzo.yaml` and `api/openapi.yaml` join the `gates-selftest` path rule (the selftest's mutations anchor on them), and `make verify` checks every anchor a covered helper of `scripts/check-gates-selftest.sh` checks (`anchors-check`, the `--anchors-only` mode; the script header lists the uncovered blocks; `check-gates-anchors-selftest` proves it).
- ADR 0030 addendum: the windows-test rule drops the server-only paths (`SERVER_ONLY_DIRS` in `scripts/pre-push.sh`, checked by `make platform-check`); the guest job vets and tests the native packages only, and `vet-cross` and `vet-tags` build nothing of the server for Windows.

## Plan rulings of the 2026-11-30 whole-branch review fixes (NOT Eric's decisions; Eric may overrule)

- The `stop_child` default grace is 150 s, not 10 s: `scripts/windows-test.sh` on TERM runs `vm_stop_hard`, bounded by its 120 s call timeout, and a KILL before that ends the cleanup midway (the VM stays on, the devstate lock and work directory stay; the next run's stale-lock path recovers them). `AGENTMESH_PREPUSH_STOP_GRACE` still overrides it.
- The gates selftest supervisor waits at most 30 s for its inner run after TERM, then kills the descendants and the inner process.
- `make check-gates-signal-selftest` puts a fake `docker` first on `PATH` and asserts the cleanup call, so `make verify` never touches the real daemon.

## Plan rulings of the 2026-11-21 follow-ups (ratified by Eric 2026-11-21)

- `--run` records the pass of every check itself (`windows-test` and `verify-linux` also record their own; recording twice is harmless).
- `AGENTMESH_PREPUSH_GATES_TIMEOUT` (whole seconds, default 5400) is a seam, and the alarm applies under the runner seam too, so the selftest proves the bound.

## Plan rulings of the 2026-11-21 decision follow-ups (ratified by Eric 2026-11-30)

From `docs/superpowers/plans/2026-11-21-decision-followups.md`:

1. The no-base refusal gives its two commands as steps of one way through (run the checks against a named base, then `git push --no-verify`), not as alternatives: the hook refuses before it reads a pass record, so `make pre-push-checks` alone does not open it. Eric's comment on issue #51 says "or".
2. The second no-base refusal (a remote sha that is not present locally) leads with `git fetch <remote>` (the remote sha is usually just not fetched), then carries the same two lines; the new-ref refusal is unchanged (Eric ratified this change on 2026-11-30, issue #61).
3. The four added selftest cases of issue #51 item 4 are this plan's choice; they pass before and after the change and were shown to fail under a mutation.
4. Minor 5: the already-running check compares `norm` of each absolute line of `vmrun list` with `norm` of the configured path. `norm` lowercases, so two paths that differ only in case count as one VM; the error is on the refusing side.
5. Minor 6: the paragraph also covers `ca csr` and the server's read of `intermediate.key`, which have the same two needs, and quotes macOS output only.
6. Minor 7: the stale clauses were deleted, not replaced, and the same wording in `internal/bus/signingkeys.go` was fixed with them.

## Controller rulings of the local CI plan (ratified by Eric 2026-11-20)

The rulings in `.superpowers/sdd/2026-11-15-local-ci/progress.md` (machine-local ledger), summarized:

- Tasks 3 and 4 ran as prerequisites of Tasks 5 to 8, although Eric named Tasks 2 and 5 to 8.
- If the non-interactive Keychain read or the real VM run failed, Task 4's other steps and Tasks 5 to 7 still ran with fakes, and Task 8 waited for a real run.
- Task 2 also updated the CLAUDE.md done-gate line to name the m5 and m8 rules.
- Only `Windows 11 Test VM` is touched, never Eric's general-use VM.
- Issues #42 and #44 were worked under the same ledger and done gate; #44 was split into batches A, B and C.
- Doc-only and test-only minors (the #42 fix round, the #44 batch B minors) skipped a re-review; the final verify and the whole-branch review covered them.
- Task 8 was split: ADR 0020 and the Commands lines landed first, `windows.yml` was deleted only after a real windows-test pass.
- The whole-branch fix wave took Critical 1, Important 4 and 5 and two minors; Important 3 (the ungated selftests) went to Eric as issue #55.

## Controller rulings of the 2026-11-21 follow-ups (reviewed by Eric 2026-11-21)

Listed in the session's closing report (the ledger was deleted); commits dd33723..65cd5c3. Eric ratified all but ruling 2, which he overruled (see the 2026-11-21 decisions):

- Two Task 2 plan rulings stood before ratification (now ratified above).
- Overruled: the release preflight keeps its own `vet-tags` step although `verify` covers it.
- `scripts/verify-linux*` was left matching its host-only selftest pending Eric (issue #59, now decided above).
- The race in the stale gates-lock clear was fixed beyond the plan's text.
- A gates timeout of 0 is refused instead of disabling the bound.
- The over-long CLAUDE.md bullet was trimmed in the review loop.
- The 3-line ADR 0020 fix of Task 3 and the 65cd5c3 wording fix were checked by the controller without a re-review.
- 32f5b6f was pushed before the review fixes, to keep its Windows and gates passes; the hook still guarded the push.

## Consequences

- `ci.yml` is dispatch-only. `windows.yml` was deleted on 2026-11-20, after `make windows-test` passed a real run (77e9947).
- The done rule: `make verify` passes locally on the final commit, and `make pre-push-checks` has recorded a pass of every check the push selects, which the pre-push hook verifies.
- `release/release.sh` runs the preflight (`verify`, `verify-linux`, `windows-test`, the release checks and `m9-exit-checks.sh`) against the tag's commit before publishing.
- The three harness selftests (`windows-test-selftest`, `verify-linux-selftest`, `pre-push-selftest`) run in `make verify` (issue #55 item 1; about 35 s, measured 2026-11-30), as do `check-gates-signal-selftest` and `check-gates-anchors-selftest`.
- Eric 2026-12-04 (ADR 0030 addendum, decision 13): on a host that is not Linux `make verify` runs the Linux-only tests (`make test-server`, and the three `check-gates` steps that run server tests) through `scripts/verify-linux.sh --tree`, a container on a snapshot of the working tree; `test-server` and `test-linux` are gate targets of the pre-push rule.
