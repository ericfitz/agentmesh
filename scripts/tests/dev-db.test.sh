#!/usr/bin/env bash
# Self-test for scripts/dev-db.sh. It runs against its own compose project
# (agentmesh-devtest-*), port, volume, keys directory and .local directory,
# never the shared agentmesh-dev project, and removes them all on exit
# (docker compose down -v drops the database with any role or schema a case
# made). Prints one line per case and a count; the container's log is written
# to .local/test-out/dev-db/.
set -euo pipefail
set +xv

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
# shellcheck source=scripts/lib/filestat.sh
. "$repo/scripts/lib/filestat.sh"
script=$repo/scripts/dev-db.sh
with_keys=$repo/scripts/with-keys.sh
compose_file=$repo/deploy/compose.yaml
out_dir=$repo/.local/test-out/dev-db

# The Docker endpoint is checked and pinned before any docker call, with the
# same rule as dev-db.sh: a remote endpoint stops the test before it touches
# anything.
# shellcheck disable=SC1091 # scripts/docker-endpoint.sh is checked on its own
. "$repo/scripts/docker-endpoint.sh"
pin_docker_endpoint || { echo "dev-db.test: refused: see the line above" >&2; exit 1; }

"$repo/scripts/check-tools.sh" compose jq >/dev/null
mkdir -p "$out_dir"

tmp=$(mktemp -d)
keys=$tmp/keys
local=$tmp/local
mkdir -m 700 "$keys"
mkdir "$local"
project=agentmesh-devtest-$(LC_ALL=C tr -dc 'a-z0-9' </dev/urandom | head -c 8 || true)
[[ $project =~ ^agentmesh-devtest-[a-z0-9]{8}$ ]] || { echo "dev-db.test: bad project name" >&2; exit 1; }
port=$((56000 + RANDOM % 1000))
container=$project-postgres-1
network=${project}_default

# The exit trap removes this test's compose project only once this run has
# checked that no such project or volume existed and has started creating it
# (made_project), and only that project.
made_project=0
teardown() {
	if ((made_project)); then
		AGENTMESH_DEV_PG_SUPER_PW=unused AGENTMESH_DEV_PG_PORT=$port \
			docker compose -p "$project" -f "$compose_file" down -v --remove-orphans >/dev/null 2>&1 || true
	fi
	rm -rf "$tmp"
}
trap teardown EXIT

# A project or volume of this name that already exists is not this run's:
# refuse it before any change, so the exit trap never touches it.
# Both lookups must succeed: a docker error stops here, while made_project is
# still 0, so the exit trap removes only this run's temporary directory.
existing=$(docker compose ls -a -q --filter "name=^$project\$") || {
	echo "dev-db.test: refused: the compose lookup (docker compose ls, for the project) failed" >&2
	exit 1
}
volumes=$(docker volume ls -q --filter "label=com.docker.compose.project=$project") || {
	echo "dev-db.test: refused: the volume lookup (docker volume ls) failed" >&2
	exit 1
}
existing+=$volumes
if [[ -n $existing ]]; then
	echo "dev-db.test: refused: a compose project or volume named $project already exists" >&2
	exit 1
fi

export AGENTMESH_KEYS_SELFTEST=1 AGENTMESH_KEYS_DIR=$keys AGENTMESH_LOCAL_DIR=$local
export AGENTMESH_DEV_PROJECT=$project AGENTMESH_DEV_PG_PORT=$port

run=0 passed=0 failed=0 failed_names=()
result() {
	run=$((run + 1))
	if (($2)); then
		passed=$((passed + 1))
		echo "PASS $1"
	else
		failed=$((failed + 1))
		failed_names+=("$1")
		echo "FAIL $1"
	fi
}

out="" rc=0
up() {
	set +e
	out=$(bash "$script" "$@" 2>&1)
	rc=$?
	set -e
}

