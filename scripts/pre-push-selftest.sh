#!/usr/bin/env bash
# pre-push-selftest.sh: tests scripts/pre-push.sh (Definition of Done C). Part 1 is the table
# test: each row of testdata/pre-push/rows.txt builds a throwaway repository (a base commit with
# the fixture Makefile, then a commit touching the row's files) and compares `--select` with the
# expected checks. Part 2 feeds git's stdin format to the hook (which must call no runner) and runs
# --run with fake runners (the seam AGENTMESH_PREPUSH_RUNNERS), asserting on their calls, the pass
# records, the gates lock and the timeout bound. Nothing outside one mktemp directory is
# touched, no real runner runs, nothing is pushed; the EXIT trap removes the directory (kept on
# failure). Prints `cases: N passed: N failed: N` and the failed case names; exit 1 on a failure.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
SCRIPT=$ROOT/scripts/pre-push.sh
DATA=$ROOT/scripts/testdata/pre-push
ZERO=0000000000000000000000000000000000000000
[ -f "$SCRIPT" ] || { echo "pre-push-selftest: $SCRIPT does not exist" >&2; exit 2; }
command -v git >/dev/null || { echo "pre-push-selftest: git is not installed" >&2; exit 2; }

export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com
unset AGENTMESH_PREPUSH_RUNNERS AGENTMESH_PREPUSH_GATES_TIMEOUT GITHUB_ACTIONS

TMP=$(mktemp -d "${TMPDIR:-/tmp}/pre-push-selftest.XXXXXX")
KEEP=0
trap '[ "$KEEP" = 1 ] || rm -rf "$TMP"' EXIT

