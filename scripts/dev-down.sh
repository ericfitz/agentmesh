#!/usr/bin/env bash
# Stops and removes the containers of this checkout's local stack (compose
# project agentmesh-dev in the main checkout, or agentmesh-wt-<hash> in a
# linked worktree via scripts/lib/pg-target.sh). The database volume is kept,
# so the next dev-up finds its schema applied; --purge removes the volume too
# (run it in a worktree before removing the worktree). --prune removes
# containers and volumes left behind by worktrees that no longer exist (never
# touches agentmesh-dev or any live worktree).
#
#   scripts/dev-down.sh [--purge | --prune]
#
# State: a second run finds nothing to remove and exits 0. It takes this
# project's lock directory (shared with dev-up), waiting up to 300 s, so it
# never removes containers under a running dev-up; the lock is never taken
# over. A run that failed midway is finished by the next. A second INT, TERM
# or HUP during the exit cleanup is ignored. The compose configuration needs
# no secret, so no key is loaded.
set -euo pipefail
set +xv
set +a
umask 077

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
compose_file=$repo/deploy/compose.yaml

die() {
	echo "dev-down: $*" >&2
	exit 1
}

# shellcheck source=scripts/lib/pg-target.sh
. "$repo/scripts/lib/pg-target.sh"
resolve_pg_target "$repo" || die "could not resolve Postgres target"
project=$pg_project

purge=()
prune=0
case $# in
0) ;;
1)
	case $1 in
	--purge) purge=(-v) ;;
	--prune) prune=1 ;;
	*) die "usage: dev-down.sh [--purge | --prune]" ;;
	esac
	;;
*) die "usage: dev-down.sh [--purge | --prune]" ;;
esac

# shellcheck disable=SC1091 # scripts/docker-endpoint.sh is checked on its own
. "$repo/scripts/docker-endpoint.sh"
pin_docker_endpoint || die "refused: see the line above"
"$repo/scripts/check-tools.sh" compose jq >/dev/null
docker info >/dev/null 2>&1 || die "Docker is not running (docker info failed); start Docker Desktop"
keys_dir=$HOME/.keys
[[ -d $keys_dir && ! -L $keys_dir ]] || die "keys directory $keys_dir does not exist or is a symlink"

if ((prune)); then
	((${BASH_VERSINFO[0]:-0} >= 4)) || die "--prune needs bash 4 or newer (found ${BASH_VERSION:-unknown})"
	wt_raw=$(git -C "$repo" worktree list --porcelain) || die "git worktree list failed"
	live=()
	while IFS= read -r line; do
		[[ $line == "worktree "* ]] || continue
		wt=${line#worktree }
		if [[ -d $wt ]]; then
			live+=("$(cd -- "$wt" && pwd -P)")
		else
			live+=("$wt")
		fi
	done <<<"$wt_raw"
	((${#live[@]} > 0)) || die "git worktree list returned no worktrees; refusing to prune"

	is_live() {
		local target=$1 item
		for item in "${live[@]}"; do
			[[ $item == "$target" ]] && return 0
		done
		return 1
	}

	cids_raw=$(docker ps -aq --filter 'label=agentmesh.worktree') || die "docker ps failed"
	vnames_raw=$(docker volume ls -q --filter 'label=agentmesh.worktree') || die "docker volume ls failed"

	tmp_pairs=$(mktemp)
	trap 'rm -f "$tmp_pairs"' EXIT

	declare -A proj_seen=()
	declare -A proj_keep=()
	declare -A proj_wt=()
	record_pairs() {
		local p wt
		while IFS= read -r -d '' p && IFS= read -r -d '' wt; do
			[[ $p =~ ^agentmesh-wt-[0-9a-f]{8}$ && -n $wt ]] || continue
			proj_seen["$p"]=1
			proj_wt["$p"]=$wt
			if [[ -e $wt ]] || is_live "$wt"; then
				proj_keep["$p"]=1
			fi
		done <"$1"
	}

	if [[ -n $cids_raw ]]; then
		cids=()
		while IFS= read -r id; do [[ -n $id ]] && cids+=("$id"); done <<<"$cids_raw"
		cjson=$(docker inspect "${cids[@]}") || die "docker inspect containers failed"
		jq -j '.[] | (.Config.Labels["com.docker.compose.project"] // ""), "\u0000", (.Config.Labels["agentmesh.worktree"] // ""), "\u0000"' <<<"$cjson" >"$tmp_pairs" ||
			die "jq failed on container labels"
		record_pairs "$tmp_pairs"
	fi
	if [[ -n $vnames_raw ]]; then
		vnames=()
		while IFS= read -r vn; do [[ -n $vn ]] && vnames+=("$vn"); done <<<"$vnames_raw"
		vjson=$(docker volume inspect "${vnames[@]}") || die "docker volume inspect failed"
		jq -j '.[] | (.Labels["com.docker.compose.project"] // ""), "\u0000", (.Labels["agentmesh.worktree"] // ""), "\u0000"' <<<"$vjson" >"$tmp_pairs" ||
			die "jq failed on volume labels"
		record_pairs "$tmp_pairs"
	fi

	pruned=0
	failed=0
	for p in "${!proj_seen[@]}"; do
		[[ -z ${proj_keep[$p]:-} ]] || continue
		if [[ -e "$keys_dir/.agentmesh-dev-db-$p.lock" || -e "$keys_dir/.agentmesh-dev-up-$p.lock" ]]; then
			echo "dev-down: skipping locked project $p" >&2
			continue
		fi
		if docker compose -p "$p" -f "$compose_file" down --remove-orphans -v; then
			# Remove any volume-only leftover that compose down skipped without containers.
			if docker volume inspect "${p}_pgdata" >/dev/null 2>&1 && ! docker volume rm "${p}_pgdata" >/dev/null; then
				echo "dev-down: failed to remove volume ${p}_pgdata" >&2
				failed=1
			else
				echo "dev-down: pruned $p (removed worktree ${proj_wt[$p]})"
				pruned=$((pruned + 1))
			fi
		else
			echo "dev-down: failed to prune $p" >&2
			failed=1
		fi
	done
	if ((pruned == 0 && failed == 0)); then
		echo "dev-down: no orphaned worktree Postgres projects to prune"
	fi
	exit "$failed"
fi

lock_dir=$keys_dir/$pg_up_lock
own_lock=0
cleanup() {
	trap '' INT TERM HUP
	if ((own_lock)); then rmdir "$lock_dir" 2>/dev/null || true; fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

left=300
until mkdir "$lock_dir" 2>/dev/null; do
	((left > 0)) || die "another dev-up or dev-down holds the lock $lock_dir (if none is running, remove that directory)"
	sleep 1
	left=$((left - 1))
done
own_lock=1

docker compose -p "$project" -f "$compose_file" down --remove-orphans ${purge[@]+"${purge[@]}"}
echo "dev-down: the stack $project is down${purge[0]:+ and its volume removed}"