# stamp: mode, inode and modification time of each key file (never its content).
# It keeps its own GNU-then-BSD form on purpose: it compares the raw output
# before and after a run (nothing is parsed, no result is validated), and the
# inode and mtime have no shared probe; scripts/lib/filestat.sh covers only the
# mode and owner.
stamp() { stat -c '%a %i %Y' "$keys/AGENTMESH_DEV_PG_SUPER_PW" "$keys/AGENTMESH_TEST_PG_PW" 2>/dev/null || stat -f '%p %i %m' "$keys/AGENTMESH_DEV_PG_SUPER_PW" "$keys/AGENTMESH_TEST_PG_PW"; }
# keyval NAME: a value from this test's own disposable keys directory.
# shellcheck disable=SC1090
keyval() { (set +u; . "$keys/$1"; printf '%s' "${!1}"); }
# holds FILE: whether FILE holds either generated value (no value is printed).
holds() {
	grep -q -F -f <(keyval AGENTMESH_DEV_PG_SUPER_PW; echo; keyval AGENTMESH_TEST_PG_PW; echo) "$1"
}

# 1. Usage.
ok=0
up down
if ((rc != 0)) && [[ $out == *"usage: dev-db.sh up"* ]]; then
	up
	((rc != 0)) && [[ $out == *usage* ]] && ok=1
fi
result "an argument other than up, or none, is refused with the usage" $ok

# 2. A remote Docker endpoint is refused before any key exists.
ok=0
DOCKER_HOST=tcp://192.0.2.1:2376 up up
if ((rc != 0)) && [[ $out == *"from DOCKER_HOST (scheme tcp) is not a local unix socket"* && -z $(ls -A "$keys") ]]; then
	ctxdir=$tmp/dockerconfig
	mkdir "$ctxdir"
	DOCKER_CONFIG=$ctxdir docker context create amtest-remote --docker host=tcp://192.0.2.2:2376 >/dev/null 2>&1
	# The parent pinned DOCKER_HOST; the context case runs without it.
	saved_host=$DOCKER_HOST
	unset DOCKER_HOST
	DOCKER_CONFIG=$ctxdir DOCKER_CONTEXT=amtest-remote up up
	export DOCKER_HOST=$saved_host
	((rc != 0)) && [[ $out == *"from the active context amtest-remote (scheme tcp) is not a local unix socket"* && -z $(ls -A "$keys") ]] && ok=1
fi
result "a remote Docker endpoint (DOCKER_HOST or the active context) is refused before any key is written" $ok

made_project=1

# 3. First run, under bash -x, with a partial temporary key file left behind:
# the generated values appear in no output, and the leftover never becomes a key.
printf "export AGENTMESH_TEST_PG_PW='partial'\n" >"$keys/.AGENTMESH_TEST_PG_PW.leftover"
chmod 600 "$keys/.AGENTMESH_TEST_PG_PW.leftover"
ok=0
set +e
bash -x "$script" up >"$tmp/first.out" 2>"$tmp/first.err"
rc=$?
set -e
if ((rc == 0)) && ! holds "$tmp/first.out" && ! holds "$tmp/first.err" &&
	[[ $(keyval AGENTMESH_TEST_PG_PW) =~ ^[A-Za-z0-9]{24}$ ]] &&
	[[ $(jq -r .postgres.port "$local/test-db.json") == "$port" ]]; then
	ok=1
fi
result "a first run under bash -x writes neither generated value to its output, and a partial temporary key is not used" $ok

before=$(stamp)

# 4. Second run.
ok=0
up up
((rc == 0)) && [[ $(stamp) == "$before" ]] && ok=1
result "a second up exits 0 and leaves the key files unchanged" $ok

# 5. Stop and up again (this test's project only).
ok=0
if AGENTMESH_DEV_PG_SUPER_PW=unused docker compose -p "$project" -f "$compose_file" stop postgres >/dev/null 2>&1; then
	up up
	((rc == 0)) && [[ $(docker inspect --format '{{.State.Health.Status}}' "$container") == healthy ]] && ok=1
fi
result "after docker compose stop, up brings it back" $ok

# 6. Two runs at once: the second waits for the first's lock.
ok=0
bash "$script" up >"$tmp/a.log" 2>&1 &
pa=$!
bash "$script" up >"$tmp/b.log" 2>&1 &
pb=$!
ra=0 rb=0
wait "$pa" || ra=$?
wait "$pb" || rb=$?
((ra == 0 && rb == 0)) && [[ $(stamp) == "$before" && ! -e $keys/.agentmesh-dev-db.lock ]] && ok=1
result "two up at once both exit 0" $ok

