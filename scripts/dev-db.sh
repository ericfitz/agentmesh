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
# input. It also makes the development database agentmesh_dev for the compose
# server: the owner login agentmesh_owner (no privilege beyond login), its
# schema agentmesh_owner, the role agentmesh_runtime (no login) and the
# runtime login agentmesh_app, a member of that role alone. The superuser
# makes them over the container's local socket, never am_test_admin, so that
# role is a member of none of them; each run sets the logins' passwords as
# SCRAM verifiers, the same way. It writes the postgres key of
# .local/test-db.json and keeps every other key.
#
# Keys: ~/.keys/AGENTMESH_DEV_PG_SUPER_PW (the superuser's),
# ~/.keys/AGENTMESH_TEST_PG_PW (am_test_admin's),
# ~/.keys/AGENTMESH_DEV_PG_OWNER_PW (agentmesh_owner's) and
# ~/.keys/AGENTMESH_DEV_PG_APP_PW (agentmesh_app's) are generated when missing:
# written whole to a temporary file in ~/.keys, then published with ln, which
# never replaces an existing file. Every docker compose call runs through
# scripts/with-keys.sh.
#
# State: a second run changes nothing but the logins' password verifiers
# (same passwords, new salts) and rewrites the same postgres key. Overlapping runs are
# serialized by the machine-wide lock directory ~/.keys/.agentmesh-dev-db.lock:
# a run waits up to 120 s for it, then stops naming it. A second INT, TERM or
# HUP during the exit cleanup is ignored, so the locks are always released. It
# is never taken over: a lock left by a run that died is removed by hand. .local/test-db.json
# is merged under .local/test-db.json.lock (a wait of up to 10 s), which
# scripts/provision-test-adb.sh takes too, so neither drops the other's key.
# A run that failed midway is finished by the next: every step is idempotent;
# a temporary file it left is never read.
#
# Self-test overrides, honored only when AGENTMESH_KEYS_SELFTEST=1:
# AGENTMESH_KEYS_DIR, AGENTMESH_LOCAL_DIR, AGENTMESH_DEV_PROJECT (a compose
# project named agentmesh-devtest-*), AGENTMESH_DEV_PG_PORT and
# AGENTMESH_DEV_LOCK_WAIT (seconds, a positive integer, for both lock waits)
# and AGENTMESH_DEV_CLEANUP_HOLD (seconds, 1 to 60: the exit cleanup waits that
# long, after saying so, before it releases the locks, so a test can signal it).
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
owner_key=AGENTMESH_DEV_PG_OWNER_PW
app_key=AGENTMESH_DEV_PG_APP_PW
host=127.0.0.1
database=agentmesh_test
admin_user=am_test_admin
dev_database=agentmesh_dev
dev_owner=agentmesh_owner
dev_role=agentmesh_runtime
dev_app=agentmesh_app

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
	for v in "${selftest_required[@]}" AGENTMESH_DEV_LOCK_WAIT AGENTMESH_DEV_CLEANUP_HOLD; do
		[[ -z ${!v:-} ]] || die "$v is set but AGENTMESH_KEYS_SELFTEST is not 1; the self-test settings are for self-tests only"
	done
fi
lock_wait=120
json_lock_wait=10
if [[ -n ${AGENTMESH_DEV_LOCK_WAIT:-} ]]; then
	[[ $AGENTMESH_DEV_LOCK_WAIT =~ ^[1-9][0-9]{0,3}$ ]] || die "AGENTMESH_DEV_LOCK_WAIT $AGENTMESH_DEV_LOCK_WAIT is not a positive integer below 10000"
	lock_wait=$AGENTMESH_DEV_LOCK_WAIT json_lock_wait=$AGENTMESH_DEV_LOCK_WAIT
fi
cleanup_hold=0
if [[ -n ${AGENTMESH_DEV_CLEANUP_HOLD:-} ]]; then
	[[ $AGENTMESH_DEV_CLEANUP_HOLD =~ ^[1-9][0-9]?$ ]] || die "AGENTMESH_DEV_CLEANUP_HOLD $AGENTMESH_DEV_CLEANUP_HOLD is not a number of seconds from 1 to 60"
	((AGENTMESH_DEV_CLEANUP_HOLD <= 60)) ||
		die "AGENTMESH_DEV_CLEANUP_HOLD $AGENTMESH_DEV_CLEANUP_HOLD is not a number of seconds from 1 to 60"
	cleanup_hold=$AGENTMESH_DEV_CLEANUP_HOLD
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
	# A second INT, TERM or HUP must not abort the cleanup before the locks are
	# removed.
	trap '' INT TERM HUP
	if ((cleanup_hold > 0)); then
		echo "dev-db: cleanup holding for $cleanup_hold s" >&2
		sleep "$cleanup_hold"
	fi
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
gen_key "$owner_key"
gen_key "$app_key"

compose up -d --wait postgres >/dev/null ||
	die "docker compose up of the postgres service failed (see docker compose -p $project -f deploy/compose.yaml logs postgres)"

