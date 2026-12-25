#!/usr/bin/env bash
# Builds and starts the local development stack for this checkout (compose
# project agentmesh-dev in the main checkout, or agentmesh-wt-<hash> in a
# linked worktree via scripts/lib/pg-target.sh): the Postgres, a one-shot
# schema apply as the owner, and the server with TLS at https://localhost:8421.
#
#   scripts/dev-up.sh [--take-over HOLDER]
#
# In order: it checks its preconditions (a local Docker endpoint, tools, the
# keys directory); runs scripts/local-tls.sh (the local CA and server
# certificate) and scripts/dev-db.sh up (the postgres service, the databases,
# the logins and the role, their passwords from ~/.keys); builds the image
# agentmesh-server:dev (:<project> in a worktree); and starts the stack with docker compose up -d, which
# runs the schema apply to completion before it starts the server. It then
# waits for https://localhost:8421/livez to answer over TLS, trusting the
# local CA given to curl alone (never a system trust store).
#
# Passwords reach the containers only as compose secrets, each service its
# own, from the environment that scripts/with-keys.sh loads: the runtime
# user's for the server, the owner's for the schema apply, the superuser's for
# postgres. The server key is mounted read-only as that one file, and the
# containers run as the host user's uid and gid so its mode 0600 is kept.
# The server never restarts by itself (restart: "no"): a wrong password under
# a restart loop could lock the runtime login.
#
# --take-over HOLDER runs one extra schema apply with --take-over HOLDER, as a
# one-off container before the stack starts, and passes it to nothing else.
# dev-up never takes a lease over by itself: when the lease is held by an
# apply that died, the stack stays down, the holder and the command are
# printed, and the operator decides.
#
# State: a second run rebuilds nothing that did not change, finds the stopped
# schema apply and runs it again (0 statements), and leaves every container
# as it was. Overlapping runs (dev-up or dev-down) on the same project are
# serialized by its lock directory (~/.keys/.agentmesh-dev-up.lock for main, or
# ~/.keys/.agentmesh-dev-up-<project>.lock for a worktree): a run waits up to
# 300 s for it, then stops naming it; it is never taken over, so a lock left by
# a run that was killed is removed by hand. A run that failed midway leaves its
# containers and volume: the next run builds, applies and starts again from
# there; a schema apply that failed is retried (its lease, if the run died,
# needs --take-over). A second INT, TERM or HUP during the exit cleanup is
# ignored, so the lock is always released.
set -euo pipefail
set +xv
# No automatic export: an inherited allexport would put loaded keys in every
# child's environment.
set +a
umask 077

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
compose_file=$repo/deploy/compose.yaml
with_keys=$repo/scripts/with-keys.sh
keys=(AGENTMESH_DEV_PG_SUPER_PW AGENTMESH_DEV_PG_OWNER_PW AGENTMESH_DEV_PG_APP_PW)
base=https://localhost:8421

die() {
	echo "dev-up: $*" >&2
	exit 1
}

# shellcheck source=scripts/lib/pg-target.sh
. "$repo/scripts/lib/pg-target.sh"
resolve_pg_target "$repo" || die "could not resolve Postgres target"
project=$pg_project
export AGENTMESH_DEV_WORKTREE=$pg_worktree AGENTMESH_DEV_IMAGE_TAG=$pg_image_tag

take_over=""
case $# in
0) ;;
2)
	[[ $1 == --take-over ]] || die "usage: dev-up.sh [--take-over HOLDER]"
	take_over=$2
	[[ $take_over =~ ^[a-z0-9-]{1,64}$ ]] || die "the holder after --take-over must match ^[a-z0-9-]{1,64}$"
	;;
*) die "usage: dev-up.sh [--take-over HOLDER]" ;;
esac

# This script runs the real stack and sets these three itself; an inherited
# value is refused.
for v in AGENTMESH_DEV_UID AGENTMESH_DEV_GID AGENTMESH_DEV_TLS_SHA256; do
	[[ -z ${!v:-} ]] || die "$v is set; dev-up runs the real stack and takes no such setting"
done

# The server runs as the host user: refuse root before anything has a side effect.
host_uid=$(id -u)
host_gid=$(id -g)
[[ $host_uid != 0 ]] || die "the host user id is 0 (root); the server would run as root. Run as your own user"
[[ $host_gid != 0 ]] || die "the host group id is 0 (root); the server would run with group root. Run as a user whose primary group is not root"

# shellcheck disable=SC1091 # scripts/docker-endpoint.sh is checked on its own
. "$repo/scripts/docker-endpoint.sh"
pin_docker_endpoint || die "refused: see the line above"
"$repo/scripts/check-tools.sh" compose jq >/dev/null
command -v curl >/dev/null || die "curl is not on PATH"
docker info >/dev/null 2>&1 || die "Docker is not running (docker info failed); start Docker Desktop"
keys_dir=$HOME/.keys
[[ -d $keys_dir && ! -L $keys_dir ]] || die "keys directory $keys_dir does not exist or is a symlink"
[[ ! -L $repo/.local ]] || die "$repo/.local is a symlink"
mkdir -p "$repo/.local"

