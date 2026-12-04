#!/usr/bin/env bash
# pre-push.sh: the local CI checks of a push. `make pre-push-checks` (--run) runs and records
# the slow checks a push needs, chosen from the changed paths; the pre-push hook
# (.githooks/pre-push) only verifies that those passes exist (local CI spec section 5; issue #57).
#
#   pre-push.sh [REMOTE URL]          git's hook call; reads
#                                     "<local ref> <local sha> <remote ref> <remote sha>" lines on stdin;
#                                     runs nothing: verifies the pass records
#   pre-push.sh --run [TIP [BASE]]    run and record the checks BASE..TIP selects (make pre-push-checks)
#   pre-push.sh --select BASE TIP     print the checks BASE..TIP selects, one per line: "<check> <reason>"
#   pre-push.sh --hooks-check         exit 1 unless core.hooksPath is .githooks (exit 0 when GITHUB_ACTIONS=true)
#
# Base per ref in the hook: a deletion is skipped; a tag is skipped (the release preflight covers
# tags); a new remote ref, or a remote sha missing locally (a note is printed), uses the merge-base
# of the tip and origin/main (when there is no such merge-base the hook refuses the push whatever
# passes are recorded (fail-closed) and prints the way through: make pre-push-checks TIP=<tip>
# BASE=<sha>, then git push --no-verify; for a remote sha missing locally the refusal leads with
# git fetch <remote>, since the remote sha is usually just not fetched); otherwise the base is the remote sha. For each ref with
# a missing pass the hook prints `make pre-push-checks TIP=<tip>`, adding `BASE=<base>` only when
# the hook's base is not the merge-base of the tip with origin/main (the default of --run), so
# the printed command records exactly the checks the hook looks for. Each distinct command is
# printed once.
# --run: TIP defaults to HEAD (resolved to a full sha); BASE defaults to the merge-base of TIP and
# origin/main (exit 1 when there is none: name the base).
#
# Path rules (pinned; ratified by Eric 2026-11-19, changed by him 2026-11-20, 2026-11-21, 2026-11-30 and 2026-12-04, ADR 0020; scripts/pre-push-selftest.sh encodes them):
#   gates-selftest  scripts/check-gates*.sh, scripts/m*-exit-checks.sh, scripts/ci-gate-negative.sh,
#                   scripts/ci-sim.sh, scripts/pen-gate*.sh, internal/dbtest/**, api/arazzo.yaml,
#                   api/openapi.yaml (files the selftest's mutations anchor on; Eric 2026-12-04,
#                   issue #87), or a change inside the
#                   rule block of a Makefile gate target (verify, check-gates, check-gates-selftest, test,
#                   test-race, test-conformance, test-server, test-linux, every *-check). A header's ## help text, a variable and
#                   .PHONY do not count. The comparison is of each gate block at BASE and at TIP.
#   windows-test    *.ps1, release/testdata/stub/**, release/agentmesh-release-ed25519.pub, go.mod, go.sum,
#                   *_windows*.go, a .go file outside internal/e2e/ whose //go:build line contains windows,
#                   internal/{procs,credential,sessionstate,fileacl,filelock,atomicfile,diaglog}/**,
#                   internal/{trust,profile,repoconfig,auth/keys,pki/rootca}/** (they depend on the
#                   Windows retry in internal/atomicfile; Eric 2026-11-30, issue #72), scripts/lib/devstate.sh,
#                   scripts/windows-test.sh, scripts/windows-test/**,
#                   internal/deploy/**, cmd/agentmesh-deploy/** (the deploy tool's tests run in the guest
#                   against the fake docker: ADR 0030 Proposals 6 and 9; Eric 2026-12-04, decision 17 of
#                   the ADR 0030 addendum)
#                   release/testdata/stub/** and the .pub file are what the guest job reads besides *.ps1
#                   (release/test-install.ps1); a new read there needs a rule here in the same commit.
#                   internal/e2e is excluded from the build-line rule because the whole package is
#                   //go:build !windows.
#                   A `_windows` file or a windows build line under a server-only directory
#                   (`SERVER_ONLY_DIRS`, checked against the import graph by `make platform-check`) selects
#                   nothing: the server runs on Linux only (Eric 2026-12-04, ADR 0030 addendum).
#   verify-linux    Dockerfile, go.mod, go.sum, *_linux*.go, *_unix*.go, a .go file whose //go:build line
#                   contains linux or unix, scripts/verify-linux.sh, scripts/lib/devstate.sh
#                   (devstate.sh selects both windows-test and verify-linux; Eric 2026-11-30, issue #72)
#                   scripts/verify-linux-selftest.sh and scripts/testdata/verify-linux/** never run in the
#                   container; make verify runs the selftest.
# A deleted .go file is read at BASE for its build line.
#
# The checks, in this order: windows-test, verify-linux, gates-selftest. Each is scripts/<runner> TIP
# (gates-selftest is scripts/check-gates-selftest.sh bounded at AGENTMESH_PREPUSH_GATES_TIMEOUT
# seconds, default 5400; its log is <state>/logs/gates-selftest/<tip>/run.log). --run skips a check
# whose pass <state>/passes/<check>/<tip> exists, records the pass of every check whose runner exits
# 0 (windows-test and verify-linux also record their own; recording twice is harmless) and runs every
# selected check even after one failed: each failure is reported when it happens, one summary line
# names them all after the last check.
#
# Exit codes. --run: 0 nothing selected, or every selected check passed or had a pass; 1 a check
# failed (a held gates lock counts as a failure of gates-selftest) or no base can be derived;
# 2 usage, TIP or BASE not a commit, a bad timeout. Hook: 0 nothing selected or every selected
# check has a pass; 1 a pass is missing, no base can be derived or the input is not understood.
# Other modes: as stated above.
# Seams: AGENTMESH_PREPUSH_RUNNERS (a directory holding an executable <check> per check, replacing
# the runners; the bound still applies), AGENTMESH_PREPUSH_GATES_TIMEOUT (whole seconds),
# AGENTMESH_PREPUSH_STOP_GRACE (whole seconds, default 150: after a TERM to a runner at exit or on a
# signal, the wait before a KILL; windows-test.sh's cleanup is its child grace, at most 10 s, plus a hard VM stop of up to 120 s: 130 s), AGENTMESH_DEV_STATE (state directory), AGENTMESH_PREPUSH_CLEARING_HOLD (test only: a path; the run
# touches <path>.held inside the stale-lock guard and waits, at most 30 s, for <path>.go).
#
# State (Definition of Done D): a second --run of a passed tip prints "already passed" for every
# check and runs nothing; to force a rerun run the runner itself (make windows-test COMMIT=<sha>,
# make verify-linux COMMIT=<sha>) or delete passes/<check>/<sha>. Overlap: windows-test and
# verify-linux refuse a second run (windows-test: any commit, one global lock; verify-linux: the
# same commit; exit 2, reported as FAILED); gates-selftest is refused by
# <state>/gates-selftest.lock.d (made with mkdir, holding the file pid), which is global because
# the selftest uses one container name and port. Leftovers: a failed check leaves no pass
# and does not stop the checks after it, whose passes are recorded as usual; a killed --run leaves
# the lock directory with a dead PID, which the next run clears under a second mkdir guard
# (<lock>.clearing) that rereads the PID, so two runs that both found the dead PID cannot remove
# each other's fresh lock; a clearer killed with SIGKILL leaves .clearing, which the message names (SIGINT and SIGTERM remove it); a
# gates-selftest killed by its bound is stopped by its own supervisor (its worktree and container are
# removed; only a KILL leaves what its header names, and the message names the two commands); a runner
# that outlives the stop grace (150 s after the TERM) is killed with SIGKILL mid-cleanup and leaves what
# that runner's cleanup would have removed: for windows-test a running VM it started, its devstate lock
# (the next run's stale-lock path clears it and stops the VM) and its work directory.
# The hook records no pass and runs no check; it only creates the state directory (devstate_passed)
# and a temp directory it removes on exit.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
# shellcheck source=/dev/null
. "$ROOT/scripts/lib/devstate.sh"