# verifier_of NAME: the SCRAM verifier of key NAME, printed by tools/pgscram.
verifier_of() {
	local v
	v=$(cd "$repo" && "$with_keys" "$1" -- go run ./tools/pgscram "$1") || die "tools/pgscram failed"
	[[ $v =~ ^SCRAM-SHA-256\$4096:[A-Za-z0-9+/=]+\$[A-Za-z0-9+/=]+:[A-Za-z0-9+/=]+$ ]] ||
		die "tools/pgscram printed something other than a verifier"
	printf '%s' "$v"
}
verifier=$(verifier_of "$admin_key")
owner_verifier=$(verifier_of "$owner_key")
app_verifier=$(verifier_of "$app_key")

# The statements, the verifiers included, go on standard input; none is an argument.
# The development logins are made here, by the superuser; the exact flags are
# restated on every run. In one transaction, before the passwords, the three
# development roles are converged: every membership into or out of them is
# revoked (each with its own grantor, CASCADE, so chained ADMIN grants go too)
# and the one allowed membership, agentmesh_app in agentmesh_runtime, is
# granted again; their attributes are restated; every setting of the roles,
# of the roles in agentmesh_dev and of the database is cleared; the database
# owner is set to postgres; and the database ACL is an allow list (every entry
# the owner granted to anyone else, PUBLIC included, is revoked with CASCADE,
# then CONNECT alone is granted to the owner login and the runtime login).
# Nothing here touches another role or database.
compose exec -T postgres psql -X -q -v ON_ERROR_STOP=1 -U postgres -d postgres >/dev/null <<SQL ||
SET client_min_messages = warning;
SELECT 'CREATE DATABASE $database' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = '$database') \gexec
SELECT 'CREATE ROLE $admin_user' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '$admin_user') \gexec
ALTER ROLE $admin_user LOGIN CREATEROLE NOSUPERUSER NOCREATEDB NOREPLICATION NOBYPASSRLS;
GRANT CREATE ON DATABASE $database TO $admin_user;
GRANT pg_signal_backend TO $admin_user;
ALTER ROLE $admin_user SET createrole_self_grant = 'set, inherit';
ALTER ROLE $admin_user PASSWORD '$verifier';
SELECT 'CREATE DATABASE $dev_database' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = '$dev_database') \gexec
SELECT 'CREATE ROLE $dev_owner' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '$dev_owner') \gexec
SELECT 'CREATE ROLE $dev_role' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '$dev_role') \gexec
SELECT 'CREATE ROLE $dev_app' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '$dev_app') \gexec
BEGIN;
-- Converge the three development roles to exactly the allowed state, whatever
-- they were before: every membership into or out of them is revoked, then the
-- one allowed membership is granted again, and every attribute is restated.
-- A grant of a managed role (the role is one of the three) is revoked with its
-- own grantor and CASCADE: what depends on it is a grant of that same role. A
-- grant to a managed login of an UNRELATED role is revoked without CASCADE: if
-- other roles hold that role through the login's grant option, the revoke is
-- refused (dependent privileges) and this run stops, naming the role, the
-- managed role and those grantees, for a database administrator to resolve by
-- hand; nothing of theirs is revoked. The edge is re-checked before each
-- revoke, because an earlier CASCADE may have removed it.
DO \$conv\$
DECLARE m record; deps text;
BEGIN
  FOR m IN
    SELECT am.roleid, am.member, am.grantor, r.rolname AS role_name, u.rolname AS member_name, g.rolname AS grantor_name,
           (r.rolname IN ('$dev_owner', '$dev_role', '$dev_app')) AS role_is_managed
    FROM pg_auth_members am
    JOIN pg_roles r ON r.oid = am.roleid
    JOIN pg_roles u ON u.oid = am.member
    JOIN pg_roles g ON g.oid = am.grantor
    WHERE r.rolname IN ('$dev_owner', '$dev_role', '$dev_app') OR u.rolname IN ('$dev_owner', '$dev_role', '$dev_app')
  LOOP
    CONTINUE WHEN NOT EXISTS (SELECT 1 FROM pg_auth_members x WHERE x.roleid = m.roleid AND x.member = m.member AND x.grantor = m.grantor);
    IF m.role_is_managed THEN
      EXECUTE format('REVOKE %I FROM %I GRANTED BY %I CASCADE', m.role_name, m.member_name, m.grantor_name);
    ELSE
      BEGIN
        EXECUTE format('REVOKE %I FROM %I GRANTED BY %I', m.role_name, m.member_name, m.grantor_name);
      EXCEPTION WHEN dependent_objects_still_exist THEN
        SELECT string_agg(pg_get_userbyid(d.member), ', ') INTO deps
        FROM pg_auth_members d WHERE d.roleid = m.roleid AND d.grantor = m.member;
        RAISE EXCEPTION 'dev-db: cannot revoke role % from the development role %: % hold it through that role''s grant; a database administrator must resolve it by hand (nothing was changed)',
          m.role_name, m.member_name, coalesce(deps, 'other roles');
      END;
    END IF;
  END LOOP;
