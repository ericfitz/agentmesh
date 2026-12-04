#!/usr/bin/env bash
# verify-linux.sh [COMMIT]: run `make test test-conformance` of COMMIT (default HEAD)
# in a linux/arm64 container with a sibling Postgres (local CI spec section 4).
# `git archive` of COMMIT is extracted to a temp directory and mounted read-only at
# /src, so a package that writes into the tree fails (that is a finding, not a
# reason for a writable mount). No Docker socket goes into the test container.
#
# verify-linux.sh --tree [--log FILE] [-- COMMAND...]: the same container for the working tree
# (ADR 0030 addendum of 2026-12-04, decision 13: on a host that is not Linux the server tests run
# here: `make test-linux`, `make test-server`, `make check-gates`). The snapshot is the files
# `git ls-files -co --exclude-standard` names that exist (edits and untracked files in; ignored and
# deleted files out; no .git), mounted read-only at /src. COMMAND (default `make test
# test-conformance`) runs there. The container's output streams to standard output and to FILE
# (default <state dir>/logs/verify-linux/tree/<pid>.log); the last line is `verify-linux: tree OK`
# or `verify-linux: tree FAILED`. Exit 0 the command passed; 1 it failed; 2 usage or a precondition;
# 3 infrastructure. No pass is recorded and no per-commit lock is taken (a pass is a fact about a
# commit). Postgres: the sibling container, unless the caller's AGENTMESH_TEST_POSTGRES_DSN (a
# postgres:// URL) is set: then none is started, the variable goes into the container by name (the
# value never appears in an argument) and a host of 127.0.0.1 or localhost becomes
# host.docker.internal (what scripts/ci-gate-negative.sh and scripts/ci-sim.sh need on a Mac).
#
# Runner contract (docs/superpowers/plans/2026-11-15-local-ci.md):
#   exit 0  make test and test-conformance passed
#   exit 1  they failed (failed test names are in the summary)
#   exit 2  usage or a precondition failed (Docker, tool, commit)
#   exit 3  infrastructure failure (Postgres never ready, container could not run, timeout)
# stdout carries only the summary; messages go to stderr; the full log is
# <state dir>/logs/verify-linux/<sha>/test.log.
#
# Seams: AGENTMESH_DOCKER (default docker), AGENTMESH_DEV_STATE (state dir),
# AGENTMESH_VERIFY_LINUX_PG_TRIES (60 readiness polls), AGENTMESH_VERIFY_LINUX_POLL_SECONDS (1),
# AGENTMESH_VERIFY_LINUX_RUN_TIMEOUT (3000 s for the test container), AGENTMESH_DEV_MUTEX_TRIES (50),
# AGENTMESH_STOP_GRACE (30, whole seconds: after a TERM, how long the cleanup waits for the test
# container's client before a KILL; 0 kills at once; a non-number is exit 2).
#
# State (Definition of Done D): a second run clears the commit's logs and recorded
# pass first and reruns (the record is for the hook, not for this script). Runs
# overlap safely (same commit: the second is refused, exit 2, naming the first's PID; a dead
# holder's lock, or one whose PID a younger process reused, is cleared): names carry the PID,
# and the Go module and build caches are the
# named volumes agentmesh-verify-linux-gomod and -gocache (kept between runs; Go's
# caches tolerate concurrent use). A killed run (SIGKILL) leaves its two containers
# and network; they are named agentmesh-verify-linux-*-<pid> and are removed by hand.
# Tree mode: a second run is a first run (nothing is recorded); overlapping runs use their own
# snapshots, networks and container names (no lock); a killed run (SIGKILL) leaves the same
# containers and network, a snapshot directory verify-linux.* under the temporary directory and
# its log file; all are removed by hand.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
# shellcheck source=/dev/null
. "$ROOT/scripts/lib/devstate.sh"