CHECKS="windows-test verify-linux gates-selftest"
# The directories of the server-only packages (go run ./tools/pkgsets server-only -dirs, without the leading ./);
# a file directly in one never selects windows-test. make platform-check fails when this list drifts.
SERVER_ONLY_DIRS=(cmd/agentmesh-server internal/core/inspect internal/core/notify/pgnotify internal/keyprovider/awskms internal/keyprovider/azurekms internal/keyprovider/gcpkms internal/keyprovider/hashivault internal/server/cmd internal/server/config internal/server/telemetry internal/slackapi internal/slackapi/slackgo internal/slackbridge internal/store/postgres)
GATES_TIMEOUT=5400
GATES_LOCK=""
GATES_CLEARING=""
ZERO='^0+$'

say() { printf '%s\n' "pre-push: $*"; }
err() { printf '%s\n' "pre-push: $*" >&2; }
die() { # die CODE MESSAGE...
  local code=$1
  shift
  err "$*"
  exit "$code"
}

hooks_check() {
  [ "${GITHUB_ACTIONS:-}" = true ] && return 0
  local v
  v=$(git config core.hooksPath 2>/dev/null || true)
  if [ "$v" != .githooks ]; then
    err "core.hooksPath is '${v:-unset}', not .githooks"
    echo "run: git config core.hooksPath .githooks" >&2
    return 1
  fi
}

