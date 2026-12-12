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
# git add -A fail, so the run fails closed there. No ignored file (.local/, .superpowers/, keys, test
# output), no .git and no file that is not in the tree is in it; a gitlink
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
# work tree, index or object store.
while IFS= read -r v; do unset "$v"; done < <(env | sed -n 's/^\(GIT_[A-Za-z0-9_]*\)=.*/\1/p')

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
snapshot() {
	local dir=$1 idx tree objdir realidx expected actual
	[[ ! -e $dir ]] || die "$dir exists; the snapshot needs a new directory"
	objdir=$(git -C "$repo" rev-parse --path-format=absolute --git-path objects) || die "git rev-parse (objects) failed"
	realidx=$(git -C "$repo" rev-parse --path-format=absolute --git-path index) || die "git rev-parse (index) failed"
	[[ -f $realidx ]] || die "$realidx not found; is $repo a git repository?"
	mkdir -m 700 "$tmp/objects" || die "cannot create $tmp/objects"
	idx=$tmp/index
	cp "$realidx" "$idx" || die "cannot copy the index"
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
