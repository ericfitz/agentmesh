#!/usr/bin/env bash
# check-gates-signal-selftest.sh: proves scripts/check-gates-selftest.sh stops on SIGTERM, SIGINT, SIGHUP and
# SIGALRM (the 5400 s bound of scripts/pre-push.sh is a perl alarm; issue #72, review finding 1): the
# foreground child (a go test in real runs, here a sleep under a fake `make check-gates`) is terminated, the
# script exits 143, 130, 129 or 142 within a few seconds, its worktree is removed and its cleanup ran. The real
# script runs in a throwaway repository whose check-gates target records its PID and sleeps. Outside one mktemp
# directory the script's cleanup reaches only the docker daemon (`docker rm -f agentmesh-ci-sim-selftest`), so
# a fake `docker` first on PATH records its calls and the selftest asserts that call; the real daemon is never
# contacted. A background job ignores SIGINT, so perl restores it before exec (a terminal's ^C reaches the
# script with the default action); the ALRM case runs under the same `alarm; exec` wrapper as pre-push.sh.
# Prints `cases: N passed: N failed: N`; exit 1 on a failure.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
SRC=${CHECK_GATES_SIGNAL_SELFTEST_SCRIPT:-$ROOT/scripts/check-gates-selftest.sh} # the seam lets the regression run against an older script
[ -f "$SRC" ] || { echo "check-gates-signal-selftest: $SRC does not exist" >&2; exit 2; }
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com

TMP=$(mktemp -d "${TMPDIR:-/tmp}/check-gates-signal-selftest.XXXXXX")
trap 'rm -rf "$TMP"' EXIT
FAKE=$TMP/root
mkdir -p "$FAKE/scripts" "$FAKE/internal/dbtest" "$TMP/bin"
cp "$SRC" "$FAKE/scripts/check-gates-selftest.sh"
printf '%s\n' 'package dbtest' 'func f() { t.Fatalf("%v", err) }' >"$FAKE/internal/dbtest/dbtest.go"
# shellcheck disable=SC2016 # the dollars are for make and sh
printf 'check-gates:\n\techo $$$$ >"$$FAKE_PID"; exec sleep 300\n' >"$FAKE/Makefile"
# shellcheck disable=SC2016 # the dollars are for the fake's own sh
printf '%s\n' '#!/bin/sh' 'echo "$*" >>"$FAKE_DOCKER_LOG"' 'exit 0' >"$TMP/bin/docker"
chmod +x "$TMP/bin/docker"
git -C "$FAKE" init -q -b main
git -C "$FAKE" add -A
git -C "$FAKE" commit -q -m base

PASSED=0 FAILED=0 NAMES=""
for sig in TERM INT HUP ALRM; do
  case $sig in
    TERM) want=143 ;;
    INT) want=130 ;;
    HUP) want=129 ;;
    ALRM) want=142 ;;
  esac
  name=$sig
  problems=""
  pidfile=$TMP/pid-$sig
  dlog=$TMP/docker-$sig.log
  rm -f "$pidfile"
  : >"$dlog"
  alarm=0
  [ "$sig" = ALRM ] && alarm=6
  RC=0
  # shellcheck disable=SC2016 # perl code
  (cd "$FAKE" && exec env FAKE_PID="$pidfile" FAKE_DOCKER_LOG="$dlog" PATH="$TMP/bin:$PATH" TMPDIR="$TMP" perl -e '$SIG{INT} = "DEFAULT"; my $a = shift; alarm $a if $a; exec @ARGV' "$alarm" bash scripts/check-gates-selftest.sh HEAD) >"$TMP/out-$sig" 2>&1 &
  runpid=$!
  n=0
  until [ -s "$pidfile" ]; do
    n=$((n + 1))
    if [ "$n" -gt 50 ]; then problems="$problems; the fake check-gates never started"; break; fi
    sleep 0.1
  done
  child=$(cat "$pidfile" 2>/dev/null || true)
  [ "$sig" = ALRM ] || kill -"$sig" "$runpid" 2>/dev/null || true
  n=0
  while kill -0 "$runpid" 2>/dev/null; do
    n=$((n + 1))
    if [ "$n" -gt 150 ]; then problems="$problems; still running 15 s after SIG$sig"; kill -KILL "$runpid" 2>/dev/null || true; break; fi
    sleep 0.1
  done
  wait "$runpid" 2>/dev/null || RC=$?
  [ "$RC" = "$want" ] || problems="$problems; exit $RC, want $want"
  if [ -n "$child" ] && kill -0 "$child" 2>/dev/null; then
    problems="$problems; the foreground child $child was left running"
    kill -KILL "$child" 2>/dev/null || true
  fi
  [ -z "$(git -C "$FAKE" worktree list | sed -n '2p')" ] || problems="$problems; the worktree was left behind"
  grep -qx 'rm -f agentmesh-ci-sim-selftest' "$dlog" || problems="$problems; the cleanup did not run (no docker call 'rm -f agentmesh-ci-sim-selftest')"
  if [ -z "$problems" ]; then
    PASSED=$((PASSED + 1))
  else
    FAILED=$((FAILED + 1))
    NAMES="$NAMES
  $name$problems"
  fi
done
echo "cases: $((PASSED + FAILED)) passed: $PASSED failed: $FAILED"
if [ "$FAILED" -ne 0 ]; then
  echo "failed:$NAMES"
  exit 1
fi
