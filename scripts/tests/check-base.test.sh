#!/usr/bin/env bash
# Self-test for scripts/check-base.sh: the Makefile's gate base. It prints
# "OK <sha>" or "ERR <message>" and exits 0 or 1. Prints one line per case and
# a count.
# shellcheck disable=SC2016 # the conditions are single-quoted on purpose: check evaluates them after run
# shellcheck disable=SC2034 # head is read by the evaluated conditions
set -euo pipefail
# make hands a command-line CHECK_BASE (make check CHECK_BASE=origin/part-2) to
# this test, in the environment and in MAKEFLAGS, which the make runs below would
# read again; each case sets the base it means, so drop all of them.
unset CHECK_BASE MAKEFLAGS MFLAGS MAKEOVERRIDES MAKELEVEL

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script=$root/scripts/check-base.sh
[[ -x $script ]] || { echo "check-base.test: $script not found" >&2; exit 1; }

pass=0
fail=0
# check NAME CONDITION: CONDITION is a bash expression, evaluated after run.
check() {
	# shellcheck disable=SC2154 # rc and out are set by run
	if eval "$2"; then
		echo "PASS $1"
		pass=$((pass + 1))
	else
		echo "FAIL $1 (rc=$rc, out='$out')"
		fail=$((fail + 1))
	fi
}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
gitc() { git -C "$tmp/work" "$@"; }

git init -q --bare "$tmp/origin.git"
git init -q "$tmp/work"
gitc config user.email t@example.invalid
gitc config user.name t
echo a >"$tmp/work/a"
gitc add a
gitc commit -qm one
gitc branch -M main
gitc remote add origin "$tmp/origin.git"
gitc push -q origin main
gitc fetch -q origin
head=$(gitc rev-parse HEAD)

# run ARG...: runs the script in the work tree; sets out and rc.
run() {
	rc=0
	out=$(cd "$tmp/work" && bash "$script" "$@" 2>&1) || rc=$?
}

run origin/main
check "a resolving base prints OK and its merge base" '[[ $rc -eq 0 && $out == "OK $head" ]]'

# The merge base of a branch that moved on is the common commit.
echo b >"$tmp/work/b"
gitc add b
gitc commit -qm two
run origin/main
check "the merge base is the common commit" '[[ $rc -eq 0 && $out == "OK $head" ]]'

# A tag named like the base must not shadow it: the merge base still comes from the branch.
gitc tag origin/main HEAD
run origin/main
check "a tag named like a remote base does not shadow it" '[[ $rc -eq 0 && $out == "OK $head" ]]'
gitc tag -d origin/main >/dev/null
gitc branch shadowed HEAD
gitc tag shadowed "$head"
run shadowed
check "a tag named like a local base does not shadow it" '[[ $rc -eq 0 && $out == "OK $(gitc rev-parse HEAD)" ]]'
gitc tag -d shadowed >/dev/null
gitc branch -D shadowed >/dev/null

run origin/no-such-branch
check "an unknown base is an ERR naming it" '[[ $rc -eq 1 && $out == ERR*origin/no-such-branch* ]]'

# No history in common: an orphan branch pushed to origin.
gitc checkout -q --orphan other
gitc rm -qrf .
echo z >"$tmp/work/z"
gitc add z
gitc commit -qm orphan
gitc push -q origin other
gitc checkout -q main
run origin/other
check "a base with no merge base is an ERR naming it" '[[ $rc -eq 1 && $out == ERR*"no merge base with origin/other"* ]]'

# The base's branch is fetched first: a commit pushed by someone else shows up.
git clone -q "$tmp/origin.git" "$tmp/other"
git -C "$tmp/other" config user.email t@example.invalid
git -C "$tmp/other" config user.name t
git -C "$tmp/other" checkout -q -b part-2
echo p >"$tmp/other/p"
git -C "$tmp/other" add p
git -C "$tmp/other" -c user.email=t@example.invalid -c user.name=t commit -qm part-2
git -C "$tmp/other" push -q origin part-2
run origin/part-2
check "origin/<branch> is fetched before it is judged" '[[ $rc -eq 0 && $out == OK* ]]'

# A fetch that fails leaves the stale tracking ref in use.
gitc remote set-url origin "$tmp/does-not-exist.git"
run origin/main
check "a failed fetch is not an error" '[[ $rc -eq 0 && $out == OK* ]]'
gitc remote set-url origin "$tmp/origin.git"

# Anything that is not a plain ref name is refused before git sees it, and not echoed.
for bad in '' '-x' '--help' 'origin/main; touch pwned' 'x y' 'origin/main..HEAD' 'HEAD~1' 'origin/main^' '$(id)' '`id`' 'a*' '.hidden' 'x/' 'x.lock'; do
	run "$bad"
	check "refused as not a plain ref name: '$bad'" '[[ $rc -eq 1 && $out == "ERR CHECK_BASE is not a plain ref name"* && ! -e $tmp/work/pwned ]]'
	check "not echoed: '$bad'" '[[ -z $bad || $out != *"$bad"* ]]'
done
run
check "no argument is an ERR" '[[ $rc -eq 1 && $out == ERR* ]]'
run a b
check "two arguments are an ERR" '[[ $rc -eq 1 && $out == ERR* ]]'
run "$(printf 'a%.0s' {1..201})"
check "a base over 200 bytes is refused" '[[ $rc -eq 1 && $out == ERR* ]]'

echo "check-base.test: $pass passed, $fail failed"
[[ $fail -eq 0 ]]