# 7. A lock left behind is never taken over.
ok=0
mkdir "$keys/.agentmesh-dev-db.lock"
AGENTMESH_DEV_LOCK_WAIT=2 up up
((rc != 0)) && [[ $out == *"$keys/.agentmesh-dev-db.lock"* && -d $keys/.agentmesh-dev-db.lock ]] && ok=1
rmdir "$keys/.agentmesh-dev-db.lock"
ok2=0
AGENTMESH_DEV_LOCK_WAIT=0 up up
((rc != 0)) && [[ $out == *"not a positive integer"* ]] && ok2=1
((ok2)) || ok=0
result "a leftover lock directory stops the run after the wait, naming it, and is not removed; a wait that is not a positive integer is refused" $ok

# 8. .local/test-db.json: a leftover temporary file is ignored; a broken copy
# is refused and left as it is; a held copy lock stops the write.
ok=0
printf 'junk' >"$local/.test-db.json.leftover"
jq '.oracle = {"connect": "kept"}' "$local/test-db.json" >"$tmp/j" && mv "$tmp/j" "$local/test-db.json"
up up
if ((rc == 0)) && [[ $(jq -r .oracle.connect "$local/test-db.json") == kept && $(jq -r .postgres.port "$local/test-db.json") == "$port" ]]; then
	printf '{broken' >"$local/test-db.json"
	up up
	if ((rc != 0)) && [[ $out == *"$local/test-db.json"* && $(cat "$local/test-db.json") == '{broken' ]]; then
		printf '{"oracle": {"connect": "kept"}}\n' >"$local/test-db.json"
		mkdir "$local/test-db.json.lock"
		AGENTMESH_DEV_LOCK_WAIT=1 up up
		((rc != 0)) && [[ $out == *"test-db.json.lock"* && $(jq -r '.postgres // "none"' "$local/test-db.json") == none ]] && ok=1
		rmdir "$local/test-db.json.lock"
	fi
fi
up up
((rc == 0)) || ok=0
result "test-db.json: a leftover temporary file is ignored, other keys are kept, a broken copy is refused unchanged, a held lock stops the write" $ok

# 9. Logins over TCP from the host to the published port.
ok=0
# go run's own "exit status 1" goes to stderr; only the helper's line is kept.
helper() { (cd "$repo" && go run ./scripts/tests/pglogin-helper "$@" 2>/dev/null) || true; }
nopw=$(helper "$port" postgres)
wrong=$(WRONG_PW="wrong-$RANDOM" helper "$port" postgres WRONG_PW)
good=$("$with_keys" AGENTMESH_TEST_PG_PW -- bash -c 'cd "$1" && go run ./scripts/tests/pglogin-helper "$2" am_test_admin AGENTMESH_TEST_PG_PW' _ "$repo" "$port" 2>/dev/null || true)
[[ $nopw == "SQLSTATE 28P01" && $wrong == "SQLSTATE 28P01" && $good == ok ]] && ok=1
result "from the host, a login as postgres with no or a wrong password fails (28P01) and am_test_admin logs in with its key" $ok

# client USER [psql args...]: psql over TCP from another container on this
# project's network, so the server's host rule (scram-sha-256) applies.
# PGPASSWORD passes by name only.
client() {
	local user=$1 image
	shift
	image=$(docker inspect --format '{{.Config.Image}}' "$container")
	docker run --rm -i --network "$network" -e PGPASSWORD "$image" \
		psql -X -w -h postgres -U "$user" -d agentmesh_test -v ON_ERROR_STOP=1 "$@"
}

# 10. Logins from another container.
ok=0
nopw=$(env -u PGPASSWORD bash -c "$(declare -f client); container=$container network=$network; client postgres -c 'SELECT 1'" 2>&1) || true
wrong=$(PGPASSWORD="wrong-$RANDOM" bash -c "$(declare -f client); container=$container network=$network; client postgres -c 'SELECT 1'" 2>&1) || true
[[ $nopw == *"no password supplied"* && $wrong == *"password authentication failed"* ]] && ok=1
result "from another container, a login as postgres with no or a wrong password fails" $ok

