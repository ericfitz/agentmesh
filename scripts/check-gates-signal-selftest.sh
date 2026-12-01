#!/usr/bin/env bash
# check-gates-signal-selftest.sh: proves scripts/check-gates-selftest.sh stops on SIGTERM and SIGINT
# (issue #72): the foreground child (a go test in real runs, here a sleep under a fake `make check-gates`)
# is terminated, the script exits 143 or 130 within a few seconds, and its worktree is removed. The real
# script runs in a throwaway repository whose check-gates target records its PID and sleeps; nothing
# outside one mktemp directory is touched. A background job ignores SIGINT, so perl restores it
# before exec (a terminal's ^C reaches the script with the default action). Prints `cases: N passed: N failed: N`; exit 1 on a failure.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
SRC=${CHECK_GATES_SIGNAL_SELFTEST_SCRIPT:-$ROOT/scripts/check-gates-selftest.sh} # the seam lets the regression run against an older script
[ -f "$SRC" ] || { echo "check-gates-signal-selftest: $SRC does not exist" >&2; exit 2; }
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com

TMP=$(mktemp -d "${TMPDIR:-/tmp}/check-gates-signal-selftest.XXXXXX")
trap 'rm -rf "$TMP"' EXIT
FAKE=$TMP/root
mkdir -p "$FAKE/scripts" "$FAKE/internal/dbtest"
cp "$SRC" "$FAKE/scripts/check-gates-selftest.sh"
printf '%s\n' 'package dbtest' 'func f() { t.Fatalf("%v", err) }' >"$FAKE/internal/dbtest/dbtest.go"
# shellcheck disable=SC2016 # the dollars are for make and sh
printf 'check-gates:\n\techo $$$$ >"$$FAKE_PID"; exec sleep 300\n' >"$FAKE/Makefile"
git -C "$FAKE" init -q -b main
git -C "$FAKE" add -A
git -C "$FAKE" commit -q -m base

PASSED=0 FAILED=0 NAMES=""
for sig in TERM INT; do
  want=143
  [ "$sig" = INT ] && want=130
  name=$sig
  problems=""
  pidfile=$TMP/pid-$sig
  rm -f "$pidfile"
  RC=0
  # shellcheck disable=SC2016 # perl code
  (cd "$FAKE" && exec env FAKE_PID="$pidfile" TMPDIR="$TMP" perl -e '$SIG{INT} = "DEFAULT"; exec @ARGV' bash scripts/check-gates-selftest.sh HEAD) >"$TMP/out-$sig" 2>&1 &
  runpid=$!
  n=0
  until [ -s "$pidfile" ]; do
    n=$((n + 1))
    if [ "$n" -gt 200 ]; then problems="$problems; the fake check-gates never started"; break; fi
    sleep 0.1
  done
  child=$(cat "$pidfile" 2>/dev/null || true)
  kill -"$sig" "$runpid" 2>/dev/null || true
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
