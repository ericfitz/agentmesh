#!/usr/bin/env bash
# check-gates-anchors-selftest.sh: proves the anchor-only mode of scripts/check-gates-selftest.sh (issue #87):
# `check-gates-selftest.sh --anchors-only` checks that every mutation anchor occurs exactly once in the
# working tree and runs nothing else. The script under test is the working tree's copy, run inside a
# throwaway clone of the repository (committed there, so a restore keeps it and `git status --porcelain`
# starts empty). Fakes of go, make and docker come first on PATH; they log their arguments and exit 97, so
# any command the mode runs shows as a non-empty log. Each case changes the clone (uncommitted), runs the
# mode and restores the clone. Nothing outside the clone and one mktemp directory is touched.
# Prints `cases: N passed: N failed: N`; exit 1 on a failure.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
SRC=${CHECK_GATES_ANCHORS_SELFTEST_SCRIPT:-$ROOT/scripts/check-gates-selftest.sh}
[ -f "$SRC" ] || { echo "check-gates-anchors-selftest: $SRC does not exist" >&2; exit 2; }
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1

TMP=$(mktemp -d "${TMPDIR:-/tmp}/check-gates-anchors-selftest.XXXXXX")
trap 'rm -rf "$TMP"' EXIT
CLONE=$TMP/clone
FAKES=$TMP/bin
FAKELOG=$TMP/fakes.log
mkdir -p "$FAKES"
: >"$FAKELOG"
for tool in go make docker; do
  # shellcheck disable=SC2016 # the dollars are for the fake's own sh
  printf '%s\n' '#!/bin/sh' 'echo "'"$tool"' $*" >>"$FAKE_LOG"' 'exit 97' >"$FAKES/$tool"
  chmod +x "$FAKES/$tool"
done

git clone -q "$ROOT" "$CLONE"
cp "$SRC" "$CLONE/scripts/check-gates-selftest.sh"
if [ -n "$(git -C "$CLONE" status --porcelain)" ]; then
  git -C "$CLONE" -c user.name=selftest -c user.email=selftest@localhost -c commit.gpgsign=false commit -qam script
fi
[ -z "$(git -C "$CLONE" status --porcelain)" ] || { echo "check-gates-anchors-selftest: the clone is dirty after the setup" >&2; exit 2; }

OUT=$TMP/out ERR=$TMP/err
RC=0
# run_mode [ARG...]: run the mode in the clone; sets RC; OUT and ERR hold the streams.
run_mode() {
  RC=0
  (cd "$CLONE" && env FAKE_LOG="$FAKELOG" PATH="$FAKES:$PATH" bash scripts/check-gates-selftest.sh "$@") >"$OUT" 2>"$ERR" || RC=$?
}
restore() { git -C "$CLONE" checkout -q -- . && git -C "$CLONE" clean -fdq; }
all() { cat "$OUT" "$ERR"; }
last() { tail -n 1 "$OUT"; }

PASSED=0 FAILED=0 NAMES=""
problems=""
# case_end NAME: record the case and restore the clone.
case_end() {
  if [ -z "$problems" ]; then
    PASSED=$((PASSED + 1))
  else
    FAILED=$((FAILED + 1))
    NAMES="$NAMES
  $1$problems"
  fi
  problems=""
  restore
}
want_rc() { [ "$RC" = "$1" ] || problems="$problems; exit $RC, want $1"; }
want_text() { all | grep -qF -- "$1" || problems="$problems; output lacks '$1': $(all | tail -n 3 | tr '\n' ' ')"; }
want_failed_line() { last | grep -q '^check-gates-selftest: anchors FAILED' || problems="$problems; last line is '$(last)'"; }

DECIDE=internal/core/access/decide.go

# clean
: >"$FAKELOG"
run_mode --anchors-only
want_rc 0
if [[ "$(last)" =~ ^check-gates-selftest:\ anchors\ OK\ \(([0-9]+)\ checked\)$ ]]; then
  [ "${BASH_REMATCH[1]}" -ge 100 ] || problems="$problems; only ${BASH_REMATCH[1]} anchors checked, want at least 100"
else
  problems="$problems; last line is '$(last)'"
fi
[ ! -s "$FAKELOG" ] || problems="$problems; the mode ran a command: $(head -n 2 "$FAKELOG" | tr '\n' ' ')"
[ -z "$(git -C "$CLONE" status --porcelain)" ] || problems="$problems; the mode changed the clone"
[ "$(git -C "$CLONE" worktree list | wc -l | tr -d ' ')" = 1 ] || problems="$problems; a worktree was left behind"
case_end clean

# edit-survives: a working-tree edit is neither lost nor reverted
printf '// note\n' >>"$CLONE/$DECIDE"
run_mode --anchors-only
want_rc 0
[ "$(tail -n 1 "$CLONE/$DECIDE")" = '// note' ] || problems="$problems; the edit did not survive the run"
case_end edit-survives

# anchor-twice
printf '// if !p.Admin {\n' >>"$CLONE/$DECIDE"
run_mode --anchors-only
want_rc 1
want_text admin-flag-ignored
want_text "occurs 2 times (want 1) in $DECIDE"
want_failed_line
case_end anchor-twice

# anchor-absent
perl -pi -e 's/if !p\.Admin \{/if !p.IsAdmin {/' "$CLONE/$DECIDE"
run_mode --anchors-only
want_rc 1
want_text 'occurs 0 times (want 1)'
want_failed_line
case_end anchor-absent

# multi-line-twice
# shellcheck disable=SC2016 # the lines are literal Arazzo text
printf '%s\n' \
  '          - condition: $response.body#/token_type == "Bearer"' \
  '        outputs:' \
  '          access_token: $response.body#/access_token' \
  '          expires_in: $response.body#/expires_in' >>"$CLONE/api/arazzo.yaml"
run_mode --anchors-only
want_rc 1
want_text arazzo-criteria-fire
want_text 'occurs 2 times'
case_end multi-line-twice

# file-gone
rm "$CLONE/internal/arazzotest/testdata/refuse-operation-path.arazzo.yaml"
run_mode --anchors-only
want_rc 1
want_text arazzo-refusal-fixture-missing
case_end file-gone

# spec-scope-twice
printf '      operationId: listChannels\n' >>"$CLONE/api/openapi.yaml"
run_mode --anchors-only
want_rc 1
want_text summary-missing
case_end spec-scope-twice

# usage
run_mode --anchors-only extra
want_rc 2
grep -qF 'usage:' "$ERR" || problems="$problems; standard error lacks 'usage:'"
case_end usage

echo "cases: $((PASSED + FAILED)) passed: $PASSED failed: $FAILED"
if [ "$FAILED" -ne 0 ]; then
  echo "failed:$NAMES"
  exit 1
fi