END
\$conv\$;
ALTER ROLE $dev_owner LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS CONNECTION LIMIT -1 VALID UNTIL 'infinity';
ALTER ROLE $dev_role NOLOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS CONNECTION LIMIT -1 VALID UNTIL 'infinity';
ALTER ROLE $dev_app LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS CONNECTION LIMIT -1 VALID UNTIL 'infinity';
ALTER ROLE $dev_owner RESET ALL;
ALTER ROLE $dev_role RESET ALL;
ALTER ROLE $dev_app RESET ALL;
ALTER ROLE $dev_owner IN DATABASE $dev_database RESET ALL;
ALTER ROLE $dev_role IN DATABASE $dev_database RESET ALL;
ALTER ROLE $dev_app IN DATABASE $dev_database RESET ALL;
ALTER DATABASE $dev_database RESET ALL;
GRANT $dev_role TO $dev_app;
ALTER DATABASE $dev_database OWNER TO postgres;
-- The database's ACL is an allow list: every entry the owner (postgres) granted
-- to anyone but itself is revoked with CASCADE (which also removes whatever a
-- grantee passed on with a grant option, so a grant made by a non-owner goes
-- too), including PUBLIC's defaults; then CONNECT, and nothing else, is granted
-- to the owner login and the runtime login. The owner's own privileges stay.
DO \$acl\$
DECLARE a record;
BEGIN
  FOR a IN
    SELECT x.privilege_type AS priv,
           CASE WHEN x.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(x.grantee)) END AS who
    FROM pg_database d, aclexplode(coalesce(d.datacl, acldefault('d', d.datdba))) x
    WHERE d.datname = '$dev_database' AND x.grantor = d.datdba AND x.grantee <> d.datdba
  LOOP
    EXECUTE format('REVOKE %s ON DATABASE %I FROM %s CASCADE', a.priv, '$dev_database', a.who);
  END LOOP;
END
\$acl\$;
GRANT CONNECT ON DATABASE $dev_database TO $dev_owner, $dev_app;
-- Passwords last, after the grants and attributes are converged.
ALTER ROLE $dev_owner PASSWORD '$owner_verifier';
ALTER ROLE $dev_app PASSWORD '$app_verifier';
-- Verified before COMMIT: only the one allowed membership remains, and the
-- database ACL is exactly the allow list (the owner's own entries, and CONNECT
-- for the owner login and the runtime login, granted by the owner and not
-- grantable); anything else aborts the transaction.
DO \$verify\$
DECLARE n int;
BEGIN
  SELECT count(*) INTO n
  FROM pg_auth_members am JOIN pg_roles r ON r.oid = am.roleid JOIN pg_roles u ON u.oid = am.member
  WHERE (r.rolname IN ('$dev_owner', '$dev_role', '$dev_app') OR u.rolname IN ('$dev_owner', '$dev_role', '$dev_app'))
    AND NOT (r.rolname = '$dev_role' AND u.rolname = '$dev_app' AND NOT am.admin_option);
  IF n <> 0 THEN RAISE EXCEPTION 'dev-db: % unexpected role membership(s) remain on the development roles', n; END IF;
  IF NOT pg_has_role('$dev_app', '$dev_role', 'MEMBER') THEN RAISE EXCEPTION 'dev-db: $dev_app is not a member of $dev_role'; END IF;
  SELECT count(*) INTO n FROM pg_database d, aclexplode(coalesce(d.datacl, acldefault('d', d.datdba))) x
  WHERE d.datname = '$dev_database' AND NOT (
    x.grantee = d.datdba
    OR (x.grantee IN (SELECT oid FROM pg_roles WHERE rolname IN ('$dev_owner', '$dev_app'))
        AND x.privilege_type = 'CONNECT' AND x.grantor = d.datdba AND NOT x.is_grantable));
  IF n <> 0 THEN RAISE EXCEPTION 'dev-db: % entr(ies) of the ACL of $dev_database are not on the allow list', n; END IF;
  SELECT count(*) INTO n FROM pg_database d, aclexplode(d.datacl) x
  WHERE d.datname = '$dev_database' AND x.privilege_type = 'CONNECT'
    AND x.grantee IN (SELECT oid FROM pg_roles WHERE rolname IN ('$dev_owner', '$dev_app'));
  IF n <> 2 THEN RAISE EXCEPTION 'dev-db: CONNECT on $dev_database is not held by exactly the owner login and the runtime login'; END IF;
END
\$verify\$;
COMMIT;
\connect $dev_database
SET client_min_messages = warning;
CREATE SCHEMA IF NOT EXISTS $dev_owner AUTHORIZATION $dev_owner;
ALTER SCHEMA $dev_owner OWNER TO $dev_owner;
SQL
	die "preparing $database, $admin_user and the development database $dev_database failed"
verifier="" owner_verifier="" app_verifier=""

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

echo "dev-db: postgres is up on $host:$port (databases $database and $dev_database, roles $admin_user, $dev_owner, $dev_role and $dev_app)"
