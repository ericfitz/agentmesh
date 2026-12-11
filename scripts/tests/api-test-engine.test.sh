#!/usr/bin/env bash
# Self-test for make api-test's engine selector: an unknown
# AGENTMESH_API_ENGINE, from the command line or the environment, is refused
# naming it as given, before anything runs, and make never expands it.
# Prints one line per case and a count.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
[[ -f $root/Makefile ]] || { echo "api-test-engine.test: $root/Makefile not found" >&2; exit 1; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
pass=0
fail=0

# check NAME VALUE MARK MODE: runs make api-test with VALUE given by MODE
# (cmdline or env); it must fail, name VALUE, create no MARK and run nothing.
check() {
	local name=$1 value=$2 mark=$3 mode=$4 out rc=0
	if [[ $mode == cmdline ]]; then
		out=$(cd "$root" && env -u AGENTMESH_API_ENGINE make --no-print-directory api-test "AGENTMESH_API_ENGINE=$value" 2>&1) || rc=$?
	else
		out=$(cd "$root" && AGENTMESH_API_ENGINE=$value make --no-print-directory api-test 2>&1) || rc=$?
	fi
	local why=""
	[[ $rc -ne 0 ]] || why="make succeeded"
	[[ -z $mark || ! -e $mark ]] || why="make expanded the value (the marker exists)"
	[[ $out == *"$value"* ]] || why="the refusal does not name the value as given"
	if [[ $out == *dev-db* || $out == *db-reset* || $out == *preflight* || $out == *with-keys* ]]; then
		why="something ran before the refusal"
	fi
	if [[ -z $why ]]; then
		echo "PASS $name"
		pass=$((pass + 1))
	else
		echo "FAIL $name: $why"
		fail=$((fail + 1))
	fi
}

check "an unknown engine on the command line" "mysql" "" cmdline
check "an unknown engine in the environment" "mysql" "" env
check "a make function on the command line is not expanded" "x\$(shell touch $tmp/m1)" "$tmp/m1" cmdline
check "a make function in the environment is not expanded" "x\$(shell touch $tmp/m2)" "$tmp/m2" env
check "an empty engine on the command line" "" "" cmdline
check "an empty engine in the environment" "" "" env
check "shell quotes and a command are not run" "x'; touch $tmp/m3; echo '" "$tmp/m3" cmdline
check "a backtick command is not run" "x\`touch $tmp/m4\`" "$tmp/m4" env

echo "$((pass + fail)) run, $pass passed, $fail failed"
[[ $fail -eq 0 ]]
