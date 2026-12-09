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
stamp() { stat -f '%p %i %m' "$keys/AGENTMESH_DEV_PG_SUPER_PW" "$keys/AGENTMESH_TEST_PG_PW" 2>/dev/null || stat -c '%a %i %Y' "$keys/AGENTMESH_DEV_PG_SUPER_PW" "$keys/AGENTMESH_TEST_PG_PW"; }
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

# 13. The container's log.
ok=0
docker logs "$container" >"$out_dir/postgres.log" 2>&1 &&
	"$with_keys" --scan "$out_dir" AGENTMESH_DEV_PG_SUPER_PW AGENTMESH_TEST_PG_PW -- true >/dev/null && ok=1
result "the postgres container's log holds neither key" $ok

echo "$run run, $passed passed, $failed failed"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
