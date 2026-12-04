#!/usr/bin/env bash
# verify-linux-selftest.sh: tests scripts/verify-linux.sh against a fake docker
# (scripts/testdata/verify-linux/docker, Definition of Done C). No Docker is
# touched. Prints only `cases: N passed: N failed: N` and the failed case names;
# a failed case's files stay in the temporary directory named on failure.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
SCRIPT=$ROOT/scripts/verify-linux.sh
FAKE=$ROOT/scripts/testdata/verify-linux/docker
[ -f "$SCRIPT" ] || { echo "verify-linux-selftest: $SCRIPT does not exist" >&2; exit 2; }
SHA=$(git -C "$ROOT" rev-parse HEAD)

TMP=$(mktemp -d "${TMPDIR:-/tmp}/verify-linux-selftest.XXXXXX")
KEEP=0
trap '[ "$KEEP" = 1 ] || rm -rf "$TMP"' EXIT

PASSED=0 FAILED=0 FAILED_NAMES="" CASE="" CASE_FAILS=""
CDIR="" STATE="" CALLS="" OUT="" ERR="" RC=0

fail() { CASE_FAILS="$CASE_FAILS
  $*"; }
setup_case() {
  CASE=$1 CASE_FAILS=""
  CDIR=$TMP/$1 STATE=$CDIR/state CALLS=$CDIR/calls.log OUT=$CDIR/stdout ERR=$CDIR/stderr
  mkdir -p "$STATE"
  : >"$CALLS"
}
run_script() { # [env VAR=VALUE]...
  RC=0
  env AGENTMESH_DEV_STATE="$STATE" AGENTMESH_DOCKER="$FAKE" VL_CALLS="$CALLS" \
    AGENTMESH_VERIFY_LINUX_PG_TRIES=3 AGENTMESH_VERIFY_LINUX_POLL_SECONDS=0 \
    "$@" bash "$SCRIPT" HEAD >"$OUT" 2>"$ERR" || RC=$?
}
expect_rc() { [ "$RC" = "$1" ] || fail "exit $RC, want $1 (stderr: $(head -c 300 "$ERR" | tr '\n' ' '))"; }
expect_msg() { cat "$OUT" "$ERR" | grep -qF -- "$1" || fail "output lacks: $1"; }
expect_out() { grep -qF -- "$1" "$OUT" || fail "stdout lacks: $1"; }
expect_call() { grep -qE -- "$1" "$CALLS" || fail "no docker call matching: $1"; }
expect_no_call() { ! grep -qE -- "$1" "$CALLS" || fail "unexpected docker call matching: $1"; }
expect_cleanup() {
  expect_call '^rm -f agentmesh-verify-linux-test-[0-9]+ agentmesh-verify-linux-pg-[0-9]+'
  expect_call '^network rm agentmesh-verify-linux-[0-9]+$'
}
expect_pass() { [ -f "$STATE/passes/verify-linux/$SHA" ] || fail "no pass recorded"; }
expect_no_pass() { [ ! -e "$STATE/passes/verify-linux/$SHA" ] || fail "a pass is recorded"; }
finish_case() {
  if [ -z "$CASE_FAILS" ]; then
    PASSED=$((PASSED + 1))
  else
    FAILED=$((FAILED + 1)) FAILED_NAMES="$FAILED_NAMES $CASE" KEEP=1
    printf '%s\n' "$CASE_FAILS" >"$CDIR/failures"
  fi
}

case_docker_down() {
  setup_case docker-down
  run_script VL_INFO_FAIL=1
  expect_rc 2
  expect_msg "Docker"
  expect_no_call '^network create'
  expect_no_pass
  finish_case
}
case_pg_never_ready() {
  setup_case pg-never-ready
  run_script VL_PG_NEVER_READY=1
  expect_rc 3
  expect_msg "Postgres"
  expect_no_call 'make test'
  expect_cleanup
  expect_no_pass
  finish_case
}
case_test_fails() {
  setup_case test-fails
  run_script VL_TEST_RC=2 'VL_TEST_LOG=--- FAIL: TestBar (0.01s)
FAIL	example.com/pkg	0.1s'
  expect_rc 1
  expect_out "TestBar"
  expect_out "example.com/pkg"
  expect_cleanup
  expect_no_pass
  finish_case
}
case_container_cannot_run() {
  setup_case container-cannot-run
  run_script VL_TEST_RC=125
  expect_rc 3
  expect_cleanup
  expect_no_pass
  finish_case
}
case_happy() {
  setup_case happy
  run_script
  expect_rc 0
  expect_out "result: passed"
  expect_pass
  expect_cleanup
  expect_call '^network create agentmesh-verify-linux-[0-9]+$'
  expect_call 'cgr\.dev/chainguard/postgres:latest@sha256:0926ac72'
  expect_call 'POSTGRES_USER=agentmesh'
  expect_call '--platform linux/arm64'
  expect_call 'golang:1\.27\.3-bookworm@sha256:[0-9a-f]{64} make test test-conformance'
  expect_call ':/src:ro'
  expect_call 'agentmesh-verify-linux-gomod:/go/pkg/mod'
  expect_call 'agentmesh-verify-linux-gocache:/root/.cache/go-build'
  expect_call 'AGENTMESH_TEST_POSTGRES_DSN=postgres://agentmesh:agentmesh@agentmesh-verify-linux-pg-[0-9]+:5432/agentmesh\?sslmode=disable'
  expect_call 'GOFLAGS=-buildvcs=false'
  expect_no_call 'docker\.sock'
  [ -s "$STATE/logs/verify-linux/$SHA/test.log" ] || fail "no test.log"
  finish_case
}
case_second_run_reruns() {
  setup_case second-run-reruns
  run_script
  expect_pass
  : >"$CALLS"
  run_script
  expect_rc 0
  expect_call 'make test test-conformance'
  expect_pass
  # A failing rerun clears the earlier pass.
  run_script VL_TEST_RC=1
  expect_rc 1
  expect_no_pass
  finish_case
}
case_timeout() {
  setup_case timeout
  run_script AGENTMESH_VERIFY_LINUX_RUN_TIMEOUT=1 VL_TEST_SLEEP=5
  expect_rc 3
  expect_msg "timed out"
  expect_cleanup
  expect_no_pass
  finish_case
}
plant_files() {
  mkdir -p "$STATE/passes/verify-linux" "$STATE/logs/verify-linux/$SHA"
  : >"$STATE/passes/verify-linux/$SHA"
  echo live >"$STATE/logs/verify-linux/$SHA/test.log"
}
expect_planted() {
  [ -f "$STATE/passes/verify-linux/$SHA" ] || fail "a refused run deleted the recorded pass"
  [ "$(cat "$STATE/logs/verify-linux/$SHA/test.log" 2>/dev/null)" = live ] || fail "a refused run wiped the live run's log"
}
case_live_lock() {
  setup_case live-lock
  plant_files
  echo "$$ $(date +%s)" >"$STATE/verify-linux-$SHA.lock"
  run_script
  expect_rc 2
  expect_msg "$$"
  expect_no_call '^network create'
  [ -f "$STATE/verify-linux-$SHA.lock" ] || fail "the live run's lock was removed"
  expect_planted
  finish_case
}
case_stale_lock() {
  setup_case stale-lock
  bash -c 'exit 0' &
  local dead=$!
  wait "$dead" || true
  echo "$dead 1700000000" >"$STATE/verify-linux-$SHA.lock"
  run_script
  expect_rc 0
  expect_pass
  [ ! -e "$STATE/verify-linux-$SHA.lock" ] || fail "lock remains"
  [ ! -e "$STATE/verify-linux-$SHA.lock.d" ] || fail "mutex remains"
  finish_case
}
case_bad_lock() {
  setup_case bad-lock
  plant_files
  echo "not a lock" >"$STATE/verify-linux-$SHA.lock"
  run_script
  expect_rc 2
  expect_msg "verify-linux-$SHA.lock"
  expect_planted
  finish_case
}
case_bad_commit() {
  setup_case bad-commit
  RC=0
  env AGENTMESH_DEV_STATE="$STATE" AGENTMESH_DOCKER="$FAKE" VL_CALLS="$CALLS" \
    bash "$SCRIPT" no-such-commit >"$OUT" 2>"$ERR" || RC=$?
  expect_rc 2
  expect_msg "no-such-commit"
  expect_no_call '.'
  finish_case
}

case_reused_pid_lock() {
  # A live PID that started after the lock's start time is a reused PID: the lock is stale (issue #49 minor 1).
  setup_case reused-pid-lock
  echo "$$ 1700000000" >"$STATE/verify-linux-$SHA.lock"
  run_script
  expect_rc 0
  expect_msg "stale lock of PID $$"
  expect_pass
  [ ! -e "$STATE/verify-linux-$SHA.lock" ] || fail "lock remains"
  finish_case
}
case_other_user_lock() {
  # PID 1 belongs to another user: kill -0 fails with EPERM, yet the process is live (issue #50 minor 4).
  setup_case other-user-lock
  plant_files
  echo "1 $(date +%s)" >"$STATE/verify-linux-$SHA.lock"
  run_script
  expect_rc 2
  expect_msg "PID 1;"
  expect_no_call '^network create'
  expect_planted
  finish_case
}
case_mutex_timeout() {
  setup_case mutex-timeout
  plant_files
  mkdir "$STATE/verify-linux-$SHA.lock.d"
  run_script AGENTMESH_DEV_MUTEX_TRIES=2
  expect_rc 2
  expect_msg "cannot take $STATE/verify-linux-$SHA.lock.d"
  expect_no_call '^network create'
  [ -d "$STATE/verify-linux-$SHA.lock.d" ] || fail "the other run's mutex was removed"
  expect_planted
  finish_case
}
case_non_test_failure() {
  # make exits 2 with no failing test (a download or compile error): the summary says so and shows the log tail (issue #50 minor 1).
  setup_case non-test-failure
  run_script VL_TEST_RC=2 'VL_TEST_LOG=go: downloading example.com/x v1.0.0
dial tcp: lookup proxy.golang.org: no such host'
  expect_rc 1
  expect_out "no failed test or package found"
  expect_out "dial tcp: lookup proxy.golang.org"
  expect_cleanup
  expect_no_pass
  finish_case
}
case_sigterm() {
  # SIGTERM to the script alone must not wait for the test container (issue #50 minor 2).
  setup_case sigterm
  rm -f "$CALLS.removed"
  env AGENTMESH_DEV_STATE="$STATE" AGENTMESH_DOCKER="$FAKE" VL_CALLS="$CALLS" VL_TEST_SLEEP=30 \
    AGENTMESH_VERIFY_LINUX_PG_TRIES=3 AGENTMESH_VERIFY_LINUX_POLL_SECONDS=0 \
    bash "$SCRIPT" HEAD >"$OUT" 2>"$ERR" &
  local pid=$! n=0
  until grep -q 'make test' "$CALLS" 2>/dev/null; do
    n=$((n + 1))
    if [ "$n" -gt 150 ]; then fail "the test container never started"; break; fi
    sleep 0.1
  done
  kill -TERM "$pid" 2>/dev/null || true
  n=0
  while kill -0 "$pid" 2>/dev/null; do
    n=$((n + 1))
    if [ "$n" -gt 100 ]; then fail "the script was still running 10 s after SIGTERM"; kill -KILL "$pid" 2>/dev/null || true; break; fi
    sleep 0.1
  done
  RC=0
  wait "$pid" || RC=$?
  expect_rc 143
  expect_cleanup
  expect_no_pass
  [ ! -e "$STATE/verify-linux-$SHA.lock" ] || fail "lock remains"
  finish_case
}
case_term_ignoring_child_is_killed() {
  # A child that ignores TERM must not hold the runner past AGENTMESH_STOP_GRACE (issue #74).
  setup_case term-ignoring-child-is-killed
  env AGENTMESH_DEV_STATE="$STATE" AGENTMESH_DOCKER="$FAKE" VL_CALLS="$CALLS" VL_TEST_SLEEP=60 VL_TEST_IGNORE_TERM=1 \
    AGENTMESH_STOP_GRACE=2 AGENTMESH_VERIFY_LINUX_PG_TRIES=3 AGENTMESH_VERIFY_LINUX_POLL_SECONDS=0 \
    bash "$SCRIPT" HEAD >"$OUT" 2>"$ERR" &
  local pid=$! n=0
  until [ -s "$CALLS.pid" ]; do
    n=$((n + 1))
    if [ "$n" -gt 150 ]; then fail "the test container never started"; break; fi
    sleep 0.1
  done
  kill -TERM "$pid" 2>/dev/null || true
  n=0
  while kill -0 "$pid" 2>/dev/null; do
    n=$((n + 1))
    if [ "$n" -gt 100 ]; then fail "the script was still running 10 s after SIGTERM"; kill -KILL "$pid" 2>/dev/null || true; break; fi
    sleep 0.1
  done
  RC=0
  wait "$pid" || RC=$?
  expect_rc 143
  expect_cleanup
  if [ -s "$CALLS.pid" ]; then
    local cp
    cp=$(cat "$CALLS.pid")
    if kill -0 "$cp" 2>/dev/null; then fail "the TERM-ignoring child $cp is still running"; kill -KILL "$cp" 2>/dev/null || true; fi
  fi
  finish_case
}
case_invalid_stop_grace_is_refused() {
  setup_case invalid-stop-grace-is-refused
  local v
  for v in abc -1 1.5; do
    run_script AGENTMESH_STOP_GRACE="$v"
    expect_rc 2
    expect_msg "AGENTMESH_STOP_GRACE"
    expect_no_call '^network create'
  done
  finish_case
}
case_bad_mutex_tries() {
  setup_case bad-mutex-tries
  run_script AGENTMESH_DEV_MUTEX_TRIES=abc
  expect_rc 2
  expect_msg "AGENTMESH_DEV_MUTEX_TRIES"
  expect_no_call '^network create'
  finish_case
}
case_zero_pid_lock() {
  setup_case zero-pid-lock
  echo "0 $(date +%s)" >"$STATE/verify-linux-$SHA.lock"
  run_script
  expect_rc 2
  expect_msg "is not a lock this script wrote"
  expect_no_call '^network create'
  finish_case
}
case_dash_commit() {
  setup_case dash-commit
  RC=0
  env AGENTMESH_DEV_STATE="$STATE" AGENTMESH_DOCKER="$FAKE" VL_CALLS="$CALLS" \
    bash "$SCRIPT" --exec-path=/x >"$OUT" 2>"$ERR" || RC=$?
  expect_rc 2
  expect_msg "must not start with '-'"
  expect_no_call '.'
  finish_case
}

# --- tree mode (--tree): the working tree in the container, streamed output, nothing recorded ---
# make_repo: a fixture repository holding copies of the script and its library, so ROOT is the fixture.
make_repo() {
  REPO=$CDIR/repo
  mkdir -p "$REPO/scripts/lib" "$REPO/sub"
  cp "$SCRIPT" "$REPO/scripts/verify-linux.sh"
  cp "$ROOT/scripts/lib/devstate.sh" "$REPO/scripts/lib/devstate.sh"
  echo tracked >"$REPO/a.txt"
  echo gone >"$REPO/gone.txt"
  echo ignored-pattern >"$REPO/.gitignore"
  echo sub >"$REPO/sub/b.txt"
  git -C "$REPO" init -q
  git -C "$REPO" add -A
  git -C "$REPO" -c user.name=t -c user.email=t@example.com commit -q -m fixture
}
run_tree() { # run_tree [env VAR=VALUE]... -- ARGS...
  RC=0
  local envs=()
  while [ $# -gt 0 ] && [ "$1" != -- ]; do envs+=("$1"); shift; done
  shift
  env AGENTMESH_DEV_STATE="$STATE" AGENTMESH_DOCKER="$FAKE" VL_CALLS="$CALLS" \
    AGENTMESH_VERIFY_LINUX_PG_TRIES=3 AGENTMESH_VERIFY_LINUX_POLL_SECONDS=0 \
    ${envs[@]+"${envs[@]}"} bash "$REPO/scripts/verify-linux.sh" "$@" >"$OUT" 2>"$ERR" || RC=$?
}
expect_no_pass_any() { [ -z "$(find "$STATE/passes" -type f 2>/dev/null)" ] || fail "a pass is recorded"; }
expect_snapshot_gone() { [ -z "$(find "${TMPDIR:-/tmp}" -maxdepth 1 -name 'verify-linux.*' -newer "$CDIR/.start" 2>/dev/null)" ] || fail "a snapshot directory remains"; }
tree_case() { setup_case "$1"; make_repo; : >"$CDIR/.start"; sleep 1; }

case_tree_ok() {
  tree_case tree-ok
  run_tree -- --tree
  expect_rc 0
  expect_out "ok"
  expect_out "verify-linux: tree OK"
  [ "$(tail -n 1 "$OUT")" = "verify-linux: tree OK" ] || fail "stdout does not end with the verdict"
  [ "$(grep -c '^run .*--name agentmesh-verify-linux-test-' "$CALLS")" = 1 ] || fail "not exactly one test container run"
  expect_call '^run .* -v [^ ]+:/src:ro .* make test test-conformance$'
  expect_call 'POSTGRES_USER=agentmesh'
  expect_call '-e AGENTMESH_TEST_POSTGRES_DSN=postgres://agentmesh:agentmesh@agentmesh-verify-linux-pg-[0-9]+:5432/'
  expect_no_pass_any
  expect_cleanup
  expect_snapshot_gone
  finish_case
}
case_tree_snapshot() {
  tree_case tree-snapshot
  echo edited >"$REPO/a.txt"
  echo new >"$REPO/untracked.txt"
  echo ignored-pattern >"$REPO/ignored-pattern"
  rm "$REPO/gone.txt"
  run_tree -- --tree
  expect_rc 0
  grep -qxF ./untracked.txt "$CALLS.files" || fail "the untracked file is not in the snapshot"
  grep -qxF ./sub/b.txt "$CALLS.files" || fail "a tracked file in a directory is not in the snapshot"
  grep -qxF ./ignored-pattern "$CALLS.files" && fail "the ignored file is in the snapshot"
  grep -qxF ./gone.txt "$CALLS.files" && fail "the deleted file is in the snapshot"
  grep -q '^\./\.git/' "$CALLS.files" && fail "the snapshot has a .git"
  [ "$(cat "$CALLS.src/a.txt" 2>/dev/null)" = edited ] || fail "the edit is not in the snapshot"
  finish_case
}
case_tree_fail() {
  tree_case tree-fail
  run_tree VL_TEST_RC=1 'VL_TEST_LOG=--- FAIL: TestBar (0.01s)' -- --tree
  expect_rc 1
  [ "$(tail -n 1 "$OUT")" = "verify-linux: tree FAILED" ] || fail "stdout does not end with FAILED"
  expect_out "--- FAIL: TestBar"
  expect_cleanup
  expect_no_pass_any
  expect_snapshot_gone
  finish_case
}
case_tree_infrastructure() {
  tree_case tree-infrastructure
  run_tree VL_TEST_RC=125 -- --tree
  expect_rc 3
  expect_cleanup
  finish_case
}
case_tree_command() {
  tree_case tree-command
  run_tree -- --tree -- go test ./x
  expect_rc 0
  expect_call 'go test \./x$'
  expect_no_call 'make test test-conformance'
  finish_case
}
case_tree_log() {
  tree_case tree-log
  run_tree 'VL_TEST_LOG=line from the container' -- --tree --log "$CDIR/out/F"
  expect_rc 0
  grep -qxF 'line from the container' "$CDIR/out/F" 2>/dev/null || fail "the log lacks the container's output"
  finish_case
}
case_tree_default_log() {
  tree_case tree-default-log
  run_tree 'VL_TEST_LOG=line from the container' -- --tree
  expect_rc 0
  grep -qxF 'line from the container' "$STATE"/logs/verify-linux/tree/*.log 2>/dev/null || fail "no log under <state>/logs/verify-linux/tree"
  finish_case
}
case_tree_dsn() {
  tree_case tree-dsn
  run_tree AGENTMESH_TEST_POSTGRES_DSN=postgres://u:pw@127.0.0.1:5433/db -- --tree
  expect_rc 0
  expect_no_call '^run -d'
  expect_no_call 'cgr\.dev/chainguard/postgres'
  [ "$(cat "$CALLS.dsn" 2>/dev/null)" = postgres://u:pw@host.docker.internal:5433/db ] || fail "the container saw '$(cat "$CALLS.dsn" 2>/dev/null)'"
  grep -q pw "$CALLS" && fail "a recorded argument contains the password"
  expect_call '^run .*--add-host host\.docker\.internal:host-gateway'
  expect_call ' -e AGENTMESH_TEST_POSTGRES_DSN '
  expect_cleanup
  finish_case
}
case_tree_dsn_localhost() {
  tree_case tree-dsn-localhost
  run_tree 'AGENTMESH_TEST_POSTGRES_DSN=postgres://agentmesh:agentmesh@localhost:1/agentmesh?sslmode=disable&connect_timeout=2' -- --tree
  expect_rc 0
  [ "$(cat "$CALLS.dsn" 2>/dev/null)" = 'postgres://agentmesh:agentmesh@host.docker.internal:1/agentmesh?sslmode=disable&connect_timeout=2' ] || fail "the container saw '$(cat "$CALLS.dsn" 2>/dev/null)'"
  finish_case
}
case_tree_dsn_remote() {
  tree_case tree-dsn-remote
  run_tree AGENTMESH_TEST_POSTGRES_DSN=postgres://u:pw@db.example:5432/db -- --tree
  expect_rc 0
  expect_no_call '^run -d'
  [ "$(cat "$CALLS.dsn" 2>/dev/null)" = postgres://u:pw@db.example:5432/db ] || fail "the container saw '$(cat "$CALLS.dsn" 2>/dev/null)'"
  expect_no_call 'add-host'
  finish_case
}
case_tree_dsn_form() {
  tree_case tree-dsn-form
  run_tree 'AGENTMESH_TEST_POSTGRES_DSN=host=127.0.0.1 user=u' -- --tree
  expect_rc 2
  expect_msg "AGENTMESH_TEST_POSTGRES_DSN must be a postgres:// URL"
  expect_no_call '^run'
  finish_case
}
case_tree_overlap() {
  tree_case tree-overlap
  local o1=$CDIR/o1 o2=$CDIR/o2 r1=0 r2=0 p1 p2
  env AGENTMESH_DEV_STATE="$STATE" AGENTMESH_DOCKER="$FAKE" VL_CALLS="$CALLS" VL_TEST_SLEEP=1 VL_NO_SNAPSHOT=1 \
    AGENTMESH_VERIFY_LINUX_PG_TRIES=3 AGENTMESH_VERIFY_LINUX_POLL_SECONDS=0 \
    bash "$REPO/scripts/verify-linux.sh" --tree >"$o1" 2>&1 &
  p1=$!
  env AGENTMESH_DEV_STATE="$STATE" AGENTMESH_DOCKER="$FAKE" VL_CALLS="$CALLS" VL_TEST_SLEEP=1 VL_NO_SNAPSHOT=1 \
    AGENTMESH_VERIFY_LINUX_PG_TRIES=3 AGENTMESH_VERIFY_LINUX_POLL_SECONDS=0 \
    bash "$REPO/scripts/verify-linux.sh" --tree >"$o2" 2>&1 &
  p2=$!
  wait "$p1" || r1=$?
  wait "$p2" || r2=$?
  [ "$r1" = 0 ] && [ "$r2" = 0 ] || fail "overlapping runs exited $r1 and $r2: $(head -c 300 "$o1" "$o2" | tr '\n' ' ')"
  [ "$(grep -c '^network create ' "$CALLS")" = 2 ] || fail "two runs did not create two networks"
  [ "$(grep '^network create ' "$CALLS" | sort -u | wc -l | tr -d ' ')" = 2 ] || fail "two runs shared a network name"
  finish_case
}
case_tree_term() {
  tree_case tree-term
  rm -f "$CALLS.removed"
  env AGENTMESH_DEV_STATE="$STATE" AGENTMESH_DOCKER="$FAKE" VL_CALLS="$CALLS" VL_TEST_SLEEP=30 \
    AGENTMESH_VERIFY_LINUX_PG_TRIES=3 AGENTMESH_VERIFY_LINUX_POLL_SECONDS=0 \
    bash "$REPO/scripts/verify-linux.sh" --tree >"$OUT" 2>"$ERR" &
  local pid=$! n=0
  until grep -q 'make test' "$CALLS" 2>/dev/null; do
    n=$((n + 1))
    if [ "$n" -gt 150 ]; then fail "the test container never started"; break; fi
    sleep 0.1
  done
  kill -TERM "$pid" 2>/dev/null || true
  n=0
  while kill -0 "$pid" 2>/dev/null; do
    n=$((n + 1))
    if [ "$n" -gt 100 ]; then fail "the script was still running 10 s after SIGTERM"; kill -KILL "$pid" 2>/dev/null || true; break; fi
    sleep 0.1
  done
  RC=0
  wait "$pid" || RC=$?
  expect_rc 143
  expect_cleanup
  expect_no_pass_any
  expect_snapshot_gone
  finish_case
}
case_tree_usage() {
  tree_case tree-usage
  run_tree -- --tree extra
  expect_rc 2
  run_tree -- --log "$CDIR/F"
  expect_rc 2
  expect_msg "--log needs --tree"
  run_tree -- --tree --log
  expect_rc 2
  run_tree -- --tree --
  expect_rc 2
  run_tree -- HEAD extra
  expect_rc 2
  expect_no_call '.'
  finish_case
}

for c in docker_down pg_never_ready test_fails container_cannot_run timeout live_lock stale_lock bad_lock happy second_run_reruns bad_commit reused_pid_lock other_user_lock mutex_timeout non_test_failure sigterm term_ignoring_child_is_killed invalid_stop_grace_is_refused dash_commit bad_mutex_tries zero_pid_lock tree_ok tree_snapshot tree_fail tree_infrastructure tree_command tree_log tree_default_log tree_dsn tree_dsn_localhost tree_dsn_remote tree_dsn_form tree_overlap tree_term tree_usage; do
  "case_$c"
done

echo "cases: $((PASSED + FAILED)) passed: $PASSED failed: $FAILED"
if [ "$FAILED" -gt 0 ]; then
  echo "failed:$FAILED_NAMES"
  echo "details: $TMP/<case>/failures"
  exit 1
fi
