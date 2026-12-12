#!/usr/bin/env bash
# make generate-check: the generated files are up to date with the spec.
#
#   scripts/generate-check.sh
#
# Saves the working copy of each generated file under .local/generate-check/,
# regenerates (go generate ./internal/api/...), compares the result with the
# saved working file (committed or not), then puts the working file back, so
# the check changes nothing. A failing generator, or a stale file, restores the
# files and fails naming what is wrong.
#
# It takes no argument and runs from the repository root whatever the current
# directory. Preconditions (checked first, each failure names the item): go on
# the PATH, and every generated file present.
#
# State: a second run overwrites the saved copies and ends the same way. Two
# overlapping runs in one tree are not supported (they share the saved copies
# and the generated files; see the Makefile header). HUP, INT and TERM restore the
# saved files. After an uncatchable interruption (e.g. SIGKILL), recover any
# local edits from .local/generate-check/ before the next run overwrites it.
set -euo pipefail

die() {
	echo "generate-check: $*" >&2
	exit 1
}

(($# == 0)) || die "takes no argument (got $#)"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

GEN=(internal/api/api.gen.go internal/api/operation_ids.gen.go)
saved=$root/.local/generate-check

command -v go >/dev/null 2>&1 || die "go not found on PATH"
for f in "${GEN[@]}"; do
	[[ -f $root/$f ]] || die "$root/$f not found"
done

mkdir -p "$saved"
for f in "${GEN[@]}"; do cp "$root/$f" "$saved/$(basename "$f")"; done
restore() {
	trap '' HUP INT TERM
	local f backup failed=0
	for f in "${GEN[@]}"; do
		backup=$saved/${f##*/}
		if ! cp "$backup" "$root/$f"; then
			echo "generate-check: could not restore $f; recover it from $backup before running again" >&2
			failed=1
		fi
	done
	if ((failed)); then exit 1; fi
}
# Arm cleanup only after both backups exist. Bash waits for the foreground
# generator before running a signal trap, so it cannot race the restore.
trap restore EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

if ! go generate ./internal/api/...; then
	die "go generate failed"
fi
stale=""
for f in "${GEN[@]}"; do
	cmp -s "$saved/$(basename "$f")" "$root/$f" || stale="$stale $f"
done
if [[ -z $stale ]]; then
	trap - EXIT HUP INT TERM
	echo "generate-check: generated files are up to date"
else
	die "stale:$stale; run make generate"
fi
