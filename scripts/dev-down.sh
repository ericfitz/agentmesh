#!/usr/bin/env bash
# Stops and removes the containers of this checkout's local stack (compose
# project agentmesh-dev in the main checkout, or agentmesh-wt-<hash> in a
# linked worktree via scripts/lib/pg-target.sh). The database volume is kept,
# so the next dev-up finds its schema applied; --purge removes the volume too,
# and a worktree's server image (run it in a worktree before removing the
# worktree). --prune removes containers, volumes and images left behind by worktrees that no longer exist (never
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

# rm_image TAG: removes a worktree's server image; a missing one is fine.
rm_image() { docker image rm "agentmesh-server:$1" >/dev/null 2>&1 || true; }

if ((prune)); then
	worktrees=$(git -C "$repo" worktree list --porcelain) || die "git worktree list failed"
	[[ $worktrees == "worktree "* ]] || die "git worktree list returned no worktrees; refusing to prune"
	pruned=0
	failed=0
	# Volumes first: compose down leaves a volume whose project has no
	# container. The second pass finds a project left with containers alone.
	for kind in volume container; do
		if [[ $kind == volume ]]; then list=(docker volume ls -q); else list=(docker container ls -aq); fi
		objects=$("${list[@]}" --filter 'label=agentmesh.worktree') || die "docker $kind ls failed"
		for o in $objects; do
			labels=$(docker "$kind" inspect "$o" | jq -r '.[0] | (.Config.Labels // .Labels) | .["com.docker.compose.project"] // "", .["agentmesh.worktree"] // ""') ||
				continue # gone since the listing: its project was pruned above, or its own dev-down ran
			{ IFS= read -r p && IFS= read -r wt; } <<<"$labels" || continue
			# A path that is not one line is not one dev-up wrote whole: kept.
			[[ $p =~ ^agentmesh-wt-[0-9a-f]{8}$ && -n $wt && $labels == "$p"$'\n'"$wt" ]] || continue
			if [[ -e $wt ]] || grep -Fxq -- "worktree $wt" <<<"$worktrees"; then continue; fi
			if [[ -e "$keys_dir/.agentmesh-dev-db-$p.lock" || -e "$keys_dir/.agentmesh-dev-up-$p.lock" ]]; then
				echo "dev-down: skipping locked project $p" >&2
				continue
			fi
			if docker compose -p "$p" -f "$compose_file" down --remove-orphans -v &&
				{ [[ $kind == container ]] || docker volume rm -f "$o" >/dev/null; }; then
				rm_image "$p"
				echo "dev-down: pruned $p (removed worktree $wt)"
				pruned=$((pruned + 1))
			else
				echo "dev-down: failed to prune $p" >&2
				failed=1
			fi
		done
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
if [[ -n ${purge[0]:-} && $pg_is_main == 0 ]]; then rm_image "$pg_image_tag"; fi
echo "dev-down: the stack $project is down${purge[0]:+ and its volume removed}"