PASSED=0 FAILED=0 FAILED_NAMES="" CASE="" CASE_FAILS=""
fail() { CASE_FAILS="$CASE_FAILS
  $*"; }
begin() { CASE=$1 CASE_FAILS=""; }
finish() {
  if [ -z "$CASE_FAILS" ]; then
    PASSED=$((PASSED + 1))
  else
    FAILED=$((FAILED + 1))
    FAILED_NAMES="$FAILED_NAMES
  $CASE$CASE_FAILS"
    KEEP=1
  fi
}

new_repo() { # new_repo DIR: a repository with the base commit (the fixture Makefile)
  mkdir -p "$1"
  git -C "$1" init -q -b main
  cp "$DATA/fixtures/Makefile.base" "$1/Makefile"
  git -C "$1" add Makefile
  git -C "$1" commit -q -m base
}

commit_files() { # commit_files DIR SPEC... (path or path=fixture)
  local dir=$1 spec p fx
  shift
  for spec in "$@"; do
    p=${spec%%=*}
    mkdir -p "$dir/$(dirname "$p")"
    if [ "$p" != "$spec" ]; then
      fx=${spec#*=}
      cp "$DATA/fixtures/$fx" "$dir/$p"
    else
      echo "x" >"$dir/$p"
    fi
    git -C "$dir" add "$p"
  done
  git -C "$dir" commit -q -m change
}

# ---- part 1: the table test
n=0
while IFS='|' read -r name files want; do
  case "$name" in '#'* | '') continue ;; esac
  name=$(echo "$name" | xargs)
  files=$(echo "$files" | xargs)
  want=$(echo "$want" | xargs)
  n=$((n + 1))
  begin "row $name"
  repo=$TMP/row-$n
  new_repo "$repo"
  base=$(git -C "$repo" rev-parse HEAD)
  IFS=',' read -r -a specs <<<"$files"
  commit_files "$repo" "${specs[@]}"
  got=$(cd "$repo" && bash "$SCRIPT" --select "$base" HEAD 2>"$TMP/row-err") || fail "select failed: $(cat "$TMP/row-err")"
  got_names=$(printf '%s\n' "$got" | awk 'NF { print $1 }' | sort | paste -sd, -)
  want_sorted=$(echo "$want" | tr ',' '\n' | sort | paste -sd, -)
  [ "$want" = none ] && want_sorted=""
  [ "$got_names" = "$want_sorted" ] || fail "selected '${got_names:-none}', want '${want_sorted:-none}'"
  if [ -n "$want_sorted" ]; then
    while IFS= read -r line; do
      [ -n "$line" ] || continue
      reason=${line#* }
      [ "$reason" != "$line" ] && [ -n "$reason" ] || fail "no reason in '$line'"
    done <<<"$got"
  fi
  finish
done <"$DATA/rows.txt"

# A deleted tagged file is read at BASE.
begin "row deleted-tagged-go-file"
repo=$TMP/row-deleted
new_repo "$repo"
commit_files "$repo" internal/x/tagged.go=go-build-windows
base=$(git -C "$repo" rev-parse HEAD)
git -C "$repo" rm -q internal/x/tagged.go
git -C "$repo" commit -q -m rm
got=$(cd "$repo" && bash "$SCRIPT" --select "$base" HEAD | awk '{print $1}' | paste -sd, -)
[ "$got" = windows-test ] || fail "selected '$got', want windows-test"
finish

# A file moved out of a Windows-relevant directory still selects (no rename detection).
for mv in internal/procs/x.go release/testdata/stub/r.go internal/credential/c.go; do
  begin "row rename-out-of-$(dirname "$mv")"
  repo=$TMP/row-rename-$(dirname "$mv" | tr / -)
  new_repo "$repo"
  commit_files "$repo" "$mv"
  base=$(git -C "$repo" rev-parse HEAD)
  mkdir -p "$repo/docs"
  git -C "$repo" mv "$mv" docs/moved.txt
  git -C "$repo" commit -q -m move
  got=$(cd "$repo" && bash "$SCRIPT" --select "$base" HEAD | awk '{print $1}' | paste -sd, -)
  [ "$got" = windows-test ] || fail "selected '$got', want windows-test"
  finish
done

# ---- part 2: the hook on stdin and --run
command -v make >/dev/null || { echo "pre-push-selftest: make is not installed" >&2; exit 2; }
RUNNERS=$TMP/runners
mkdir -p "$RUNNERS"
for c in windows-test verify-linux gates-selftest; do
  cat >"$RUNNERS/$c" <<'FAKE'
#!/usr/bin/env bash
c=$(basename "$0")
cat >/dev/null
echo "$c $1" >>"$PP_CALLS"
echo "fake $c ran $1"
svar=PP_SLEEP_${c//-/_}
ivar=PP_IGNORE_TERM_${c//-/_}
[ -z "${!ivar:-}" ] || trap "" TERM
[ -z "${!svar:-}" ] || exec sleep "${!svar}"
rcvar=PP_RC_${c//-/_}
exit "${!rcvar:-0}"
FAKE
  chmod +x "$RUNNERS/$c"
done

# Base commit C0; origin/main is C0 plus a go.sum commit (C1, on main only). feat branches from C0.
HREPO=$TMP/hook-repo
new_repo "$HREPO"
C0=$(git -C "$HREPO" rev-parse HEAD)
commit_files "$HREPO" go.sum
C1=$(git -C "$HREPO" rev-parse HEAD)
git -C "$HREPO" update-ref refs/remotes/origin/main "$C1"
git -C "$HREPO" checkout -q -b feat "$C0"
commit_files "$HREPO" internal/procs/x.go
TIPW=$(git -C "$HREPO" rev-parse HEAD)
commit_files "$HREPO" go.mod
TIPB=$(git -C "$HREPO" rev-parse HEAD) # windows-test and verify-linux
commit_files "$HREPO" scripts/ci-sim.sh
TIPG=$(git -C "$HREPO" rev-parse HEAD) # gates-selftest against TIPB; all three against C0

STATE="" CALLS="" OUT="" RC=0
setup_hook() { # setup_hook NAME [FROM]: fresh state, or the state of case FROM ("again" cases)
  begin "$1"
  STATE=$TMP/state-${2:-$1}
  CALLS=$TMP/calls-$1
  OUT=$TMP/out-$1
  mkdir -p "$STATE"
  : >"$CALLS"
}
run_hook() { # run_hook: the ref lines on stdin
  RC=0
  (cd "$HREPO" && env AGENTMESH_DEV_STATE="$STATE" AGENTMESH_PREPUSH_RUNNERS="$RUNNERS" PP_CALLS="$CALLS" \
    bash "$SCRIPT" origin git@example.com:x/y.git) >"$OUT" 2>&1 || RC=$?
}
run_run() { # run_run [VAR=VALUE]... -- [ARG]...
  local envs=()
  while [ $# -gt 0 ] && [ "$1" != -- ]; do
    envs+=("$1")
    shift
  done
  shift
  RC=0
  (cd "$HREPO" && env AGENTMESH_DEV_STATE="$STATE" AGENTMESH_PREPUSH_RUNNERS="$RUNNERS" PP_CALLS="$CALLS" ${envs[@]+"${envs[@]}"} \
    bash "$SCRIPT" --run "$@") >"$OUT" 2>&1 || RC=$?
}
expect_rc() { [ "$RC" = "$1" ] || fail "exit $RC, want $1 (output: $(tr '\n' ' ' <"$OUT" | head -c 600))"; }
expect_out() { grep -qF -- "$1" "$OUT" || fail "output lacks: $1"; }
expect_line() { grep -qxF -- "$1" "$OUT" || fail "output has no line: $1"; }
expect_no_out() { ! grep -qF -- "$1" "$OUT" || fail "output has: $1"; }
expect_calls() { # expect_calls LINE... : the calls file holds exactly these lines (sorted)
  local want got
  want=$(printf '%s\n' "$@" | sort)
  got=$(sort "$CALLS")
  [ "$want" = "$got" ] || fail "calls: '$(echo "$got" | tr '\n' ';')' want '$(echo "$want" | tr '\n' ';')'"
}
expect_ordered_calls() { # expect_ordered_calls LINE... : the calls file holds these lines in this order
  local want got
  want=$(printf '%s\n' "$@")
  got=$(cat "$CALLS")
  [ "$want" = "$got" ] || fail "calls: '$(echo "$got" | tr '\n' ';')' want '$(echo "$want" | tr '\n' ';')'"
}
expect_no_calls() { [ ! -s "$CALLS" ] || fail "runners were called: $(tr '\n' ';' <"$CALLS")"; }
expect_pass() { [ -f "$STATE/passes/$1/$2" ] || fail "no pass recorded for $1 at $2"; }
expect_no_pass() { [ ! -f "$STATE/passes/$1/$2" ] || fail "a pass is recorded for $1 at $2"; }
expect_no_lock() { [ ! -e "$STATE/gates-selftest.lock.d" ] || fail "the gates lock directory is left behind"; }
make_pass() { mkdir -p "$STATE/passes/$1" && : >"$STATE/passes/$1/$2"; }

# ---- hook cases: the hook runs nothing
setup_hook deletion
run_hook <<<"(delete) $ZERO refs/heads/gone $C1"
expect_rc 0
expect_no_calls
expect_out "deletion"
finish

setup_hook tag-push
run_hook <<<"refs/tags/v1 $TIPB refs/tags/v1 $ZERO"
expect_rc 0
expect_no_calls
expect_out "release preflight covers tags"
finish

setup_hook no-trailing-newline
run_hook < <(printf 'refs/heads/feat %s refs/heads/feat %s' "$TIPW" "$C0")
expect_rc 1
expect_no_calls
expect_out "windows-test at $TIPW: no pass recorded"
finish

setup_hook zero-stdin-lines
run_hook </dev/null
expect_rc 0
expect_no_calls
expect_out "no check selected"
finish

setup_hook nothing-selected
run_hook <<<"refs/heads/feat $C0 refs/heads/feat $C0"
expect_rc 0
expect_no_calls
expect_out "no check selected"
finish

setup_hook malformed-line
run_hook <<<"refs/heads/feat not-a-sha refs/heads/feat $C0"
expect_rc 1
expect_out "malformed"
expect_no_calls
finish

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

setup_hook unknown-local-sha
run_hook <<<"refs/heads/feat 1234567890123456789012345678901234567890 refs/heads/feat $C0"
expect_rc 1
expect_out "not a commit"
expect_no_calls
finish

# Fail-closed (issue #51 item 1): a recorded pass does not open the hook when no base can be
# derived, and the refusal names the two commands that get the push through.
setup_hook new-branch-without-origin-main
git -C "$HREPO" update-ref -d refs/remotes/origin/main
make_pass windows-test "$TIPW"
run_hook <<<"refs/heads/feat $TIPW refs/heads/feat $ZERO"
expect_rc 1
expect_out "refs/heads/feat is new and there is no merge-base of $TIPW with origin/main"
expect_no_out "git fetch"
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
expect_out "git fetch origin"
expect_line "  git fetch origin"
expect_line "  make pre-push-checks TIP=$TIPW BASE=<sha>"
expect_line "  git push --no-verify"
expect_no_calls
git -C "$HREPO" update-ref refs/remotes/origin/main "$C1"
finish

setup_hook new-branch
run_hook <<<"refs/heads/feat $TIPW refs/heads/feat $ZERO"
expect_rc 1
expect_no_calls
expect_out "merge-base with origin/main ($C0)"
expect_out "windows-test at $TIPW: no pass recorded"
expect_line "  make pre-push-checks TIP=$TIPW"
finish

setup_hook unknown-remote-sha
run_hook <<<"refs/heads/feat $TIPW refs/heads/feat 1234567890123456789012345678901234567890"
expect_rc 1
expect_no_calls
expect_out "not present locally"
expect_line "  make pre-push-checks TIP=$TIPW"
finish

setup_hook remote-sha-is-default-base
run_hook <<<"refs/heads/feat $TIPW refs/heads/feat $C0"
expect_rc 1
expect_no_calls
expect_line "  make pre-push-checks TIP=$TIPW"
expect_no_out "BASE="
finish

setup_hook existing-branch-uses-remote-sha
run_hook <<<"refs/heads/feat $TIPB refs/heads/feat $TIPW"
expect_rc 1
expect_no_calls
expect_out "windows-test at $TIPB: no pass recorded"
expect_out "verify-linux at $TIPB: no pass recorded"
expect_line "  make pre-push-checks TIP=$TIPB BASE=$TIPW"
finish

setup_hook existing-branch-without-origin-main
git -C "$HREPO" update-ref -d refs/remotes/origin/main
run_hook <<<"refs/heads/feat $TIPW refs/heads/feat $C0"
expect_rc 1
expect_no_calls
expect_line "  make pre-push-checks TIP=$TIPW BASE=$C0"
git -C "$HREPO" update-ref refs/remotes/origin/main "$C1"
finish

setup_hook two-refs-same-tip
run_hook <<<"refs/heads/feat $TIPW refs/heads/a $C0
refs/heads/feat $TIPW refs/heads/b $C0"
expect_rc 1
expect_no_calls
n=$(grep -cxF "  make pre-push-checks TIP=$TIPW" "$OUT" || true)
[ "$n" = 1 ] || fail "the command line appears $n times, want 1"
finish

setup_hook two-tips
run_hook <<<"refs/heads/feat $TIPW refs/heads/a $C0
refs/heads/feat $TIPB refs/heads/b $C0"
expect_rc 1
expect_no_calls
expect_line "  make pre-push-checks TIP=$TIPW"
expect_line "  make pre-push-checks TIP=$TIPB"
expect_no_out "BASE="
finish

setup_hook all-recorded
make_pass windows-test "$TIPW"
run_hook <<<"refs/heads/feat $TIPW refs/heads/feat $C0"
expect_rc 0
expect_no_calls
expect_out "windows-test at $TIPW: pass recorded"
expect_no_out "make pre-push-checks"
finish

setup_hook partly-recorded
make_pass windows-test "$TIPB"
run_hook <<<"refs/heads/feat $TIPB refs/heads/feat $C0"
expect_rc 1
expect_no_calls
expect_out "verify-linux at $TIPB: no pass recorded"
expect_no_out "windows-test at $TIPB: no pass recorded"
finish

# ---- --run cases
setup_hook run-default-tip
run_run --
expect_rc 0
expect_ordered_calls "windows-test $TIPG" "verify-linux $TIPG" "gates-selftest $TIPG"
expect_pass windows-test "$TIPG"
expect_pass verify-linux "$TIPG"
expect_pass gates-selftest "$TIPG"
grep -qxF "fake gates-selftest ran $TIPG" "$STATE/logs/gates-selftest/$TIPG/run.log" || fail "run.log lacks the fake's line"
expect_no_lock
finish

setup_hook run-already-passed run-default-tip
run_run --
expect_rc 0
expect_no_calls
expect_out "windows-test at $TIPG: already passed"
finish

setup_hook run-explicit-base
run_run -- "$TIPG" "$TIPB"
expect_rc 0
expect_calls "gates-selftest $TIPG"
finish

setup_hook run-nothing-selected
run_run -- "$C0" "$C0"
expect_rc 0
expect_no_calls
expect_out "no check selected"
finish

setup_hook run-tip-on-origin-main
run_run -- "$C1"
expect_rc 0
expect_no_calls
expect_out "no check selected"
finish

setup_hook run-failing-runner
run_run PP_RC_windows_test=1 -- "$TIPB"
expect_rc 1
expect_ordered_calls "windows-test $TIPB" "verify-linux $TIPB"
expect_out "FAILED: windows-test at $TIPB (exit 1); logs: $STATE/logs/windows-test/$TIPB"
expect_out "1 of 2 selected checks failed at $TIPB: windows-test"
expect_no_pass windows-test "$TIPB"
expect_pass verify-linux "$TIPB"
finish

setup_hook run-rerun-after-failure run-failing-runner
run_run -- "$TIPB"
expect_rc 0
expect_calls "windows-test $TIPB"
expect_out "verify-linux at $TIPB: already passed"
finish

setup_hook run-two-failures
run_run PP_RC_windows_test=1 PP_RC_gates_selftest=3 --
expect_rc 1
expect_ordered_calls "windows-test $TIPG" "verify-linux $TIPG" "gates-selftest $TIPG"
expect_out "FAILED: windows-test at $TIPG (exit 1)"
expect_out "FAILED: gates-selftest at $TIPG (exit 3)"
expect_out "2 of 3 selected checks failed at $TIPG: windows-test gates-selftest"
expect_pass verify-linux "$TIPG"
expect_no_pass windows-test "$TIPG"
expect_no_pass gates-selftest "$TIPG"
expect_no_lock
finish

setup_hook run-failing-gates-leaves-no-pass
run_run PP_RC_gates_selftest=1 -- "$TIPG" "$TIPB"
expect_rc 1
expect_out "$STATE/logs/gates-selftest/$TIPG"
expect_no_pass gates-selftest "$TIPG"
expect_no_lock
finish

setup_hook run-gates-timeout
t0=$SECONDS
run_run AGENTMESH_PREPUSH_GATES_TIMEOUT=1 PP_SLEEP_gates_selftest=20 -- "$TIPG" "$TIPB"
elapsed=$((SECONDS - t0))
expect_rc 1
expect_out "(exit 142)"
expect_out "gates-selftest hit its 1 s bound"
expect_out "git worktree prune"
expect_out "docker rm -f agentmesh-ci-sim-selftest"
expect_no_pass gates-selftest "$TIPG"
expect_no_lock
[ "$elapsed" -lt 10 ] || fail "the case took $elapsed s, want under 10"
finish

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

setup_hook run-bad-timeout
run_run AGENTMESH_PREPUSH_GATES_TIMEOUT=abc -- "$TIPG" "$TIPB"
expect_rc 2
expect_out "must be a whole number"
expect_no_calls
finish

setup_hook run-empty-timeout
run_run AGENTMESH_PREPUSH_GATES_TIMEOUT= -- "$TIPG" "$TIPB"
expect_rc 2
expect_out "must be a whole number"
expect_no_calls
finish

setup_hook run-lock-live
mkdir -p "$STATE/gates-selftest.lock.d"
echo "$$" >"$STATE/gates-selftest.lock.d/pid"
run_run -- "$TIPG" "$TIPB"
expect_rc 1
expect_out "already running (PID $$, lock $STATE/gates-selftest.lock.d)"
expect_out "1 of 1 selected checks failed at $TIPG: gates-selftest"
expect_no_calls
[ -d "$STATE/gates-selftest.lock.d" ] || fail "the lock directory was removed"
finish

setup_hook run-lock-stale
(exit 0) &
dead=$!
wait "$dead" || true
mkdir -p "$STATE/gates-selftest.lock.d"
echo "$dead" >"$STATE/gates-selftest.lock.d/pid"
run_run -- "$TIPG" "$TIPB"
expect_rc 0
expect_out "stale"
expect_no_out "selected checks failed"
expect_calls "gates-selftest $TIPG"
expect_no_lock
[ ! -e "$STATE/gates-selftest.lock.d.clearing" ] || fail "the .clearing guard is left behind"
finish

setup_hook run-timeout-zero
run_run AGENTMESH_PREPUSH_GATES_TIMEOUT=0 -- "$TIPG" "$TIPB"
expect_rc 2
expect_out "must be a whole number"
expect_no_calls
finish

# The stale-lock clear is guarded by a second mkdir; a held guard refuses (the race itself is not
# deterministic without a seam, so the guard's presence is what is tested).
setup_hook run-lock-stale-guard-held
(exit 0) &
dead=$!
wait "$dead" || true
mkdir -p "$STATE/gates-selftest.lock.d" "$STATE/gates-selftest.lock.d.clearing"
echo "$dead" >"$STATE/gates-selftest.lock.d/pid"
run_run -- "$TIPG" "$TIPB"
expect_rc 1
expect_out "gates-selftest.lock.d.clearing"
expect_out "1 of 1 selected checks failed at $TIPG: gates-selftest"
expect_no_calls
[ -d "$STATE/gates-selftest.lock.d" ] || fail "the lock directory was removed"
finish

# SIGINT and SIGTERM inside the stale-lock guard window must not leak <lock>.clearing (#60 item 6).
# The seam AGENTMESH_PREPUSH_CLEARING_HOLD makes the run stop inside the window and wait for a file.
for sig in INT TERM; do
  setup_hook "run-lock-stale-signal-$sig"
  (exit 0) &
  dead=$!
  wait "$dead" || true
  mkdir -p "$STATE/gates-selftest.lock.d"
  echo "$dead" >"$STATE/gates-selftest.lock.d/pid"
  hold=$TMP/hold-$sig
  RC=0
  # perl restores SIGINT, which a background job of a non-interactive shell ignores
  # shellcheck disable=SC2016  # perl code, not shell
  (cd "$HREPO" && exec env AGENTMESH_DEV_STATE="$STATE" AGENTMESH_PREPUSH_RUNNERS="$RUNNERS" PP_CALLS="$CALLS" \
    AGENTMESH_PREPUSH_CLEARING_HOLD="$hold" \
    perl -e '$SIG{INT} = "DEFAULT"; exec @ARGV' bash "$SCRIPT" --run "$TIPG" "$TIPB") >"$OUT" 2>&1 &
  runpid=$!
  n=0
  until [ -e "$hold.held" ]; do
    n=$((n + 1))
    if [ "$n" -gt 150 ]; then fail "the run never reached the stale-lock guard"; break; fi
    sleep 0.1
  done
  [ -d "$STATE/gates-selftest.lock.d.clearing" ] || fail "the guard is not held inside the window"
  kill -"$sig" "$runpid" 2>/dev/null || true
  wait "$runpid" || RC=$?
  [ "$RC" != 0 ] || fail "exit 0 after SIG$sig"
  [ ! -e "$STATE/gates-selftest.lock.d.clearing" ] || fail "SIG$sig leaked the .clearing guard"
  expect_no_calls
  finish
done

# SIGTERM to --run alone must not wait for the foreground runner (up to the 5400 s bound): the runner is
# killed, the gates lock and the guard are released.
for tc in windows-test:TIPB:C0:3137 gates-selftest:TIPG:TIPB:3138; do
  IFS=: read -r chk tipv basev secs <<<"$tc"
  setup_hook "run-term-$chk"
  svar=PP_SLEEP_${chk//-/_}
  RC=0
  (cd "$HREPO" && exec env AGENTMESH_DEV_STATE="$STATE" AGENTMESH_PREPUSH_RUNNERS="$RUNNERS" PP_CALLS="$CALLS" \
    "$svar=$secs" bash "$SCRIPT" --run "${!tipv}" "${!basev}") >"$OUT" 2>&1 &
  runpid=$!
  n=0
  until [ -s "$CALLS" ]; do
    n=$((n + 1))
    if [ "$n" -gt 150 ]; then fail "the runner never started"; break; fi
    sleep 0.1
  done
  kill -TERM "$runpid" 2>/dev/null || true
  n=0
  while kill -0 "$runpid" 2>/dev/null; do
    n=$((n + 1))
    if [ "$n" -gt 100 ]; then fail "still running 10 s after SIGTERM"; kill -KILL "$runpid" 2>/dev/null || true; break; fi
    sleep 0.1
  done
  wait "$runpid" || RC=$?
  [ "$RC" = 143 ] || fail "exit $RC after SIGTERM, want 143"
  ! pgrep -f "sleep $secs" >/dev/null || { fail "the runner was left running"; pkill -f "sleep $secs" || true; }
  expect_no_lock
  [ ! -e "$STATE/gates-selftest.lock.d.clearing" ] || fail "the .clearing guard is left behind"
  expect_no_pass "$chk" "${!tipv}"
  finish
done

# A runner that ignores SIGTERM must not hang --run on a signal: stop_child sends TERM, waits
# AGENTMESH_PREPUSH_STOP_GRACE seconds, then KILL (issue #72). Without the bound `wait` never returns.
for chk in windows-test gates-selftest; do
  setup_hook "run-term-ignored-$chk"
  svar=PP_SLEEP_${chk//-/_}
  ivar=PP_IGNORE_TERM_${chk//-/_}
  tipv=TIPB basev=C0
  [ "$chk" = gates-selftest ] && tipv=TIPG basev=TIPB
  RC=0
  (cd "$HREPO" && exec env AGENTMESH_DEV_STATE="$STATE" AGENTMESH_PREPUSH_RUNNERS="$RUNNERS" PP_CALLS="$CALLS" \
    AGENTMESH_PREPUSH_STOP_GRACE=2 "$svar=3141" "$ivar=1" bash "$SCRIPT" --run "${!tipv}" "${!basev}") >"$OUT" 2>&1 &
  runpid=$!
  n=0
  until [ -s "$CALLS" ]; do
    n=$((n + 1))
    if [ "$n" -gt 150 ]; then fail "the runner never started"; break; fi
    sleep 0.1
  done
  kill -TERM "$runpid" 2>/dev/null || true
  n=0
  while kill -0 "$runpid" 2>/dev/null; do
    n=$((n + 1))
    if [ "$n" -gt 80 ]; then fail "still running 8 s after SIGTERM (grace 2 s)"; kill -KILL "$runpid" 2>/dev/null || true; break; fi
    sleep 0.1
  done
  wait "$runpid" || RC=$?
  [ "$RC" = 143 ] || fail "exit $RC after SIGTERM, want 143"
  ! pgrep -f "sleep 3141" >/dev/null || { fail "the runner was left running"; pkill -KILL -f "sleep 3141" || true; }
  expect_no_lock
  expect_no_pass "$chk" "${!tipv}"
  finish
done

setup_hook run-bad-stop-grace
run_run AGENTMESH_PREPUSH_STOP_GRACE=0 -- "$TIPB" "$C0"
expect_rc 2
expect_out "AGENTMESH_PREPUSH_STOP_GRACE must be a whole number"
expect_no_calls
finish

setup_hook run-lock-no-pid
mkdir -p "$STATE/gates-selftest.lock.d"
run_run -- "$TIPG" "$TIPB"
expect_rc 1
expect_out "$STATE/gates-selftest.lock.d"
expect_out "1 of 1 selected checks failed at $TIPG: gates-selftest"
expect_no_calls
finish

setup_hook run-lock-pid-zero
mkdir -p "$STATE/gates-selftest.lock.d"
echo 0 >"$STATE/gates-selftest.lock.d/pid"
run_run -- "$TIPG" "$TIPB"
expect_rc 1
expect_out "holds no PID"
expect_out "1 of 1 selected checks failed at $TIPG: gates-selftest"
expect_no_calls
finish

# A pass that cannot be recorded is a failure, not a pass (a file stands where passes/ belongs).
setup_hook run-pass-unrecordable
: >"$STATE/passes"
run_run -- "$TIPB"
expect_rc 1
expect_out "pass not recorded"
expect_out "2 of 2 selected checks failed at $TIPB: windows-test verify-linux"
expect_no_out "passed at"
expect_no_pass windows-test "$TIPB"
finish

setup_hook run-gates-pass-unrecordable
: >"$STATE/passes"
run_run -- "$TIPG" "$TIPB"
expect_rc 1
expect_out "pass not recorded"
expect_out "1 of 1 selected checks failed at $TIPG: gates-selftest"
expect_no_out "passed at"
expect_no_lock
finish

setup_hook run-without-origin-main
git -C "$HREPO" update-ref -d refs/remotes/origin/main
run_run -- "$TIPW"
expect_rc 1
expect_out "BASE="
expect_no_calls
run_run -- "$TIPW" "$C0"
expect_rc 0
expect_calls "windows-test $TIPW"
git -C "$HREPO" update-ref refs/remotes/origin/main "$C1"
finish

setup_hook run-bad-tip
run_run -- nope
expect_rc 2
expect_out "TIP 'nope' is not a commit"
expect_no_calls
finish

setup_hook run-bad-base
run_run -- "$TIPW" nope
expect_rc 2
expect_out "BASE 'nope' is not a commit"
expect_no_calls
finish

setup_hook run-three-arguments
run_run -- "$TIPW" "$C0" extra
expect_rc 2
expect_out "usage: pre-push.sh --run"
expect_no_calls
finish

# The command the hook prints, run verbatim, records what the hook looks for.
round_trip() { # round_trip NAME REFLINE WANT_BASE_IN_COMMAND(0|1)
  local cmd tip base w
  setup_hook "$1"
  run_hook <<<"$2"
  expect_rc 1
  expect_no_calls
  cmd=$(sed -n 's/^  make pre-push-checks //p' "$OUT")
  [ "$(printf '%s\n' "$cmd" | grep -c .)" = 1 ] || fail "want one command line, got: $cmd"
  tip="" base=""
  for w in $cmd; do
    case "$w" in TIP=*) tip=${w#TIP=} ;; BASE=*) base=${w#BASE=} ;; esac
  done
  [ -n "$tip" ] || fail "no TIP= in: $cmd"
  if [ "$3" = 1 ]; then [ -n "$base" ] || fail "no BASE= in: $cmd"; else [ -z "$base" ] || fail "BASE= in: $cmd"; fi
  run_run -- "$tip" ${base:+"$base"}
  expect_rc 0
  : >"$CALLS"
  run_hook <<<"$2"
  expect_rc 0
  expect_no_calls
  expect_no_out "make pre-push-checks"
  finish
}
round_trip round-trip-default-base "refs/heads/feat $TIPB refs/heads/feat $C0" 0
round_trip round-trip-explicit-base "refs/heads/feat $TIPB refs/heads/feat $TIPW" 1

setup_hook make-target-maps-to-run
RC=0
{
  env -u MAKEFLAGS -u MAKELEVEL -u TIP -u BASE make -n -C "$ROOT" pre-push-checks TIP=aaa BASE=bbb
  env -u MAKEFLAGS -u MAKELEVEL -u TIP -u BASE make -n -C "$ROOT" pre-push-checks
} >"$OUT" 2>&1 || RC=$?
expect_rc 0
expect_out "bash scripts/pre-push.sh --run aaa bbb"
expect_out "bash scripts/pre-push.sh --run HEAD"
finish

# ---- --hooks-check and option handling
hc() { # hc [VAR=VALUE]... : run --hooks-check in a fresh repository, set RC, fill OUT
  RC=0
  (cd "$TMP/hc-repo" && env "$@" bash "$SCRIPT" --hooks-check) >"$OUT" 2>&1 || RC=$?
}
new_repo "$TMP/hc-repo"
begin "hooks-check unset"
OUT=$TMP/out-hc1
hc
expect_rc 1
expect_out "run: git config core.hooksPath .githooks"
finish
begin "hooks-check wrong value"
OUT=$TMP/out-hc2
git -C "$TMP/hc-repo" config core.hooksPath other
hc
expect_rc 1
expect_out "run: git config core.hooksPath .githooks"
finish
begin "hooks-check set"
OUT=$TMP/out-hc3
git -C "$TMP/hc-repo" config core.hooksPath .githooks
hc
expect_rc 0
finish
begin "hooks-check in GitHub Actions"
OUT=$TMP/out-hc4
git -C "$TMP/hc-repo" config --unset core.hooksPath
hc GITHUB_ACTIONS=true
expect_rc 0
finish
begin "hooks-check outside a repository"
OUT=$TMP/out-hc5
RC=0
mkdir -p "$TMP/norepo"
(cd "$TMP/norepo" && GIT_CEILING_DIRECTORIES=$TMP bash "$SCRIPT" --hooks-check) >"$OUT" 2>&1 || RC=$?
expect_rc 1
finish

begin "unknown option"
OUT=$TMP/out-opt
RC=0
(cd "$HREPO" && bash "$SCRIPT" --bogus) >"$OUT" 2>&1 || RC=$?
expect_rc 2
finish
begin "select with a bad commit"
RC=0
(cd "$HREPO" && bash "$SCRIPT" --select nope HEAD) >"$OUT" 2>&1 || RC=$?
expect_rc 2
finish
begin "select with missing arguments"
RC=0
(cd "$HREPO" && bash "$SCRIPT" --select HEAD) >"$OUT" 2>&1 || RC=$?
expect_rc 2
finish

echo "cases: $((PASSED + FAILED)) passed: $PASSED failed: $FAILED"
if [ "$FAILED" -ne 0 ]; then
  echo "failed:$FAILED_NAMES"
  echo "kept: $TMP"
  exit 1
fi
