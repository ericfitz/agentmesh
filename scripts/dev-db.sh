#!/usr/bin/env bash
# Starts the local development Postgres (compose project agentmesh-dev) and
# prepares the test database.
#
#   scripts/dev-db.sh up
#
# up refuses a Docker endpoint that is not a local unix socket (DOCKER_HOST, or
# the active context's endpoint) before any key is generated or loaded, and pins
# every docker call to that endpoint. It starts the postgres service and waits
# for its health check, then, from inside the container over its local socket:
# creates the database agentmesh_test and the role am_test_admin (login,
# CREATEROLE, CREATE on the database, member of pg_signal_backend; not a
# superuser) if missing, and on every run sets its createrole_self_grant to
# 'set, inherit' and its password, sent as a SCRAM verifier on psql's standard
# input. It writes the postgres key of .local/test-db.json and keeps every
# other key.
#
# Keys: ~/.keys/AGENTMESH_DEV_PG_SUPER_PW (the superuser's) and
# ~/.keys/AGENTMESH_TEST_PG_PW (am_test_admin's) are generated when missing:
# written whole to a temporary file in ~/.keys, then published with ln, which
# never replaces an existing file. Every docker compose call runs through
# scripts/with-keys.sh.
#
# State: a second run changes nothing but the role's password verifier (same
# password, new salt) and rewrites the same postgres key. Overlapping runs are
# serialized by the machine-wide lock directory ~/.keys/.agentmesh-dev-db.lock:
# a run waits up to 120 s for it, then stops naming it. It is never taken
# over: a lock left by a run that died is removed by hand. .local/test-db.json
# is merged under .local/test-db.json.lock (a wait of up to 10 s), which
# scripts/provision-test-adb.sh takes too, so neither drops the other's key.
# A run that failed midway is finished by the next: every step is idempotent;
# a temporary file it left is never read.
#
# Self-test overrides, honored only when AGENTMESH_KEYS_SELFTEST=1:
# AGENTMESH_KEYS_DIR, AGENTMESH_LOCAL_DIR, AGENTMESH_DEV_PROJECT (a compose
# project named agentmesh-devtest-*), AGENTMESH_DEV_PG_PORT and
# AGENTMESH_DEV_LOCK_WAIT (seconds, a positive integer, for both lock waits).
set -euo pipefail
set +xv
# No automatic export: an inherited allexport would put the generated values in
# every child's environment.
set +a
umask 077

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
compose_file=$repo/deploy/compose.yaml
with_keys=$repo/scripts/with-keys.sh
super_key=AGENTMESH_DEV_PG_SUPER_PW
admin_key=AGENTMESH_TEST_PG_PW
host=127.0.0.1
database=agentmesh_test
admin_user=am_test_admin

die() {
	echo "dev-db: $*" >&2
	exit 1
}