# 11. The admin's rights.
probe=devdb_selftest_$RANDOM$RANDOM
admin_out=$("$with_keys" AGENTMESH_TEST_PG_PW -- bash -c "$(declare -f client); container=$container network=$network
export PGPASSWORD=\$AGENTMESH_TEST_PG_PW; unset AGENTMESH_TEST_PG_PW
client am_test_admin -tA" <<SQL 2>&1 || true
SHOW createrole_self_grant;
CREATE ROLE $probe LOGIN;
CREATE SCHEMA $probe AUTHORIZATION $probe;
DROP SCHEMA $probe CASCADE;
DROP OWNED BY $probe;
DROP ROLE $probe;
SELECT 'sequence-done';
SQL
)
ok=0
[[ $(head -n 1 <<<"$admin_out") == "set, inherit" && $admin_out == *sequence-done* ]] && ok=1
result "am_test_admin has createrole_self_grant 'set, inherit' and can create and drop a role with its schema" $ok

# 12. The compose file.
ok=0
if ! grep -q 'POSTGRES_PASSWORD:' "$compose_file" && ! grep -q 'POSTGRES_HOST_AUTH_METHOD' "$compose_file"; then ok=1; fi
result "compose.yaml holds neither POSTGRES_PASSWORD: nor POSTGRES_HOST_AUTH_METHOD" $ok

# 13. The development database, its logins and its role.
# cluster SQL...: psql as the superuser over the container's local socket
# (the server's trust rule for its own socket), the statements on standard input.
cluster() {
	docker exec -i "$container" psql -X -q -t -A -v ON_ERROR_STOP=1 -U postgres -d postgres "$@"
}
ok=0
mode_ok=1
for k in AGENTMESH_DEV_PG_OWNER_PW AGENTMESH_DEV_PG_APP_PW; do
	km=$(file_mode "$keys/$k" 2>/dev/null) || km=none
	[[ -f $keys/$k && $km == 600 && $(keyval "$k") =~ ^[A-Za-z0-9]{24}$ ]] || mode_ok=0
done
((mode_ok)) && ok=1
result "the owner and runtime keys exist, mode 600, 24 characters" $ok

ok=0
roles=$(cluster <<'SQL' 2>&1 || true
SELECT string_agg(r, ',' ORDER BY r) FROM (
  SELECT format('%s:%s%s%s%s%s%s', rolname, rolcanlogin, rolsuper, rolcreaterole, rolcreatedb, rolreplication, rolbypassrls) AS r
  FROM pg_roles WHERE rolname IN ('agentmesh_owner', 'agentmesh_runtime', 'agentmesh_app')) x;
SELECT pg_has_role('agentmesh_app', 'agentmesh_runtime', 'MEMBER'),
       pg_has_role('agentmesh_app', 'agentmesh_owner', 'MEMBER'),
       pg_has_role('agentmesh_runtime', 'agentmesh_owner', 'MEMBER'),
       pg_has_role('am_test_admin', 'agentmesh_owner', 'MEMBER'),
       pg_has_role('am_test_admin', 'agentmesh_runtime', 'MEMBER'),
       EXISTS (SELECT FROM pg_database WHERE datname = 'agentmesh_dev');
SQL
)
[[ $(head -n 1 <<<"$roles") == "agentmesh_app:tfffff,agentmesh_owner:tfffff,agentmesh_runtime:ffffff" ]] &&
	[[ $(tail -n 1 <<<"$roles") == "t|f|f|f|f|t" ]] && ok=1
result "agentmesh_dev exists; owner and app log in, runtime does not, none is privileged; app is a member of the runtime role only; am_test_admin is a member of none" $ok

ok=0
schema_owner=$(cluster -d agentmesh_dev <<<"SELECT nspowner::regrole::text FROM pg_namespace WHERE nspname = 'agentmesh_owner';" 2>&1 || true)
[[ $schema_owner == agentmesh_owner ]] && ok=1
result "the schema agentmesh_owner in agentmesh_dev is owned by the owner login" $ok

