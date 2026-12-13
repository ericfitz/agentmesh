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
# State: HUP, INT and TERM restore both files. If a restore fails or the
# check is killed during generation, pending/ protects the backups on the
# next run. Once the check has stopped, compare the backups with the working
# files, recover local edits, then run rmdir .local/generate-check/pending.
# A kill during backup or near marker creation/removal can leave a stale
# marker. Backups may predate the working files, so compare before recovery.
# Overlapping runs in one tree remain unsupported (see the Makefile header).
set -euo pipefail

die() {
	echo "generate-check: $*" >&2 || true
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
pending=$saved/pending
if ! mkdir "$pending"; then
	die "check for an active run, compare working files with $saved and recover any lost edits, then rmdir $pending"
fi
# During backup the working files are authoritative. Only remove our
# marker on exit until every backup is complete.
trap '' PIPE
trap 'rmdir "$pending"' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
for f in "${GEN[@]}"; do
	if ! cp "$root/$f" "$saved/${f##*/}"; then
		die "could not back up $f"
	fi
done
restore() {
	trap '' HUP INT TERM
	local f backup failed=0
	for f in "${GEN[@]}"; do
		backup=$saved/${f##*/}
		if ! cp "$backup" "$root/$f"; then
			echo "generate-check: could not restore $f; recover it from $backup before running again" >&2 || true
			failed=1
		fi
	done
	if ((failed)); then exit 1; fi
	rmdir "$pending"
}
# Switch to restoration only after both backups exist. Bash waits for the foreground
# generator before running a signal trap, so it cannot race the restore.
# Even Bash's own diagnostic for a signaled child can hit a closed pipe
# before the signal trap runs. Keep the generator's normal PIPE handling.
trap restore EXIT

if ! (trap - PIPE; exec go generate ./internal/api/...); then
	die "go generate failed"
fi
stale=""
for f in "${GEN[@]}"; do
	cmp -s "$saved/$(basename "$f")" "$root/$f" || stale="$stale $f"
done
if [[ -z $stale ]]; then
	trap - EXIT HUP INT TERM
	rmdir "$pending"
	echo "generate-check: generated files are up to date" || true
else
	die "stale:$stale; run make generate"
fi
