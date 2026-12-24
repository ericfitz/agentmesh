#!/usr/bin/env bash
# Starts the checkout's local Postgres and prepares the test database.
# The main checkout uses compose project agentmesh-dev on 127.0.0.1:55433;
# linked worktrees derive their own compose project (agentmesh-wt-<8-hex>) and
# loopback port (55434..56433) from the canonical worktree path
# (scripts/lib/pg-target.sh).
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
# State:
# - Second run: reuses the running container's published port (no probe and no
#   container recreate), changes only the logins' password verifiers (same
#   passwords, new salts) and rewrites the same postgres key in
#   .local/test-db.json.
# - Port collision: the main checkout fails fast naming 55433 (never drifts off
#   55433). A linked worktree probes up to 32 ports in 55434..56433 (serialized
#   across fresh container startups by ~/.keys/.agentmesh-pg-port.lock) and
#   writes the bound port to .local/test-db.json; if all 32 are busy it fails.
# - Overlapping runs: runs in the same checkout serialize on its per-project
#   lock (~/.keys/.agentmesh-dev-db.lock for main, or
#   ~/.keys/.agentmesh-dev-db-<project>.lock for a worktree; wait up to 120 s).
#   Runs in different worktrees hold distinct project locks, containers, ports
#   and .local/test-db.json files, and do not block each other once started. A
#   second INT, TERM or HUP during the exit cleanup is ignored, so locks are
#   always released. Locks are never taken over: one left by a SIGKILLed run is
#   removed by hand. .local/test-db.json is merged under .local/test-db.json.lock
#   (wait up to 10 s), shared with scripts/provision-test-adb.sh.
# - Failed run leftovers: every SQL step is idempotent; a stopped/created
#   container is started or recreated on a free port keeping its pgdata volume;
#   temporary files are never read. Remove a worktree's container and volume
#   with scripts/dev-down.sh --purge (or --prune after the worktree is gone).
#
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

lock_wait=120
port_lock_wait=150
json_lock_wait=10
keys_dir=$HOME/.keys
local_dir=$repo/.local

# shellcheck source=scripts/lib/pg-target.sh
. "$repo/scripts/lib/pg-target.sh"
resolve_pg_target "$repo" || die "could not resolve Postgres target"
project=$pg_project
export AGENTMESH_DEV_WORKTREE=$pg_worktree

# The Docker endpoint: a local unix socket only, resolved before any key is
# touched and pinned for every docker call that follows.
# shellcheck disable=SC1091 # scripts/docker-endpoint.sh is checked on its own
. "$repo/scripts/docker-endpoint.sh"
pin_docker_endpoint || die "refused: see the line above"
endpoint=$DOCKER_HOST

"$repo/scripts/check-tools.sh" compose jq >/dev/null
command -v perl >/dev/null || die "perl is not on PATH"
docker info >/dev/null 2>&1 || die "Docker is not running at $endpoint (docker info failed); start Docker Desktop"
[[ -d $keys_dir && ! -L $keys_dir ]] || die "keys directory $keys_dir does not exist or is a symlink"
[[ ! -L $local_dir ]] || die "$local_dir is a symlink"
mkdir -p "$local_dir"