CHECK=verify-linux
DOCKER=${AGENTMESH_DOCKER:-docker}
PG_TRIES=${AGENTMESH_VERIFY_LINUX_PG_TRIES:-60}
POLL=${AGENTMESH_VERIFY_LINUX_POLL_SECONDS:-1}
RUN_TIMEOUT=${AGENTMESH_VERIFY_LINUX_RUN_TIMEOUT:-3000}
STOP_GRACE=${AGENTMESH_STOP_GRACE:-30}
# Same Chainguard Postgres as scripts/ci-sim.sh.
PG_IMAGE=cgr.dev/chainguard/postgres:latest@sha256:0926ac7262a2c1963179eb939cd5d610e1be3ecca90b4b5cad8db8df16fab87e
# golang:1.27.3-bookworm, the multi-arch index digest (docker buildx imagetools inspect, 2026-11-19).
GO_IMAGE=golang:1.27.3-bookworm@sha256:dc0963f32053e4bc451d24d87e3892d42d01021b61f093e98eb95c0352bb84b0
NET=agentmesh-verify-linux-$$
PG=agentmesh-verify-linux-pg-$$
TESTC=agentmesh-verify-linux-test-$$
START_EPOCH=$(date +%s)
WORK="" NET_MADE=0 LOCKED=0 LOCKFILE="" MUTEX="" CHILD="" TEE=""
MODE=commit TREE_LOG="" CMD=(make test test-conformance)

say() { printf '%s\n' "verify-linux: $*" >&2; }
die() { # die CODE MESSAGE...
  local code=$1
  shift
  say "$*"
  exit "$code"
}

for v in PG_TRIES POLL RUN_TIMEOUT; do
  case "${!v}" in '' | *[!0-9]*) die 2 "$v must be a whole number, got '${!v}'" ;; esac
done
case "$STOP_GRACE" in '' | *[!0-9]*) die 2 "AGENTMESH_STOP_GRACE must be a whole number of seconds, got '$STOP_GRACE'" ;; esac
USAGE="usage: verify-linux.sh [COMMIT] | --tree [--log FILE] [-- COMMAND...]"
case "${1:-}" in
  --tree)
    MODE=tree
    shift
    while [ $# -gt 0 ]; do
      case "$1" in
        --log)
          [ $# -ge 2 ] && [ -n "$2" ] || die 2 "--log needs a file; $USAGE"
          TREE_LOG=$2
          shift 2
          ;;
        --)
          shift
          [ $# -gt 0 ] || die 2 "-- needs a command; $USAGE"
          CMD=("$@")
          break
          ;;
        *) die 2 "unknown argument '$1'; $USAGE" ;;
      esac
    done
    ;;
  --log) die 2 "--log needs --tree; $USAGE" ;;
  *) [ $# -le 1 ] || die 2 "$USAGE" ;;
esac

# shellcheck disable=SC2329  # runs from the EXIT trap
cleanup() {
  local rc=$?
  trap '' INT TERM
  trap - EXIT
  # Remove the containers first: a docker client forwards TERM and waits for the container, so
  # waiting for CHILD before the removal could block until the run's alarm.
  if [ "$NET_MADE" = 1 ]; then
    "$DOCKER" rm -f "$TESTC" "$PG" >/dev/null 2>&1 || true
  fi
  local had_child=0
  if [ -n "$CHILD" ]; then
    had_child=1
    devstate_stop_child "$CHILD" "$STOP_GRACE"
    CHILD=""
  fi
  # the log writer ends when the container's client closes the pipe; with no client left (a signal
  # before it started) nothing closes it, so stop it too
  if [ -n "$TEE" ]; then
    [ "$had_child" = 1 ] || kill "$TEE" 2>/dev/null || true
    wait "$TEE" 2>/dev/null || true
  fi
  if [ "$NET_MADE" = 1 ]; then
    "$DOCKER" network rm "$NET" >/dev/null 2>&1 || true
  fi
  if [ "$LOCKED" = 1 ]; then devstate_lock_release "$LOCKFILE"; fi
  [ -z "$MUTEX" ] || rmdir "$MUTEX" 2>/dev/null || true
  [ -z "$WORK" ] || rm -rf "$WORK"
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [ "$MODE" = commit ]; then
  COMMIT_ARG=${1:-HEAD}
  case "$COMMIT_ARG" in -*) die 2 "COMMIT must not start with '-': '$COMMIT_ARG'" ;; esac
  SHA=$(git -C "$ROOT" rev-parse --verify --quiet "$COMMIT_ARG^{commit}") || die 2 "'$COMMIT_ARG' is not a commit of $ROOT"
fi
for t in git tar perl; do command -v "$t" >/dev/null || die 2 "$t is not installed"; done
command -v "$DOCKER" >/dev/null || die 2 "docker not found: $DOCKER (install Docker Desktop or set AGENTMESH_DOCKER)"
"$DOCKER" info >/dev/null 2>&1 || die 2 "Docker is not running or not reachable ('$DOCKER info' failed); start Docker Desktop"

STATE=$(devstate_dir)
WORK=""
if [ "$MODE" = commit ]; then
  # A per-commit lock, taken before the log wipe and the pass removal, so an overlapping
  # run of the same commit cannot delete the first's log. Short mutex directory (mkdir is
  # atomic) guards the lock file's check-and-write; a dead holder's lock is cleared.
  LOCKFILE=$STATE/verify-linux-$SHA.lock
  MUTEX_PATH=$STATE/verify-linux-$SHA.lock.d
  devstate_mutex_take "$MUTEX_PATH" || die 2 "$DEVSTATE_ERR"
  MUTEX=$MUTEX_PATH
  lock_rc=0
  devstate_lock_inspect "$LOCKFILE" || lock_rc=$?
  case "$lock_rc" in
    0) ;;
    10)
      say "clearing the stale lock of PID $DEVSTATE_LOCK_PID (not running, or its PID was reused)"
      rm -f "$LOCKFILE"
      ;;
    11) die 2 "another verify-linux run of $SHA is active: PID $DEVSTATE_LOCK_PID; wait for it" ;;
    *) die 2 "$DEVSTATE_ERR" ;;
  esac
  devstate_lock_write "$LOCKFILE" "$START_EPOCH"
  LOCKED=1
  rmdir "$MUTEX_PATH"
  MUTEX=""

  LOGDIR=$(devstate_logdir "$CHECK" "$SHA")
  find "$LOGDIR" -mindepth 1 -delete
  rm -f "$STATE/passes/$CHECK/$SHA"
  LOG=$LOGDIR/test.log

  WORK=$(mktemp -d "${TMPDIR:-/tmp}/verify-linux.XXXXXX")
  mkdir "$WORK/src"
  git -C "$ROOT" archive --format=tar "$SHA" | tar -x -C "$WORK/src" || die 2 "git archive of $SHA failed"
