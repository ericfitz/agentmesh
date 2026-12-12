#!/usr/bin/env bash
# The unit tests (no build tags) in a Linux container of the pinned Go image
# (the one deploy/Dockerfile builds with), over a clean snapshot of the source
# (make unit-linux; part of make release-check).
#
# The snapshot is made from git objects, not by walking the checkout: a
# temporary index (GIT_INDEX_FILE under a temporary directory) starts as a copy
# of the real index and takes `git add -A` (the uncommitted changes and the new
# untracked files that are not ignored), `git write-tree` names the resulting
# tree, and `git archive` of that tree is unpacked. The git commands use a
# disposable object database (GIT_OBJECT_DIRECTORY under the temporary
# directory, the repository's objects as an alternate), so the repository's
# object store is not written. After the unpacking the extracted entries are
# compared with the tree's list; any difference (an export-ignore attribute,
# say) fails the run. An untracked nested repository with no commit makes
# git add -A fail, so the run fails closed there. A real index that a copy
# could not mirror is refused instead (naming what is wrong, before any
# temporary index exists): entries marked assume-unchanged or skip-worktree
# (git add -A would skip their edits), a split index (git rev-parse
# --shared-index-path names a shared index, or core.splitIndex is true or not
# a boolean; a write of the copy could add a shared-index file to the
# repository's git directory) and unmerged entries. Every git command runs
# with core.fsmonitor=false and core.hooksPath=/dev/null, so no fsmonitor
# daemon starts and no hook runs in the repository. No ignored file (.local/,
# .superpowers/, keys, test output), no .git and no file that is not in the
# tree is in it; a gitlink
# (submodule) is archived as an empty directory. The snapshot lives in a
# temporary directory removed on exit and is mounted read-only. The container
# runs as the host's uid and gid with no capability and no-new-privileges,
# keeps its Go caches in its own tmpfs and reaches the network for modules.
# Docker is reached through the local-socket pinning of docker-endpoint.sh. Any
# failing git command stops the run before docker is called.
#
#   scripts/unit-linux.sh [--print-image | --snapshot <new directory>]
#
# --snapshot DIR only builds the snapshot into DIR (which must not exist), for
# the self-test.
#
# State: nothing is written to the repository (no object, no index change);
# the only leftover is a temporary directory in the OS temp area when the
# process is killed outright. A second run, an overlapping run and a run after
# a failed one are the same.
set -euo pipefail
set +xv
# No inherited git redirect may steer the snapshot to another repository,
# work tree, index or object store. Order matters: this runs before any git
# command below resolves a path or an object, so every answer comes from the
# repository found under $repo, never from a redirect the caller exported.
while IFS= read -r v; do unset "$v"; done < <(env | sed -n 's/^\(GIT_[A-Za-z0-9_]*\)=.*/\1/p')
# No fsmonitor daemon may start in the source repository (core.fsmonitor=true
# would start one on the first git add), and no repository hook may run (the
# temporary index's git add would fire post-index-change): every git call
# below turns both off.
git() { command git -c core.fsmonitor=false -c core.hooksPath=/dev/null "$@"; }

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
dockerfile=$repo/deploy/Dockerfile

die() {
	echo "unit-linux: $*" >&2
	exit 1
}

mode=run
snapdir=
usage="usage: unit-linux.sh [--print-image | --snapshot <new directory>]"
case $# in
0) ;;
1) [[ $1 == --print-image ]] || die "unknown argument '$1' ($usage)"; mode=print ;;
2) [[ $1 == --snapshot ]] || die "unknown argument '$1' ($usage)"; mode=snapshot; snapdir=$2 ;;
*) die "$usage" ;;
esac

[[ -f $dockerfile ]] || die "$dockerfile not found"
image=$(sed -nE 's/^FROM (golang:[^ ]+@sha256:[0-9a-f]{64}) AS build$/\1/p' "$dockerfile")
[[ -n $image && $image != *$'\n'* ]] || die "$dockerfile has no 'FROM golang:<tag>@sha256:<digest> AS build' line (the Go image must be pinned by digest)"
if [[ $mode == print ]]; then
	echo "$image"
	exit 0
fi

tmp=$(mktemp -d "${TMPDIR:-/tmp}/unit-linux.XXXXXX")
trap 'rm -rf "$tmp"' EXIT