# devclient USER KEY [psql args...]: psql from another container, KEY's value as the password.
devclient() {
	local user=$1 key=$2 image
	shift 2
	image=$(docker inspect --format '{{.Config.Image}}' "$container")
	"$with_keys" "$key" -- bash -c 'export PGPASSWORD=${!1}; shift; exec "$@"' _ "$key" \
		docker run --rm -i --network "$network" -e PGPASSWORD "$image" \
		psql -X -w -h postgres -U "$user" -d agentmesh_dev -v ON_ERROR_STOP=1 -tA "$@"
}
ok=0
app_out=$(devclient agentmesh_app AGENTMESH_DEV_PG_APP_PW -c 'SELECT current_user' 2>&1 || true)
owner_out=$(devclient agentmesh_owner AGENTMESH_DEV_PG_OWNER_PW -c 'CREATE TABLE agentmesh_owner.devdb_probe (a int); DROP TABLE agentmesh_owner.devdb_probe; SELECT current_user' 2>&1 || true)
app_ddl=$(devclient agentmesh_app AGENTMESH_DEV_PG_APP_PW -c 'CREATE TABLE agentmesh_owner.devdb_probe (a int)' 2>&1 || true)
cross=$(devclient agentmesh_app AGENTMESH_DEV_PG_OWNER_PW -c 'SELECT 1' 2>&1 || true)
[[ $app_out == agentmesh_app && $owner_out == *agentmesh_owner && $app_ddl == *"permission denied"* && $cross == *"password authentication failed"* ]] && ok=1
result "the app login connects and cannot create a table in the owner's schema, the owner login can, and each password is its own login's" $ok

# 14. The container's log.
ok=0
docker logs "$container" >"$out_dir/postgres.log" 2>&1 &&
	"$with_keys" --scan "$out_dir" AGENTMESH_DEV_PG_SUPER_PW AGENTMESH_TEST_PG_PW AGENTMESH_DEV_PG_OWNER_PW AGENTMESH_DEV_PG_APP_PW -- true >/dev/null && ok=1
result "the postgres container's log holds none of the four keys" $ok

# 15. A second INT, TERM or HUP during the exit cleanup does not abort it: the
# run's lock is removed. The self-test hold keeps the cleanup running long
# enough to signal it.
ok=0
AGENTMESH_DEV_CLEANUP_HOLD=8 bash "$script" up >"$tmp/hold.log" 2>&1 &
ph=$!
for _ in $(seq 1 120); do
	grep -q 'cleanup holding' "$tmp/hold.log" 2>/dev/null && break
	sleep 1
done
held=0
if grep -q 'cleanup holding' "$tmp/hold.log" 2>/dev/null; then
	held=1
	kill -TERM "$ph" 2>/dev/null || true
	kill -INT "$ph" 2>/dev/null || true
	kill -HUP "$ph" 2>/dev/null || true
fi
rh=0
wait "$ph" || rh=$?
((held && rh == 0)) && [[ ! -e $keys/.agentmesh-dev-db.lock ]] && ok=1
result "INT, TERM and HUP during the exit cleanup are ignored: the run ends 0 and its lock is removed" $ok