else
  git -C "$ROOT" rev-parse --git-dir >/dev/null 2>&1 || die 2 "$ROOT is not a git repository"
  if [ -n "$TREE_LOG" ]; then
    LOG=$TREE_LOG
    mkdir -p "$(dirname "$LOG")" || die 2 "cannot create the directory of $LOG"
  else
    LOGDIR=$(devstate_logdir "$CHECK" tree)
    LOG=$LOGDIR/$$.log
  fi
  : >"$LOG" || die 2 "cannot write $LOG"
  WORK=$(mktemp -d "${TMPDIR:-/tmp}/verify-linux.XXXXXX")
  mkdir "$WORK/src"
  # The working tree as it is: tracked and untracked files that exist, ignored files out.
  : >"$WORK/files"
  while IFS= read -r -d '' f; do
    if [ -e "$ROOT/$f" ] || [ -L "$ROOT/$f" ]; then printf '%s\0' "$f" >>"$WORK/files"; fi
  done < <(git -C "$ROOT" ls-files -co --exclude-standard -z)
  [ -s "$WORK/files" ] || die 2 "the working tree of $ROOT has no files"
  tar -C "$ROOT" -c --null -T "$WORK/files" | tar -x -C "$WORK/src" || die 2 "the snapshot of the working tree failed"
fi

# Postgres: a sibling container, or (tree mode) the caller's server.
EXTERNAL_PG=0 RUN_EXTRA=()
if [ "$MODE" = tree ] && [ -n "${AGENTMESH_TEST_POSTGRES_DSN:-}" ]; then
  case "$AGENTMESH_TEST_POSTGRES_DSN" in
    postgres://* | postgresql://*) ;;
    *) die 2 "AGENTMESH_TEST_POSTGRES_DSN must be a postgres:// URL in tree mode (the host of a key=value form cannot be rewritten for the container)" ;;
  esac
  EXTERNAL_PG=1
  TREE_DSN=$(printf '%s' "$AGENTMESH_TEST_POSTGRES_DSN" | sed -E 's#^([a-z]+://([^/@]*@)?)(127\.0\.0\.1|localhost)([:/?]|$)#\1host.docker.internal\4#')
  if [ "$TREE_DSN" != "$AGENTMESH_TEST_POSTGRES_DSN" ]; then
    RUN_EXTRA=(--add-host host.docker.internal:host-gateway)
  fi
fi

