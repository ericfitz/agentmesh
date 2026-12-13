#!/usr/bin/env bash
# The Makefile's gate base (ADR 0005 Decision 22): CHECK_BASE names the ref the
# changed paths are computed against (origin/main by default; a task PR into
# part-2 passes origin/part-2).
#
#   scripts/check-base.sh <base>
#
# Prints one line on standard output and exits 0 for "OK <merge-base sha>" and
# 1 for "ERR <message>" (the Makefile reads the line; it cannot read an exit
# status from $(shell)). An unknown base never means "nothing changed": a base
# that is not a plain ref name, does not resolve, or shares no history with
# HEAD is an error that names it (a base that is not a plain name is not
# echoed: it could hold anything).
#
# The base is validated here, as quoted data, before any git command sees it.
# When it is origin/<branch> and a remote named origin exists, that branch is
# fetched first (best effort, bounded: a failed fetch leaves the tracking ref
# as it was).
#
# State: it only reads, apart from that fetch, so a second, overlapping or
# post-failure run behaves the same.
set -euo pipefail

say() { printf '%s\n' "$*"; }
err() {
	say "ERR $*"
	exit 1
}

(($# == 1)) || err "check-base: exactly one argument (the base ref) is required"
base=$1

# A plain ref name: no leading dash or dot, no "..", no revision syntax, no space or shell character.
if ((${#base} > 200)) || [[ ! $base =~ ^[A-Za-z0-9][A-Za-z0-9._/-]*$ ]] || [[ $base == *..* ]] || [[ $base == */ ]] || [[ $base == *.lock ]]; then
	err "CHECK_BASE is not a plain ref name (letters, digits, '.', '_', '-' and '/' only): pass a branch such as origin/main"
fi

if [[ $base == origin/* ]] && git remote get-url origin >/dev/null 2>&1; then
	branch=${base#origin/}
	GIT_TERMINAL_PROMPT=0 perl -e 'alarm 60; exec @ARGV' git fetch --quiet origin "refs/heads/$branch:refs/remotes/origin/$branch" >/dev/null 2>&1 || true
fi

# The ref that was verified, fully qualified: a tag or branch of the same name
# must not shadow it when git resolves the bare name.
ref=
if git rev-parse --verify --quiet "refs/remotes/$base^{commit}" >/dev/null 2>&1; then
	ref=refs/remotes/$base
elif git rev-parse --verify --quiet "refs/heads/$base^{commit}" >/dev/null 2>&1; then
	ref=refs/heads/$base
else
	err "cannot compute CHANGED: the base $base does not resolve to a branch; run git fetch origin, or pass CHECK_BASE=<ref> or CHANGED=..."
fi

if ! sha=$(git merge-base HEAD "$ref" 2>/dev/null) || [[ -z $sha ]]; then
	err "cannot compute CHANGED: no merge base with $base; run git fetch origin, or pass CHECK_BASE=<ref> or CHANGED=..."
fi
say "OK $sha"