# 16. Drift is converged away. The fixture is checked: it must exit 0, and each
# drift class is asserted to have landed before up runs (a fixture that stopped
# halfway would make the case vacuous). Classes: an ADMIN option for am_test_admin
# on the owner; extra memberships of the app; the owner in the runtime role; a
# chained ADMIN grant (the app granted to stray with ADMIN OPTION, which grants
# it on to stray2); attributes; a role setting, a role-in-database setting and a
# database setting; the database owner; and ACL entries (a superuser CONNECT grant
# to a stray role, a TEMPORARY grant to PUBLIC made by a non-owner with GRANT
# OPTION).
ok=0
fixture_ok=0
cluster >"$tmp/fixture.out" 2>&1 <<'SQL' && fixture_ok=1
CREATE ROLE devdb_stray;
CREATE ROLE devdb_stray2;
CREATE ROLE devdb_stray3;
GRANT agentmesh_owner TO am_test_admin WITH ADMIN OPTION;
GRANT pg_read_server_files TO agentmesh_app;
GRANT devdb_stray3 TO agentmesh_app;
GRANT agentmesh_runtime TO agentmesh_owner;
GRANT agentmesh_app TO devdb_stray WITH ADMIN OPTION;
GRANT agentmesh_app TO devdb_stray2 GRANTED BY devdb_stray;
ALTER ROLE agentmesh_app CREATEDB CONNECTION LIMIT 1;
ALTER ROLE agentmesh_owner SET search_path = public;
ALTER ROLE agentmesh_app IN DATABASE agentmesh_dev SET work_mem = '64MB';
ALTER DATABASE agentmesh_dev SET statement_timeout = '1s';
GRANT CONNECT ON DATABASE agentmesh_dev TO devdb_stray3;
GRANT ALL ON DATABASE agentmesh_dev TO devdb_stray WITH GRANT OPTION;
SET ROLE devdb_stray;
GRANT TEMPORARY ON DATABASE agentmesh_dev TO PUBLIC;
RESET ROLE;
ALTER DATABASE agentmesh_dev OWNER TO am_test_admin;
SQL
landed=$(cluster <<'SQL' 2>&1 || true
SELECT (SELECT count(*) FROM pg_auth_members am JOIN pg_roles r ON r.oid = am.roleid JOIN pg_roles u ON u.oid = am.member WHERE r.rolname = 'agentmesh_owner' AND u.rolname = 'am_test_admin' AND am.admin_option)
 , (SELECT count(*) FROM pg_auth_members am JOIN pg_roles r ON r.oid = am.roleid JOIN pg_roles u ON u.oid = am.member WHERE r.rolname IN ('pg_read_server_files', 'devdb_stray3') AND u.rolname = 'agentmesh_app')
 , (SELECT count(*) FROM pg_auth_members am JOIN pg_roles r ON r.oid = am.roleid JOIN pg_roles u ON u.oid = am.member WHERE r.rolname = 'agentmesh_runtime' AND u.rolname = 'agentmesh_owner')
 , (SELECT count(*) FROM pg_auth_members am JOIN pg_roles r ON r.oid = am.roleid JOIN pg_roles u ON u.oid = am.member JOIN pg_roles g ON g.oid = am.grantor WHERE r.rolname = 'agentmesh_app' AND ((u.rolname = 'devdb_stray' AND am.admin_option) OR (u.rolname = 'devdb_stray2' AND g.rolname = 'devdb_stray')))
 , (SELECT count(*) FROM pg_roles WHERE rolname = 'agentmesh_app' AND rolcreatedb AND rolconnlimit = 1)
 , (SELECT count(*) FROM pg_roles WHERE rolname = 'agentmesh_owner' AND rolconfig IS NOT NULL)
 , (SELECT count(*) FROM pg_db_role_setting s JOIN pg_database d ON d.oid = s.setdatabase WHERE d.datname = 'agentmesh_dev')
 , (SELECT count(*) FROM pg_database WHERE datname = 'agentmesh_dev' AND pg_get_userbyid(datdba) = 'am_test_admin')
 , (SELECT count(*) FROM pg_database d, aclexplode(d.datacl) x WHERE d.datname = 'agentmesh_dev' AND x.grantee = 0 AND x.grantor = (SELECT oid FROM pg_roles WHERE rolname = 'devdb_stray'))
 , (SELECT count(*) FROM pg_database d, aclexplode(d.datacl) x WHERE d.datname = 'agentmesh_dev' AND x.privilege_type = 'CONNECT' AND x.grantee = (SELECT oid FROM pg_roles WHERE rolname = 'devdb_stray3'));
SQL
)
# 1 admin, 2 extra memberships, 1 owner in runtime, 2 chain rows, 1 attributes,
# 1 role setting, 2 database-level settings (role-in-database and database), 1 owner,
# 1 PUBLIC grant by a non-owner (made under the new owner: grantor re-owned), 1 CONNECT:
# the counts are compared as one row.
landed_ok=0
[[ $landed == "1|2|1|2|1|1|2|1|1|1" ]] && landed_ok=1
up up
((rc == 0)) || echo "dev-db.test: case 16: up after the drift failed: $out" >&2
conv=$(cluster <<'SQL' 2>&1 || true
SELECT count(*) FROM pg_auth_members am JOIN pg_roles r ON r.oid = am.roleid JOIN pg_roles u ON u.oid = am.member
  WHERE r.rolname IN ('agentmesh_owner', 'agentmesh_runtime', 'agentmesh_app') OR u.rolname IN ('agentmesh_owner', 'agentmesh_runtime', 'agentmesh_app');
SELECT pg_has_role('agentmesh_app', 'agentmesh_runtime', 'MEMBER'), pg_has_role('am_test_admin', 'pg_signal_backend', 'MEMBER');
SELECT rolcreatedb, rolconnlimit, coalesce(rolconfig::text, 'none') FROM pg_roles WHERE rolname IN ('agentmesh_app', 'agentmesh_owner') ORDER BY rolname;
SELECT pg_get_userbyid(datdba), coalesce(datacl::text, 'none') FROM pg_database WHERE datname = 'agentmesh_dev';
SELECT count(*) FROM pg_db_role_setting s JOIN pg_database d ON d.oid = s.setdatabase WHERE d.datname = 'agentmesh_dev';
SQL
)
cluster >/dev/null 2>&1 <<<"DROP ROLE devdb_stray; DROP ROLE devdb_stray2; DROP ROLE devdb_stray3;" || true
acl=$(sed -n 5p <<<"$conv")
((fixture_ok)) || echo "dev-db.test: case 16: the drift fixture failed: $(cat "$tmp/fixture.out")" >&2
((landed_ok)) || echo "dev-db.test: case 16: the drift did not fully land (counts: $landed)" >&2
[[ $(sed -n 1p <<<"$conv") == 1 && $(sed -n 2p <<<"$conv") == "t|t" &&
	$(sed -n 3p <<<"$conv") == "f|-1|none" && $(sed -n 4p <<<"$conv") == "f|-1|none" &&
	$acl == "postgres|{postgres=CTc/postgres,agentmesh_owner=c/postgres,agentmesh_app=c/postgres}" &&
	$(sed -n 6p <<<"$conv") == 0 ]] && ((fixture_ok && landed_ok && rc == 0)) && ok=1