NET_MADE=1
"$DOCKER" network create "$NET" >/dev/null || die 3 "cannot create network $NET"
if [ "$EXTERNAL_PG" = 0 ]; then
  "$DOCKER" run -d --name "$PG" --network "$NET" \
    -e POSTGRES_USER=agentmesh -e POSTGRES_PASSWORD=agentmesh -e POSTGRES_DB=agentmesh \
    "$PG_IMAGE" >/dev/null || die 3 "cannot start the Postgres container"

  # The image restarts postgres once during first-boot init, so pg_isready can answer
  # before the final start: require two consecutive answers (as scripts/ci-sim.sh).
  ready=0 i=0
  while [ "$i" -lt "$PG_TRIES" ]; do
    i=$((i + 1))
    if "$DOCKER" exec "$PG" pg_isready -U agentmesh >/dev/null 2>&1; then ready=$((ready + 1)); else ready=0; fi
    [ "$ready" -lt 2 ] || break
    sleep "$POLL"
  done
  [ "$ready" -ge 2 ] || die 3 "Postgres was not ready after $PG_TRIES polls"
  DSN="postgres://agentmesh:agentmesh@$PG:5432/agentmesh?sslmode=disable"
  DSN_ARGS=(-e "AGENTMESH_TEST_POSTGRES_DSN=$DSN")
else
  # By name: the value stays in the docker client's environment, out of every argument.
  DSN_ARGS=(-e AGENTMESH_TEST_POSTGRES_DSN)
fi
rc=0
# In the background and waited for, so a SIGTERM reaches the trap at once instead of
# after the container (issue #50 minor 2); cleanup stops the client and removes the containers.
OUTPUT=$LOG
if [ "$MODE" = tree ]; then
  # Streamed through a pipe whose reader is a background tee (not a process substitution: the
  # script waits for it, so the last line comes after the container's output). The background
  # child stays the docker client, which is what the cleanup stops.
  mkfifo "$WORK/out"
  tee -a "$LOG" <"$WORK/out" &
  TEE=$!
  OUTPUT=$WORK/out
fi
(
  if [ "$EXTERNAL_PG" = 1 ]; then export AGENTMESH_TEST_POSTGRES_DSN="$TREE_DSN"; fi
  exec perl -e 'alarm shift; exec @ARGV' "$RUN_TIMEOUT" \
    "$DOCKER" run --name "$TESTC" --network "$NET" --platform linux/arm64 ${RUN_EXTRA[@]+"${RUN_EXTRA[@]}"} \
    -v "$WORK/src:/src:ro" -w /src \
    -v agentmesh-verify-linux-gomod:/go/pkg/mod -v agentmesh-verify-linux-gocache:/root/.cache/go-build \
    "${DSN_ARGS[@]}" -e GOFLAGS=-buildvcs=false \
    "$GO_IMAGE" "${CMD[@]}" >"$OUTPUT" 2>&1
) &
CHILD=$!
wait "$CHILD" || rc=$?
CHILD=""
if [ -n "$TEE" ]; then
  wait "$TEE" 2>/dev/null || true
  TEE=""
fi

case "$rc" in
  0 | 1 | 2) ;;
  142) die 3 "the test container timed out after ${RUN_TIMEOUT}s (log: $LOG)" ;;
  *) die 3 "the test container could not run (exit $rc; log: $LOG)" ;;
esac

if [ "$MODE" = tree ]; then
  if [ "$rc" = 0 ]; then
    echo "verify-linux: tree OK"
    exit 0
  fi
  echo "verify-linux: tree FAILED"
  exit 1
fi

failed_tests=$(sed -n 's/^[[:space:]]*--- FAIL: \([^ ]*\).*/\1/p' "$LOG" | sort -u | tr '\n' ' ')
failed_pkgs=$(sed -n 's/^FAIL[[:space:]]\{1,\}\([^ ]*\).*/\1/p' "$LOG" | sort -u | tr '\n' ' ')
{
  echo "verify-linux: commit $SHA"
  if [ "$rc" = 0 ]; then
    echo "result: passed"
  else
    echo "result: failed (container exit $rc)"
    [ -z "$failed_tests" ] || echo "failed tests: $failed_tests"
    [ -z "$failed_pkgs" ] || echo "failed packages: $failed_pkgs"
    if [ -z "$failed_tests$failed_pkgs" ]; then
      # make failed for a reason that is not a failing test (module download, compile, setup)
      echo "no failed test or package found: a download, build or setup error; the last log lines:"
      tail -n 5 "$LOG" | sed 's/^/  /'
    fi
  fi
  echo "elapsed: $(($(date +%s) - START_EPOCH))s"
  echo "logs: $LOGDIR"
} | tee "$LOGDIR/summary.txt"

[ "$rc" = 0 ] || exit 1
devstate_record_pass "$CHECK" "$SHA"
exit 0
