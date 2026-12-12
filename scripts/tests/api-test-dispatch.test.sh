#!/usr/bin/env bash
# Self-test for scripts/api-test-dispatch.sh with a stub make that records its
# arguments: an absent selector and postgres run api-test-postgres, oracle runs
# api-test-oracle, anything else (empty, wrong case, shell and make syntax,
# printf directives) is refused naming the value as given with the stub never
# run, a missing MAKE and an argument fail naming the item, and a value is never
# executed. Prints one line per case and a count.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script=$root/scripts/api-test-dispatch.sh
[[ -f $script ]] || { echo "api-test-dispatch.test: $script not found" >&2; exit 1; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
calls=$tmp/calls
stub=$tmp/stubmake
printf '#!/bin/sh\necho "$@" >>"%s"\n' "$calls" >"$stub"
chmod +x "$stub"

run=0 passed=0 failed=0 failed_names=()
result() {
	run=$((run + 1))
	if (($2)); then
		passed=$((passed + 1)); echo "PASS $1"
	else
		failed=$((failed + 1)); failed_names+=("$1"); echo "FAIL $1: $3"
	fi
}

# case NAME SET GIVEN WANT_RC WANT_OUT WANT_CALL: SET empty means not given.
dispatch() {
	local name=$1 set=$2 given=$3 want_rc=$4 want_out=$5 want_call=$6 out rc=0 got=""
	: >"$calls"
	out=$(env -i PATH="$PATH" MAKE="$stub" API_ENGINE_SET="$set" API_ENGINE_GIVEN="$given" bash "$script" 2>&1) || rc=$?
	got=$(<"$calls")
	local ok=1 why=""
	((rc == want_rc)) || { ok=0; why="rc=$rc"; }
	[[ $out == *"$want_out"* ]] || { ok=0; why="$why out=$out"; }
	[[ $got == "$want_call" ]] || { ok=0; why="$why calls='$got'"; }
	result "$name" "$ok" "$why"
}

dispatch "absent selector runs postgres" "" "" 0 "" "--no-print-directory api-test-postgres"
dispatch "postgres runs postgres" 1 postgres 0 "" "--no-print-directory api-test-postgres"
dispatch "oracle runs oracle" 1 oracle 0 "" "--no-print-directory api-test-oracle"
dispatch "an empty given selector is refused" 1 "" 1 "AGENTMESH_API_ENGINE is '', want postgres or oracle" ""
dispatch "a wrong case is refused" 1 Postgres 1 "is 'Postgres'" ""
dispatch "a trailing space is refused" 1 "oracle " 1 "is 'oracle '" ""
dispatch "an unknown engine is refused" 1 mysql 1 "is 'mysql'" ""
dispatch "shell syntax is printed, not run" 1 "x'; touch $tmp/m1; echo '" 1 "x'; touch $tmp/m1; echo '" ""
dispatch "a backtick command is not run" 1 "x\`touch $tmp/m2\`" 1 "x\`touch $tmp/m2\`" ""
dispatch "printf directives print verbatim" 1 '%s%n' 1 "is '%s%n'" ""
# shellcheck disable=SC2016 # a make function, passed literally
dispatch "a make function prints verbatim" 1 '$(shell touch x)' 1 '$(shell touch x)' ""
ok=1; [[ -e $tmp/m1 || -e $tmp/m2 ]] && ok=0
result "no refused value ran" "$ok" "a marker exists"

rc=0; out=$(env -i PATH="$PATH" API_ENGINE_SET=1 API_ENGINE_GIVEN=oracle bash "$script" 2>&1) || rc=$?
ok=0; [[ $rc -ne 0 && $out == *"MAKE is not set"* ]] && ok=1
result "a missing MAKE fails naming it" "$ok" "rc=$rc out=$out"

: >"$calls"
rc=0; out=$(env -i PATH="$PATH" MAKE="$stub" bash "$script" extra 2>&1) || rc=$?
ok=0; [[ $rc -ne 0 && $out == *"takes no argument"* && ! -s $calls ]] && ok=1
result "an argument is refused before anything runs" "$ok" "rc=$rc out=$out"

# Second run and a run after a failed one behave the same: nothing is kept.
dispatch "a second oracle run is the same" 1 oracle 0 "" "--no-print-directory api-test-oracle"

echo "$run run, $passed passed, $failed failed"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