lock_dir=$keys_dir/$pg_db_lock
port_lock=$keys_dir/.agentmesh-pg-port.lock
json_lock=$local_dir/test-db.json.lock
own_lock=0
own_port_lock=0
own_json_lock=0
temps=()
cleanup() {
	local t
	# A second INT, TERM or HUP must not abort the cleanup before the locks are
	# removed.
	trap '' INT TERM HUP
	for t in ${temps[@]+"${temps[@]}"}; do rm -f "$t"; done
	if ((own_json_lock)); then rmdir "$json_lock" 2>/dev/null || true; fi
	if ((own_port_lock)); then rmdir "$port_lock" 2>/dev/null || true; fi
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

port=$(pg_running_port "$project" "$compose_file")
if [[ -z $port ]]; then
	take_lock "$port_lock" "$port_lock_wait"
	own_port_lock=1
	if ((pg_is_main)); then
		pg_port_free "$pg_base_port" ||
			die "127.0.0.1:$pg_base_port is already in use; the main checkout requires port $pg_base_port"
		port=$pg_base_port
	else
		for offset in $(seq 0 31); do
			cand=$((55434 + ((pg_base_port - 55434 + offset) % 1000)))
			if pg_port_free "$cand"; then
				port=$cand
				break
			fi
		done
		[[ -n $port ]] ||
			die "no free loopback port found for $project near $pg_base_port (tried 32 ports in 55434..56433)"
	fi
fi
export AGENTMESH_DEV_PG_PORT=$port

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
-- grant to a managed login of an UNRELATED role is revoked without CASCADE,
-- leaf-first so a managed role that granted the unrelated role to another
-- managed role is revoked cleanly before its parent grant. If an unrelated
-- role is still held by a non-managed grantee through a managed role's grant
-- option, the transaction aborts, naming the role, the managed role and those
-- grantees, for a database administrator to resolve by hand; nothing of theirs
-- is revoked and the development roles are not changed.
DO \$conv\$
DECLARE m record; deps text; revoked int;
BEGIN
  FOR m IN
    SELECT am.roleid, am.member, am.grantor, r.rolname AS role_name, u.rolname AS member_name, g.rolname AS grantor_name
    FROM pg_auth_members am
    JOIN pg_roles r ON r.oid = am.roleid
    JOIN pg_roles u ON u.oid = am.member
    JOIN pg_roles g ON g.oid = am.grantor
    WHERE r.rolname IN ('$dev_owner', '$dev_role', '$dev_app')
  LOOP
    CONTINUE WHEN NOT EXISTS (SELECT 1 FROM pg_auth_members x WHERE x.roleid = m.roleid AND x.member = m.member AND x.grantor = m.grantor);
    EXECUTE format('REVOKE %I FROM %I GRANTED BY %I CASCADE', m.role_name, m.member_name, m.grantor_name);
  END LOOP;
  LOOP
    revoked := 0;
    FOR m IN
      SELECT am.roleid, am.member, am.grantor, r.rolname AS role_name, u.rolname AS member_name, g.rolname AS grantor_name
      FROM pg_auth_members am
      JOIN pg_roles r ON r.oid = am.roleid
      JOIN pg_roles u ON u.oid = am.member
      JOIN pg_roles g ON g.oid = am.grantor
      WHERE u.rolname IN ('$dev_owner', '$dev_role', '$dev_app')
        AND r.rolname NOT IN ('$dev_owner', '$dev_role', '$dev_app')
        AND NOT EXISTS (
          SELECT 1 FROM pg_auth_members d
          WHERE d.roleid = am.roleid AND d.grantor = am.member
        )
    LOOP
      EXECUTE format('REVOKE %I FROM %I GRANTED BY %I', m.role_name, m.member_name, m.grantor_name);
      revoked := revoked + 1;
    END LOOP;
    EXIT WHEN revoked = 0;
  END LOOP;
  FOR m IN
    SELECT am.roleid, am.member, r.rolname AS role_name, u.rolname AS member_name
    FROM pg_auth_members am
    JOIN pg_roles r ON r.oid = am.roleid
    JOIN pg_roles u ON u.oid = am.member
    WHERE u.rolname IN ('$dev_owner', '$dev_role', '$dev_app')
      AND r.rolname NOT IN ('$dev_owner', '$dev_role', '$dev_app')
    ORDER BY EXISTS (
      SELECT 1 FROM pg_auth_members d JOIN pg_roles dm ON dm.oid = d.member
      WHERE d.roleid = am.roleid AND d.grantor = am.member
        AND dm.rolname NOT IN ('$dev_owner', '$dev_role', '$dev_app')
    ) DESC, r.rolname, u.rolname
  LOOP
    SELECT string_agg(pg_get_userbyid(d.member), ', ') INTO deps
    FROM pg_auth_members d WHERE d.roleid = m.roleid AND d.grantor = m.member;
    RAISE EXCEPTION 'dev-db: cannot revoke role % from the development role %: % hold it through that role''s grant; a database administrator must resolve it by hand (the development roles were not changed)',
      m.role_name, m.member_name, coalesce(deps, 'other roles');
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
