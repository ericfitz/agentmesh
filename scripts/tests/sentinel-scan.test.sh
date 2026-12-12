#!/usr/bin/env bash
# Self-test for scripts/sentinel-scan.sh against temporary directories: a clean
# tree passes; each sentinel, at any depth, fails naming the file and never its
# content; a missing directory, a wrong argument count, an empty label and an
# unreadable file (a grep error) all fail naming the item. The temporary
# directory is removed on exit even when a case chmods a file. Prints one line
# per case and a count.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
scan=$root/scripts/sentinel-scan.sh
[[ -f $scan ]] || { echo "sentinel-scan.test: $scan not found" >&2; exit 1; }

tmp=$(mktemp -d)
trap 'chmod -R u+rwx "$tmp" 2>/dev/null || true; rm -rf "$tmp"' EXIT

run=0 passed=0 failed=0 failed_names=()
# expect NAME WANT_RC WANT_TEXT ARGS...: the scan's exit status and output.
expect() {
	local name=$1 want_rc=$2 want_text=$3 out rc=0
	shift 3
	out=$(bash "$scan" "$@" 2>&1) || rc=$?
	run=$((run + 1))
	if [[ $rc -eq $want_rc && $out == *"$want_text"* ]]; then
		passed=$((passed + 1)); echo "PASS $name"
	else
		failed=$((failed + 1)); failed_names+=("$name"); echo "FAIL $name: rc=$rc out=$out"
	fi
}

clean=$tmp/clean
mkdir -p "$clean/a/b"
echo "nothing to see" >"$clean/a/b/log.txt"
expect "a clean tree passes" 0 "" mylabel "$clean"

one=$tmp/one
mkdir -p "$one/deep/er"
echo "x SENTINEL-pw-7f3a y" >"$one/deep/er/f.json"
expect "the first sentinel, deep, fails naming the file" 1 "$one/deep/er/f.json" mylabel "$one"
expect "the failure names the label" 1 "mylabel: the files above hold a test sentinel password" mylabel "$one"

two=$tmp/two
mkdir -p "$two"
echo "SENTINELpw7f3aSENTINELpw" >"$two/g.txt"
expect "the second sentinel fails" 1 "$two/g.txt" mylabel "$two"

# The output never holds the content around the sentinel.
out=$(bash "$scan" mylabel "$one" 2>&1) || true
run=$((run + 1))
if [[ $out != *" x "* && $out != *"SENTINEL-pw"* ]]; then
	passed=$((passed + 1)); echo "PASS no file content is printed"
else
	failed=$((failed + 1)); failed_names+=("no file content is printed"); echo "FAIL no file content is printed: $out"
fi

expect "a missing directory fails naming it" 1 "directory not found: $tmp/none" mylabel "$tmp/none"
expect "no argument fails with usage" 1 "usage: sentinel-scan.sh" 
expect "one argument fails with usage" 1 "got 1 arguments" mylabel
expect "three arguments fail with usage" 1 "got 3 arguments" a b c
expect "an empty label fails naming it" 1 "the label is empty" "" "$clean"

unreadable=$tmp/unreadable
mkdir -p "$unreadable"
echo "x" >"$unreadable/secret"
chmod 000 "$unreadable/secret"
if [[ -r $unreadable/secret ]]; then
	# Running as a user that reads everything (root): the case cannot be made.
	echo "SKIP an unreadable file (the account reads it anyway)"
else
	expect "a grep error fails, never passing" 1 "the sentinel scan of $unreadable failed (grep exit 2)" mylabel "$unreadable"
fi

echo "$run run, $passed passed, $failed failed"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