# snapshot DIR: unpacks the tree of the real index plus the working changes
# into DIR. Every git command runs against a disposable object database
# ($tmp/objects, with the repository's own objects readable as an alternate),
# so nothing is written to the repository's object store. The temporary index
# starts as a copy of the real index, so tracked membership follows the
# developer's index (a staged removal stays removed); git add -A then adds the
# working changes and the untracked, non-ignored files.
# refuse_unmirrorable_index: dies naming the paths (or the files) that
# a copy of the real index cannot stand for. Runs before any GIT_* export.
refuse_unmirrorable_index() {
	local rec tag path n shared split present hidden unmerged
	# NUL-delimited records read from a file (so the producer's status is
	# checked, and the whole list is read without closing a pipe early): the
	# status letter is only the start of a record, never of a line inside a
	# path. Only the first five offenders are kept.
	git -C "$repo" ls-files -v -z >"$tmp/ls-v" || die "git ls-files -v failed"
	n=0 hidden=
	while IFS= read -r -d '' rec; do
		tag=${rec:0:1}
		path=${rec:2}
		# Spelled out: a range like [a-z] also matches uppercase letters in
		# bash 3.2 under a UTF-8 locale.
		case $tag in
		[abcdefghijklmnopqrstuvwxyz] | S) ;;
		*) continue ;;
		esac
		if ((n < 5)); then
			hidden+="$(printf '%q' "$path") ($tag) "
			n=$((n + 1))
		fi
	done <"$tmp/ls-v"
	[[ -z $hidden ]] || die "the index marks entries assume-unchanged or skip-worktree (lowercase tag: assume-unchanged, S: skip-worktree), so their edits would not be in the snapshot: $hidden(clear with git update-index --no-assume-unchanged / --no-skip-worktree)"
	git -C "$repo" ls-files -u -z >"$tmp/ls-u" || die "git ls-files -u failed"
	n=0 unmerged=
	while IFS= read -r -d '' rec; do
		path=${rec#*$'\t'}
		case " $unmerged" in *" $(printf '%q' "$path") "*) continue ;; esac
		if ((n < 5)); then
			unmerged+="$(printf '%q' "$path") "
			n=$((n + 1))
		fi
	done <"$tmp/ls-u"
	[[ -z $unmerged ]] || die "the index has unmerged entries (resolve them first): $unmerged"
	# A split index is whatever git says it is (a shared-index path), not a
	# file name pattern; a configured split mode (or one git cannot parse) is
	# refused too, since a write of the copy would then split it.
	shared=$(git -C "$repo" rev-parse --shared-index-path) || die "git rev-parse --shared-index-path failed"
	split=
	[[ -z $shared ]] || split="the index is split (shared index $shared)"
	if present=$(git -C "$repo" config --get core.splitIndex); then
		if ! present=$(git -C "$repo" config --type=bool --get core.splitIndex); then
			split="core.splitIndex is not a valid boolean"
		elif [[ $present == true ]]; then
			split="core.splitIndex is true"
		fi
	else
		(($? == 1)) || die "git config --get core.splitIndex failed"
	fi
	if [[ -n $split ]]; then
		die "$split; a snapshot could add a shared-index file to the git directory. Run: git config core.splitIndex false && git update-index --no-split-index (set the config first, or git splits the index again)"
	fi
}

snapshot() {
	local dir=$1 idx tree objdir realidx expected actual
	[[ ! -e $dir ]] || die "$dir exists; the snapshot needs a new directory"
	# Resolved here, before GIT_OBJECT_DIRECTORY is exported below (see there).
	objdir=$(git -C "$repo" rev-parse --path-format=absolute --git-path objects) || die "git rev-parse (objects) failed"
	realidx=$(git -C "$repo" rev-parse --path-format=absolute --git-path index) || die "git rev-parse (index) failed"
	[[ -f $realidx ]] || die "$realidx not found; is $repo a git repository?"
	refuse_unmirrorable_index
	mkdir -m 700 "$tmp/objects" || die "cannot create $tmp/objects"
	idx=$tmp/index
	cp "$realidx" "$idx" || die "cannot copy the index"
	# Load-bearing order: $objdir and $realidx were resolved above, while
	# GIT_OBJECT_DIRECTORY was still unset (resolved after the export, the
	# objects path would be the disposable directory, not the repository's, and
	# the alternate would point at itself); the export comes before the first
	# git command that writes (add, write-tree), so nothing is written to the
	# repository's object store.
	export GIT_OBJECT_DIRECTORY=$tmp/objects GIT_ALTERNATE_OBJECT_DIRECTORIES=$objdir GIT_INDEX_FILE=$idx
	git -C "$repo" add -A || die "git add -A failed (an untracked nested repository with no commit fails here, closed)"
	tree=$(git -C "$repo" write-tree) || die "git write-tree failed"
	[[ $tree =~ ^[0-9a-f]{40,64}$ ]] || die "git write-tree printed no tree id"
	mkdir -m 700 "$dir" || die "cannot create $dir"
	git -C "$repo" archive "$tree" | tar -x -C "$dir" || die "git archive of the snapshot tree failed"
	# Nothing may be dropped silently (export-ignore, export-subst do not
	# change the list, but a dropped path would): the extracted entries must be
	# exactly the tree's, a gitlink being an empty directory.
	expected=$(LC_ALL=C git -C "$repo" ls-tree -r -z --name-only "$tree" | tr '\0' '\n' | LC_ALL=C sort) || die "git ls-tree failed"
	actual=$(cd "$dir" && LC_ALL=C find . -mindepth 1 \( -type f -o -type l -o \( -type d -empty \) \) | sed 's|^\./||' | LC_ALL=C sort)
	if [[ $expected != "$actual" ]]; then
		die "the snapshot differs from its tree: $(diff <(echo "$expected") <(echo "$actual") | sed -n 's/^[<>] //p' | head -n 5 | tr '\n' ' ')"
	fi
	unset GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES GIT_INDEX_FILE
}

if [[ $mode == snapshot ]]; then
	snapshot "$snapdir"
	exit 0
fi

snapshot "$tmp/src"

# shellcheck disable=SC1091 # scripts/docker-endpoint.sh is checked on its own
. "$repo/scripts/docker-endpoint.sh"
pin_docker_endpoint || die "Docker is not usable"

docker run --rm \
	--user "$(id -u):$(id -g)" --cap-drop ALL --security-opt no-new-privileges:true \
	--mount "type=bind,source=$tmp/src,target=/src,readonly" \
	--tmpfs /tmp:rw,exec,size=4g,mode=1777 \
	-e HOME=/tmp -e GOCACHE=/tmp/gocache -e GOMODCACHE=/tmp/gomod -e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 \
	-w /src "$image" go test -count=1 ./...