lock_dir=$keys_dir/$pg_up_lock
own_lock=0
temps=()
cleanup() {
	local t
	# A second INT, TERM or HUP must not abort the cleanup before the lock is removed.
	trap '' INT TERM HUP
	for t in ${temps[@]+"${temps[@]}"}; do rm -f "$t"; done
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

# shortcut: one server at a time on this machine, because every stack publishes
# port 8421; give a worktree a port of its own when two must run side by side.
# check_port: refuses when anything but this project's server holds the port.
check_port() {
	local holder
	holder=$(docker ps --filter publish=8421 --format '{{.Label "com.docker.compose.project"}}') || die "docker ps failed"
	[[ $holder != "$project" ]] || return 0
	[[ -z $holder ]] || die "port 8421 is used by the stack $holder; run scripts/dev-down.sh in its checkout first"
	pg_port_free 8421 || die "port 8421 is in use by another program; stop it first"
}
check_port

bash "$repo/scripts/local-tls.sh"
bash "$repo/scripts/dev-db.sh" up

for f in "$keys_dir/agentmesh-dev-server.key" "$repo/.local/tls/server.crt" "$repo/.local/tls/ca.crt"; do
	[[ -f $f ]] || die "$f does not exist after local-tls.sh"
done

AGENTMESH_DEV_UID=$host_uid
AGENTMESH_DEV_GID=$host_gid
# The server certificate's SHA-256 is a label of the server service, so a
# renewed certificate changes the service's configuration and compose
# recreates the container (a bind mount alone would leave it serving the old
# certificate from memory).
AGENTMESH_DEV_TLS_SHA256=$(shasum -a 256 "$repo/.local/tls/server.crt" | awk '{print $1}')
[[ $AGENTMESH_DEV_TLS_SHA256 =~ ^[0-9a-f]{64}$ ]] || die "could not fingerprint $repo/.local/tls/server.crt"
AGENTMESH_DEV_PG_PORT=$(jq -r '.postgres.port // empty' "$repo/.local/test-db.json" 2>/dev/null || true)
if [[ ! $AGENTMESH_DEV_PG_PORT =~ ^[1-9][0-9]{0,4}$ ]] || ((AGENTMESH_DEV_PG_PORT > 65535)); then
	die "could not read a valid postgres.port from $repo/.local/test-db.json after dev-db.sh up"
fi
export AGENTMESH_DEV_UID AGENTMESH_DEV_GID AGENTMESH_DEV_PG_PORT AGENTMESH_DEV_TLS_SHA256

compose() {
	"$with_keys" "${keys[@]}" -- docker compose -p "$project" -f "$compose_file" "$@"
}

# quiet LABEL COMMAND...: runs a command, keeping its output for a failure.
quiet() {
	local label=$1 log rc=0
	shift
	log=$(mktemp)
	temps+=("$log")
	"$@" >"$log" 2>&1 || rc=$?
	if ((rc != 0)); then
		tail -n 40 "$log" >&2
		die "$label failed (exit $rc)"
	fi
}

# apply_failure: what the schema apply said, and the way on when its lease is held.
apply_failure() {
	local text holder
	text=$(compose logs --no-color --tail 30 schema-apply 2>&1 || true)
	printf '%s\n' "$text" >&2
	holder=$(grep -Eo 'lease is held by [a-z0-9-]{1,64} and expired' <<<"$text" | tail -n 1 | awk '{print $5}' || true)
	if [[ -n $holder ]]; then
		echo "dev-up: the schema lease is held by $holder and has expired. If that apply has stopped, run: scripts/dev-up.sh --take-over $holder" >&2
	fi
}

quiet "docker compose build" compose build server

if [[ -n $take_over ]]; then
	compose run --rm --no-deps -T schema-apply admin schema apply --config /etc/agentmesh/apply.yaml --take-over "$take_over" ||
		die "the schema apply with --take-over $take_over failed"
fi

up_err=$(mktemp)
temps+=("$up_err")
if ! compose up -d --no-build --remove-orphans >/dev/null 2>"$up_err"; then
	tail -n 20 "$up_err" >&2
	apply_failure
	# Another stack may have taken the port since the check above.
	check_port
	die "docker compose up failed; the server was not started"
fi

ready=0
for _ in $(seq 1 60); do
	if [[ $(curl -sS --max-time 5 --cacert "$repo/.local/tls/ca.crt" -o /dev/null -w '%{http_code}' "$base/livez" 2>/dev/null || true) == 200 ]]; then
		ready=1
		break
	fi
	sleep 1
done
if ((!ready)); then
	compose logs --no-color --tail 30 server >&2 || true
	die "the server did not answer $base/livez within 60 s"
fi
echo "dev-up: the server is at $base (trust $repo/.local/tls/ca.crt)"
