#!/usr/bin/env bash
# Fails when any file under a directory holds a test sentinel password (the
# store and API suites' leak check).
#
#   scripts/sentinel-scan.sh <label> <directory>
#
# label is the make target's name, used in messages. Exit 0: no file holds a
# sentinel. Exit 1: a file does (its path is listed, never its content), or the
# scan itself failed (grep exited 2 or more), or a precondition failed; each
# message names the item. grep exits 0 on a hit, 1 on none and 2 or more on an
# error: a hit and an error both fail.
#
# State: read-only; a second or overlapping run, or a run after a failed one,
# reads the same files and answers the same.
set -euo pipefail

die() {
	echo "sentinel-scan: $*" >&2
	exit 1
}

(($# == 2)) || die "usage: sentinel-scan.sh <label> <directory> (got $# arguments)"
label=$1 dir=$2
[[ -n $label ]] || die "the label is empty"
[[ -d $dir ]] || die "directory not found: $dir"

rc=0
grep -rlF -e 'SENTINEL-pw-7f3a' -e 'SENTINELpw7f3aSENTINELpw' -- "$dir" || rc=$?
if [[ $rc -eq 0 ]]; then
	echo "$label: the files above hold a test sentinel password" >&2
	exit 1
elif [[ $rc -ne 1 ]]; then
	echo "$label: the sentinel scan of $dir failed (grep exit $rc)" >&2
	exit 1
fi