[[ $# -eq 1 && $1 == up ]] || die "usage: dev-db.sh up"

# Self-test mode is one switch, checked before any key is read or any docker
# call: with AGENTMESH_KEYS_SELFTEST=1 every self-test setting is required and
# the project must be agentmesh-devtest-*; without it, none may be set.
selftest_required=(AGENTMESH_KEYS_DIR AGENTMESH_LOCAL_DIR AGENTMESH_DEV_PROJECT AGENTMESH_DEV_PG_PORT)
if [[ ${AGENTMESH_KEYS_SELFTEST:-} == 1 ]]; then
	for v in "${selftest_required[@]}"; do
		[[ -n ${!v:-} ]] || die "self-test mode (AGENTMESH_KEYS_SELFTEST=1) needs $v"
	done
	[[ $AGENTMESH_DEV_PROJECT =~ ^agentmesh-devtest-[a-z0-9]+$ ]] ||
		die "AGENTMESH_DEV_PROJECT $AGENTMESH_DEV_PROJECT is not of the form agentmesh-devtest-[a-z0-9]+"
else
	[[ -z ${AGENTMESH_KEYS_SELFTEST:-} ]] || die "AGENTMESH_KEYS_SELFTEST is set to something other than 1"
	for v in "${selftest_required[@]}" AGENTMESH_DEV_LOCK_WAIT; do
		[[ -z ${!v:-} ]] || die "$v is set but AGENTMESH_KEYS_SELFTEST is not 1; the self-test settings are for self-tests only"
	done
fi
lock_wait=120
json_lock_wait=10
if [[ -n ${AGENTMESH_DEV_LOCK_WAIT:-} ]]; then
	[[ $AGENTMESH_DEV_LOCK_WAIT =~ ^[1-9][0-9]{0,3}$ ]] || die "AGENTMESH_DEV_LOCK_WAIT $AGENTMESH_DEV_LOCK_WAIT is not a positive integer below 10000"
	lock_wait=$AGENTMESH_DEV_LOCK_WAIT json_lock_wait=$AGENTMESH_DEV_LOCK_WAIT
fi
keys_dir=${AGENTMESH_KEYS_DIR:-$HOME/.keys}
local_dir=${AGENTMESH_LOCAL_DIR:-$repo/.local}
project=${AGENTMESH_DEV_PROJECT:-agentmesh-dev}
port=${AGENTMESH_DEV_PG_PORT:-55433}
if ! [[ $port =~ ^[0-9]{4,5}$ ]] || ((10#$port < 1024 || 10#$port > 65535)); then
	die "port $port is not a number from 1024 to 65535"
fi
export AGENTMESH_DEV_PG_PORT=$port

# The Docker endpoint: a local unix socket only, resolved before any key is
# touched and pinned for every docker call that follows.
# shellcheck disable=SC1091 # scripts/docker-endpoint.sh is checked on its own
. "$repo/scripts/docker-endpoint.sh"
pin_docker_endpoint || die "refused: see the line above"
endpoint=$DOCKER_HOST

"$repo/scripts/check-tools.sh" compose jq >/dev/null
docker info >/dev/null 2>&1 || die "Docker is not running at $endpoint (docker info failed); start Docker Desktop"
[[ -d $keys_dir && ! -L $keys_dir ]] || die "keys directory $keys_dir does not exist or is a symlink"
[[ ! -L $local_dir ]] || die "$local_dir is a symlink"
mkdir -p "$local_dir"

lock_dir=$keys_dir/.agentmesh-dev-db.lock
json_lock=$local_dir/test-db.json.lock
own_lock=0
own_json_lock=0
temps=()
cleanup() {
	local t
	for t in ${temps[@]+"${temps[@]}"}; do rm -f "$t"; done
	if ((own_json_lock)); then rmdir "$json_lock" 2>/dev/null || true; fi
	if ((own_lock)); then rmdir "$lock_dir" 2>/dev/null || true; fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

# take_lock DIR SECONDS: creates DIR, polling about once a second while
# another run holds it; after SECONDS it stops naming DIR. Never taken over.
take_lock() {
	local dir=$1 left=$2
	until mkdir "$dir" 2>/dev/null; do
		((left > 0)) || die "another run holds the lock $dir (if none is running, remove that directory)"
		sleep 1
		left=$((left - 1))
	done
}

take_lock "$lock_dir" "$lock_wait"
own_lock=1

# gen_key NAME: publishes ~/.keys/NAME (mode 0600) holding a 24-character
# [A-Za-z0-9] value with a lower-case letter, an upper-case letter and a digit.
# The file is written whole to a temporary name first and linked into place;
# ln never replaces an existing file, and an existing file is left as it is.
gen_key() {
	local name=$1 file=$keys_dir/$1 value="" tmp
	[[ -e $file || -L $file ]] && return 0
	while ! [[ ${#value} -eq 24 && $value =~ [A-Z] && $value =~ [a-z] && $value =~ [0-9] ]]; do
		value=$(head -c 512 /dev/urandom | LC_ALL=C tr -dc 'A-Za-z0-9' | cut -c1-24)
	done
	tmp=$(mktemp "$keys_dir/.$name.XXXXXXXX") || die "could not create a temporary file in $keys_dir"
	temps+=("$tmp")
	printf "export %s='%s'\n" "$name" "$value" >"$tmp" || die "could not write $tmp"
	value=""
	if ln "$tmp" "$file" 2>/dev/null; then
		echo "dev-db: generated $file"
	elif [[ ! -e $file ]]; then
		die "could not create $file"
	fi
	rm -f "$tmp"
}

compose() {
	"$with_keys" "$super_key" -- docker compose -p "$project" -f "$compose_file" "$@"
}

gen_key "$super_key"
gen_key "$admin_key"

compose up -d --wait postgres >/dev/null ||
	die "docker compose up of the postgres service failed (see docker compose -p $project -f deploy/compose.yaml logs postgres)"

verifier=$(cd "$repo" && "$with_keys" "$admin_key" -- go run ./tools/pgscram "$admin_key") ||
	die "tools/pgscram failed"
[[ $verifier =~ ^SCRAM-SHA-256\$4096:[A-Za-z0-9+/=]+\$[A-Za-z0-9+/=]+:[A-Za-z0-9+/=]+$ ]] ||
	die "tools/pgscram printed something other than a verifier"

# The statements, the verifier included, go on standard input; none is an argument.
compose exec -T postgres psql -X -q -v ON_ERROR_STOP=1 -U postgres -d postgres >/dev/null <<SQL ||
SET client_min_messages = warning;
SELECT 'CREATE DATABASE $database' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = '$database') \gexec
SELECT 'CREATE ROLE $admin_user' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '$admin_user') \gexec
ALTER ROLE $admin_user LOGIN CREATEROLE NOSUPERUSER NOCREATEDB NOREPLICATION NOBYPASSRLS;
GRANT CREATE ON DATABASE $database TO $admin_user;
GRANT pg_signal_backend TO $admin_user;
ALTER ROLE $admin_user SET createrole_self_grant = 'set, inherit';
ALTER ROLE $admin_user PASSWORD '$verifier';
SQL
	die "preparing $database and $admin_user failed"
verifier=""

# .local/test-db.json: read, merge and rename under the shared lock.
copy=$local_dir/test-db.json
take_lock "$json_lock" "$json_lock_wait"
own_json_lock=1
[[ ! -L $copy ]] || die "$copy is a symlink"
prev='{}'
if [[ -e $copy ]]; then
	prev=$(jq -c -s -e 'select(length == 1 and (.[0] | type == "object")) | .[0]' "$copy" 2>/dev/null) ||
		die "$copy cannot be read or is not exactly one JSON object; it is left unchanged (fix it, then run again)"
fi
tmp_json=$(mktemp "$local_dir/.test-db.json.XXXXXXXX") || die "could not create a temporary file in $local_dir"
temps+=("$tmp_json")
jq --arg h "$host" --argjson p "$port" --arg d "$database" --arg u "$admin_user" \
	'.postgres = {host: $h, port: $p, database: $d, admin_user: $u}' <<<"$prev" >"$tmp_json"
mv -f "$tmp_json" "$copy"
# The locks are released by the exit cleanup alone, while this run owns them.

echo "dev-db: postgres is up on $host:$port (database $database, role $admin_user)"
