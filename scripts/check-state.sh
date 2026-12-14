#!/usr/bin/env bash
# Prints the digest of this tree's working state: a SHA-256 of `git diff HEAD`
# (staged and unstaged changes to tracked files) and of every untracked,
# non-ignored file's path and type (and, for a regular file only, content
# hash), in byte order. Two trees at one
# commit with different uncommitted changes have different digests; a clean
# tree has a fixed one. The gate records it in each half's facts so
# `make check-parity` refuses halves taken on different working states.
#
#   scripts/check-state.sh
#
# Takes no argument; runs from the repository root whatever the current
# directory. Read-only. A failing git or an unreadable file fails the script
# (no digest is printed), naming the item.
set -euo pipefail

die() {
	echo "check-state: $*" >&2
	exit 1
}

(($# == 0)) || die "takes no argument (got $#)"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

untracked=$(mktemp)
trap 'rm -f "$untracked"' EXIT
git ls-files -z --others --exclude-standard >"$untracked" || die "git ls-files failed"
{
	git diff --no-ext-diff --binary HEAD || die "git diff HEAD failed"
	while IFS= read -r -d '' f; do
		# Only a regular file's content is read; anything else (a FIFO, socket,
		# device or symlink) is counted by path and type and never opened.
		if [[ -L $f ]]; then
			printf 'untracked symlink %s\n' "$f"
		elif [[ -f $f ]]; then
			h=$(shasum -a 256 <"$f") || die "cannot read untracked file $f"
			printf 'untracked file %s %s\n' "$f" "${h%% *}"
		elif [[ -p $f ]]; then
			printf 'untracked fifo %s\n' "$f"
		elif [[ -S $f ]]; then
			printf 'untracked socket %s\n' "$f"
		else
			printf 'untracked other %s\n' "$f"
		fi
	done < <(LC_ALL=C sort -z "$untracked")
} | shasum -a 256 | { read -r d _; printf '%s\n' "$d"; }
