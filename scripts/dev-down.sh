#!/usr/bin/env bash
# Stops and removes the containers of the local development stack (compose
# project agentmesh-dev). The database volume is kept, so the next dev-up finds
# its schema applied; --purge removes the volume too.
#
#   scripts/dev-down.sh [--purge]
#
# State: a second run finds nothing to remove and exits 0. It takes the lock
# directory ~/.keys/.agentmesh-dev-up.lock that dev-up holds, waiting up to
# 300 s, so it never removes containers under a running dev-up; the lock is
# never taken over. A run that failed midway is finished by the next. A second
# INT, TERM or HUP during the exit cleanup is ignored. The compose
# configuration needs no secret, so no key is loaded.
set -euo pipefail
set +xv
set +a
umask 077

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
compose_file=$repo/deploy/compose.yaml
project=agentmesh-dev

die() {
	echo "dev-down: $*" >&2
	exit 1
}

purge=()
case $# in
0) ;;
1)
	[[ $1 == --purge ]] || die "usage: dev-down.sh [--purge]"
	purge=(-v)
	;;
*) die "usage: dev-down.sh [--purge]" ;;
esac
for v in AGENTMESH_KEYS_SELFTEST AGENTMESH_DEV_PROJECT AGENTMESH_DEV_PG_PORT; do
	[[ -z ${!v:-} ]] || die "$v is set; dev-down runs on the real stack and takes no such setting"
done

# shellcheck disable=SC1091 # scripts/docker-endpoint.sh is checked on its own
. "$repo/scripts/docker-endpoint.sh"
pin_docker_endpoint || die "refused: see the line above"
docker info >/dev/null 2>&1 || die "Docker is not running (docker info failed); start Docker Desktop"
keys_dir=$HOME/.keys
[[ -d $keys_dir && ! -L $keys_dir ]] || die "keys directory $keys_dir does not exist or is a symlink"

lock_dir=$keys_dir/.agentmesh-dev-up.lock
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