# gate_blocks REV: print "<targets>\t<line>" for the header and recipe lines of every Makefile
# gate target at REV, headers without their ## help text, blank and comment lines dropped.
gate_blocks() {
  git show "$1:Makefile" 2>/dev/null | awk '
    function isgate(n) {
      return n == "verify" || n == "check-gates" || n == "check-gates-selftest" || n == "test" ||
        n == "test-race" || n == "test-conformance" || n == "test-server" || n == "test-linux" || n ~ /-check$/
    }
    /^[A-Za-z0-9_.-]+([ \t]+[A-Za-z0-9_.-]+)*[ \t]*:([^=]|$)/ {
      line = $0
      sub(/[ \t]*##.*$/, "", line)
      names = line
      sub(/[ \t]*:.*$/, "", names)
      n = split(names, a, /[ \t]+/)
      gate = 0
      for (i = 1; i <= n; i++) if (isgate(a[i])) gate = 1
      cur = gate ? names : ""
      if (gate) print names "\t" line
      next
    }
    /^\t/ { if (cur != "") print cur "\t" $0; next }
    /^[ \t]*$/ || /^#/ { next }
    { cur = "" }
  ' || true
}

# build_line BASE TIP FILE: the first //go:build line of FILE at TIP (else at BASE).
build_line() {
  { git show "$2:$3" 2>/dev/null || git show "$1:$3" 2>/dev/null || true; } |
    awk '/^\/\/go:build / { print; exit } /^package / { exit }'
}

# select_checks BASE TIP: print "<check> <reason>" lines.
select_checks() {
  local base=$1 tip=$2 files f bl hit_g="" hit_w="" hit_l="" mk="" d srv
  files=$(git diff --no-renames --name-only "$base" "$tip")
  while IFS= read -r f; do
    [ -n "$f" ] || continue
    srv=""
    for d in "${SERVER_ONLY_DIRS[@]}"; do
      [ "$(dirname "$f")" != "$d" ] || srv=1
    done
    case "$f" in
      scripts/check-gates*.sh | scripts/m*-exit-checks.sh | scripts/ci-gate-negative.sh | scripts/ci-sim.sh | scripts/pen-gate*.sh | internal/dbtest/* | api/arazzo.yaml | api/openapi.yaml)
        [ -n "$hit_g" ] || hit_g="$f matches the gate script paths"
        ;;
      Makefile) mk=1 ;;
    esac
    [ -n "$srv" ] || case "$f" in
      *.ps1 | release/testdata/stub/* | release/agentmesh-release-ed25519.pub | go.mod | go.sum | *_windows*.go | internal/procs/* | internal/credential/* | internal/sessionstate/* | internal/fileacl/* | internal/filelock/* | internal/atomicfile/* | internal/diaglog/* | internal/trust/* | internal/profile/* | internal/repoconfig/* | internal/auth/keys/* | internal/pki/rootca/* | internal/deploy/* | cmd/agentmesh-deploy/* | scripts/lib/devstate.sh | scripts/windows-test.sh | scripts/windows-test/*)
        [ -n "$hit_w" ] || hit_w="$f matches the Windows paths"
        ;;
    esac
    case "$f" in
      Dockerfile | go.mod | go.sum | *_linux*.go | *_unix*.go | scripts/verify-linux.sh | scripts/lib/devstate.sh)
        [ -n "$hit_l" ] || hit_l="$f matches the Linux paths"
        ;;
    esac
    case "$f" in
      *.go)
        bl=$(build_line "$base" "$tip" "$f")
        case "$f" in
          internal/e2e/*) ;;
          *) [ -n "$srv" ] || case "$bl" in *windows*) [ -n "$hit_w" ] || hit_w="$f has build line '$bl'" ;; esac ;;
        esac
        case "$bl" in *linux* | *unix*) [ -n "$hit_l" ] || hit_l="$f has build line '$bl'" ;; esac
        ;;
    esac
  done <<<"$files"
  if [ -z "$hit_g" ] && [ -n "$mk" ]; then
    local d
    d=$(diff <(gate_blocks "$base") <(gate_blocks "$tip") | sed -n 's/^[<>] //p' | head -n 1 | cut -f1) || true
    [ -z "$d" ] || hit_g="Makefile changed inside the recipe of: $d"
  fi
  [ -z "$hit_w" ] || echo "windows-test $hit_w"
  [ -z "$hit_l" ] || echo "verify-linux $hit_l"
  [ -z "$hit_g" ] || echo "gates-selftest $hit_g"
  return 0
}

runner_for() { # runner_for CHECK: print the runner path (a bash script)
  if [ -n "${AGENTMESH_PREPUSH_RUNNERS:-}" ]; then
    printf '%s\n' "$AGENTMESH_PREPUSH_RUNNERS/$1"
    return
  fi
  case "$1" in
    windows-test) printf '%s\n' "$ROOT/scripts/windows-test.sh" ;;
    verify-linux) printf '%s\n' "$ROOT/scripts/verify-linux.sh" ;;
    gates-selftest) printf '%s\n' "$ROOT/scripts/check-gates-selftest.sh" ;;
    *) die 1 "no runner for check '$1'" ;;
  esac
}

# refuse_no_base TIP FETCH_REMOTE MESSAGE...: refuse the push for want of a base. The hook stays closed
# whether or not passes are recorded: without a base it cannot tell which checks the push needs (issue #51
# item 1), so the message names the way through. A non-empty FETCH_REMOTE (the remote-sha-missing case:
# the remote sha is usually just not fetched; Eric 2026-11-30, issue #61) leads with `git fetch <remote>`.
refuse_no_base() {
  local tip=$1 remote=$2
  shift 2
  err "$*"
  if [ -n "$remote" ]; then
    err "the remote sha is probably just not fetched; fetch it and push again:"
    printf '%s\n' "  git fetch $remote" >&2
    err "if there is still no base, run the checks against a base you name, then bypass the hook:"
  else
    err "without a base the hook cannot select or verify the checks, so it refuses; to push anyway, run them against a base you name, then bypass the hook:"
  fi
  printf '%s\n' "  make pre-push-checks TIP=$tip BASE=<sha>" "  git push --no-verify" >&2
  exit 1
}

# default_base TIP: print the merge-base of TIP and origin/main; return 1 when there is none.
default_base() {
  git merge-base "$1" origin/main 2>/dev/null
}

# gates lock: <state>/gates-selftest.lock.d/pid, global (one container name and port).
release_gates_lock() {
  [ -n "$GATES_LOCK" ] || return 0
  if [ -f "$GATES_LOCK/pid" ] && [ "$(cat "$GATES_LOCK/pid" 2>/dev/null || true)" = "$$" ]; then
    rm -rf "$GATES_LOCK"
  fi
  GATES_LOCK=""
}

# release_gates_clearing: remove the stale-lock guard this run holds (a signal or exit inside it).
release_gates_clearing() {
  [ -z "$GATES_CLEARING" ] || rmdir "$GATES_CLEARING" 2>/dev/null || true
  GATES_CLEARING=""
}

take_gates_lock() { # return 1 with a message when the lock cannot be taken
  local dir pid pid2
  dir=$(devstate_dir)/gates-selftest.lock.d
  if ! mkdir "$dir" 2>/dev/null; then
    pid=$(tr -d '[:space:]' <"$dir/pid" 2>/dev/null || true)
    if ! [[ $pid =~ ^[1-9][0-9]*$ ]]; then
      err "$dir holds no PID (a run is starting, or a killed run left it); remove the directory if no run is active"
      return 1
    fi
    if devstate_pid_alive "$pid"; then
      err "gates-selftest is already running (PID $pid, lock $dir); if that PID is not a pre-push run, remove the directory"
      return 1
    fi
    # clear a dead holder's lock under a second mkdir guard, rereading the PID inside it, so two
    # runs that both saw the dead PID cannot remove each other's fresh lock
    if ! mkdir "$dir.clearing" 2>/dev/null; then
      err "another run is clearing $dir; wait, or remove $dir.clearing if no run is active"
      return 1
    fi
    GATES_CLEARING=$dir.clearing
    # test seam: touch <file>.held and wait for <file>.go, so a selftest can signal this window
    if [ -n "${AGENTMESH_PREPUSH_CLEARING_HOLD:-}" ]; then
      : >"$AGENTMESH_PREPUSH_CLEARING_HOLD.held"
      local w=0
      while [ ! -e "$AGENTMESH_PREPUSH_CLEARING_HOLD.go" ] && [ "$w" -lt 300 ]; do
        w=$((w + 1))
        sleep 0.1
      done
    fi
    pid2=$(tr -d '[:space:]' <"$dir/pid" 2>/dev/null || true)
    if [ "$pid2" = "$pid" ]; then
      say "clearing the stale gates-selftest lock of dead PID $pid"
      rm -rf "$dir"
    fi
    if ! mkdir "$dir" 2>/dev/null; then
      release_gates_clearing
      err "gates-selftest is already running (another run took the lock, $dir); wait for it"
      return 1
    fi
    release_gates_clearing
  fi
  # run_check calls this under `if !`, where errexit is off: fail explicitly
  if ! echo "$$" >"$dir/pid"; then
    rm -rf "$dir"
    err "cannot write the PID file $dir/pid"
    return 1
  fi
  GATES_LOCK=$dir
}

# run_child CMD...: run CMD in the background and wait for it, so a SIGINT or SIGTERM reaches the
# traps at once instead of after the runner (bash defers a trap while a foreground command runs).
# Sets CHILD_RC; stop_child (from the EXIT trap) terminates the runner and waits for its own cleanup.
CHILD_PID="" CHILD_RC=0
run_child() {
  "$@" &
  CHILD_PID=$!
  CHILD_RC=0
  wait "$CHILD_PID" || CHILD_RC=$?
  CHILD_PID=""
}
# stop_child: TERM the runner, wait at most STOP_GRACE seconds for it, then KILL it (a runner that
# ignores TERM must not hang the push; issue #72). The bound is a watcher process because `wait` has no timeout.
STOP_GRACE=150 # above windows-test.sh's cleanup: child grace (at most 10 s) + vm_stop_hard (CALL_TIMEOUT, 120 s) = 130 s
stop_child() {
  [ -n "$CHILD_PID" ] || return 0
  local pid=$CHILD_PID watcher
  CHILD_PID=""
  kill -TERM "$pid" 2>/dev/null || true
  perl -e 'sleep shift; kill 9, shift' "$STOP_GRACE" "$pid" &
  watcher=$!
  wait "$pid" 2>/dev/null || true
  kill "$watcher" 2>/dev/null || true
  wait "$watcher" 2>/dev/null || true
}

# run_check CHECK TIP: run one runner and record its pass; return 1 on a failure (reported here).
run_check() {
  local check=$1 tip=$2 runner rc=0 logdir
  # run_check runs under `if !`, where errexit is off: every step that can fail says so itself
  runner=$(runner_for "$check") || { err "FAILED: $check at $tip (no runner)"; return 1; }
  logdir=$(devstate_logdir "$check" "$tip") || { err "FAILED: $check at $tip (log directory not created)"; return 1; }
  if [ "$check" = gates-selftest ]; then
    if ! take_gates_lock; then
      err "FAILED: $check at $tip (lock not taken)"
      return 1
    fi
    run_child perl -e 'alarm shift; exec @ARGV' "$GATES_TIMEOUT" bash "$runner" "$tip" </dev/null >"$logdir/run.log" 2>&1
    rc=$CHILD_RC
    release_gates_lock
    tail -n 5 "$logdir/run.log"
  else
    run_child bash "$runner" "$tip" </dev/null
    rc=$CHILD_RC
  fi
  if [ "$rc" -ne 0 ]; then
    err "FAILED: $check at $tip (exit $rc); logs: $logdir"
    if [ "$check" = gates-selftest ] && [ "$rc" -eq 142 ]; then
      err "gates-selftest hit its $GATES_TIMEOUT s bound; a killed run leaves a worktree and maybe a container: git worktree prune; docker rm -f agentmesh-ci-sim-selftest"
    fi
    return 1
  fi
  devstate_record_pass "$check" "$tip" || { err "FAILED: $check at $tip (pass not recorded)"; return 1; }
  say "$check passed at $tip"
}

main_run() { # main_run [TIP [BASE]]
  local tip base c line reason n=0 m=0 failed=""
  GATES_TIMEOUT=${AGENTMESH_PREPUSH_GATES_TIMEOUT-5400}
  [[ $GATES_TIMEOUT =~ ^[1-9][0-9]*$ ]] || die 2 "AGENTMESH_PREPUSH_GATES_TIMEOUT must be a whole number of seconds above 0, got '$GATES_TIMEOUT'"
  STOP_GRACE=${AGENTMESH_PREPUSH_STOP_GRACE-150}
  [[ $STOP_GRACE =~ ^[1-9][0-9]*$ ]] || die 2 "AGENTMESH_PREPUSH_STOP_GRACE must be a whole number of seconds above 0, got '$STOP_GRACE'"
  tip=$(git rev-parse --verify "${1:-HEAD}^{commit}" 2>/dev/null) || die 2 "TIP '${1:-HEAD}' is not a commit"
  if [ $# -ge 2 ]; then
    base=$(git rev-parse --verify "$2^{commit}" 2>/dev/null) || die 2 "BASE '$2' is not a commit"
  else
    base=$(default_base "$tip") || die 1 "there is no merge-base of $tip with origin/main; name the base: make pre-push-checks TIP=$tip BASE=<sha>"
  fi
  # a signal exits through the EXIT trap, so neither the lock nor the stale-lock guard leaks (#60 item 6)
  trap 'stop_child; release_gates_lock; release_gates_clearing' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  local sel
  sel=$(select_checks "$base" "$tip")
  if [ -z "$sel" ]; then
    say "no check selected"
    return 0
  fi
  for c in $CHECKS; do
    line=$(printf '%s\n' "$sel" | awk -v c="$c" '$1 == c { print; exit }')
    [ -n "$line" ] || continue
    reason=${line#* }
    m=$((m + 1))
    say "$c selected for $tip: $reason"
    if devstate_passed "$c" "$tip"; then
      say "$c at $tip: already passed"
      continue
    fi
    if ! run_check "$c" "$tip"; then
      n=$((n + 1))
      failed="$failed${failed:+ }$c"
    fi
  done
  if [ "$n" -ne 0 ]; then
    err "$n of $m selected checks failed at $tip: $failed"
    return 1
  fi
}

main_hook() { # main_hook [REMOTE URL]
  local remote=${1:-}
  local lref lsha rref rsha base tip tmp
  tmp=$(mktemp -d "${TMPDIR:-/tmp}/pre-push.XXXXXX")
  # shellcheck disable=SC2064
  trap "rm -rf '$tmp'" EXIT
  : >"$tmp/plan"
  while read -r lref lsha rref rsha extra || [ -n "$lref" ]; do
    [ -n "$lref$lsha$rref$rsha" ] || continue
    [[ -n $lref && -n $lsha && -n $rref && -n $rsha && -z ${extra:-} ]] || die 1 "malformed ref line: '$lref $lsha $rref $rsha ${extra:-}'"
    [[ $lsha =~ ^[0-9a-f]{40,64}$ && $rsha =~ ^[0-9a-f]{40,64}$ ]] || die 1 "malformed sha in ref line for $lref"
    if [[ $lsha =~ $ZERO ]]; then
      say "$rref: deletion, nothing to check"
      continue
    fi
    case "$lref $rref" in
      refs/tags/* | *' refs/tags/'*)
        say "$rref: tag push, skipped (the release preflight covers tags)"
        continue
        ;;
    esac
    tip=$(git rev-parse --verify "$lsha^{commit}" 2>/dev/null) || die 1 "$lref: $lsha is not a commit in this repository"
    if [[ $rsha =~ $ZERO ]]; then
      base=$(default_base "$tip") || refuse_no_base "$tip" "" "$rref is new and there is no merge-base of $tip with origin/main"
      say "$rref: new ref, base is the merge-base with origin/main ($base)"
    elif ! git cat-file -e "$rsha^{commit}" 2>/dev/null; then
      base=$(default_base "$tip") || refuse_no_base "$tip" "$remote" "$rref: remote sha $rsha is not present locally and there is no merge-base of $tip with origin/main"
      say "note: $rref: remote sha $rsha is not present locally; base is the merge-base with origin/main ($base)"
    else
      base=$rsha
    fi
    # plan lines: <tip> <base> <check> <reason>
    select_checks "$base" "$tip" | while IFS= read -r line; do
      printf '%s %s %s %s\n' "$tip" "$base" "${line%% *}" "${line#* }"
    done >>"$tmp/plan"
  done
  [ -s "$tmp/plan" ] || { say "no check selected"; return 0; }
  local c reason misses=0 db
  : >"$tmp/miss"
  # distinct tips in order of appearance
  awk '!seen[$1]++ { print $1 }' "$tmp/plan" >"$tmp/uniq"
  while IFS= read -r tip; do
    for c in $CHECKS; do
      reason=$(awk -v t="$tip" -v c="$c" '$1 == t && $3 == c { $1 = ""; $2 = ""; $3 = ""; sub(/^ +/, ""); print; exit }' "$tmp/plan")
      [ -n "$reason" ] || continue
      if devstate_passed "$c" "$tip"; then
        say "$c at $tip: pass recorded"
      else
        err "$c at $tip: no pass recorded ($reason)"
        echo "$tip $c" >>"$tmp/miss"
        misses=1
      fi
    done
  done <"$tmp/uniq"
  [ "$misses" -eq 1 ] || return 0
  # one command per distinct (tip, base) that has a miss
  : >"$tmp/cmds"
  while read -r tip base c _; do
    grep -qxF "$tip $c" "$tmp/miss" || continue
    if db=$(default_base "$tip") && [ "$db" = "$base" ]; then
      echo "make pre-push-checks TIP=$tip" >>"$tmp/cmds"
    else
      echo "make pre-push-checks TIP=$tip BASE=$base" >>"$tmp/cmds"
    fi
  done <"$tmp/plan"
  err "run the checks, then push again:"
  awk '!seen[$0]++ { print "  " $0 }' "$tmp/cmds" >&2
  return 1
}

case "${1:-}" in
  --hooks-check)
    [ $# -eq 1 ] || die 2 "usage: pre-push.sh --hooks-check"
    hooks_check
    ;;
  --select)
    [ $# -eq 3 ] || die 2 "usage: pre-push.sh --select BASE TIP"
    git rev-parse --verify "$2^{commit}" >/dev/null 2>&1 || die 2 "BASE '$2' is not a commit"
    git rev-parse --verify "$3^{commit}" >/dev/null 2>&1 || die 2 "TIP '$3' is not a commit"
    select_checks "$2" "$3"
    ;;
  --run)
    shift
    [ $# -le 2 ] || die 2 "usage: pre-push.sh --run [TIP [BASE]]"
    main_run "$@"
    ;;
  -*) die 2 "unknown option '$1'" ;;
  *)
    [ $# -le 2 ] || die 2 "usage: pre-push.sh [REMOTE URL] < ref lines"
    main_hook "$@"
    ;;
esac