((ok)) || printf 'dev-db.test: case 16: state after up (memberships; app/runtime membership; app, owner attributes; database owner, settings, ACL; setting rows):\n%s\n' "$conv" >&2
result "after drift in every class (memberships, a chained ADMIN grant, attributes, role, role-in-database and database settings, the database owner, ACL entries), up converges to the one allowed membership and restates the rest" $ok

# 17. A grant of an UNRELATED role to a managed login is not revoked with CASCADE:
# when another role holds that role through the login's grant option, up refuses,
# naming the role and the login, and the other role's membership is untouched.
ok=0
cluster >"$tmp/fixture17.out" 2>&1 <<'SQL' && f17=1 || f17=0
CREATE ROLE devdb_r;
CREATE ROLE devdb_u;
GRANT devdb_r TO agentmesh_app WITH ADMIN OPTION;
GRANT devdb_r TO devdb_u GRANTED BY agentmesh_app;
SQL
held() { cluster <<<"SELECT count(*) FROM pg_auth_members am JOIN pg_roles r ON r.oid = am.roleid JOIN pg_roles u ON u.oid = am.member WHERE r.rolname = 'devdb_r' AND u.rolname = 'devdb_u';" 2>&1 || true; }
before17=$(held)
up up
refuse_rc=$rc refuse_out=$out
after17=$(held)
cluster >/dev/null 2>&1 <<'SQL' || true
REVOKE devdb_r FROM devdb_u GRANTED BY agentmesh_app;
REVOKE devdb_r FROM agentmesh_app;
DROP ROLE devdb_u;
DROP ROLE devdb_r;
SQL
up up
((f17 && refuse_rc != 0 && rc == 0)) && [[ $before17 == 1 && $after17 == 1 && $refuse_out == *devdb_r* && $refuse_out == *agentmesh_app* && $refuse_out == *devdb_u* && $refuse_out == *"by hand"* ]] && ok=1
result "a grant of an unrelated role to a managed login with dependent grants makes up refuse, naming the role, the login and the dependents, and the dependent membership is untouched; once removed, up succeeds" $ok

echo "$run run, $passed passed, $failed failed"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
