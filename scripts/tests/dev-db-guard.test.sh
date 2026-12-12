#!/usr/bin/env bash
# Self-test of the guards of scripts/dev-db.sh and scripts/tests/dev-db.test.sh
# that run before any Docker work: the Docker endpoint rule and the self-test
# switch. A recording docker stub is first on PATH, so no real Docker is
# reached; each case checks which docker calls were made. Also checks that the
# lock directories are released in one place, the exit cleanup. Prints one line
# per case and a count.
set -euo pipefail
set +xv

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
devdb=$repo/scripts/dev-db.sh
devdb_test=$repo/scripts/tests/dev-db.test.sh
provision=$repo/scripts/provision-test-adb.sh

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
stub=$tmp/bin
mkdir "$stub"
log=$tmp/docker.log
# The stub records every call. It answers the context queries from
# STUB_CONTEXT and STUB_ENDPOINT and succeeds at anything else.
cat >"$stub/docker" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$STUB_LOG"
case "$1 ${2:-}" in
"context show") echo "${STUB_CONTEXT:-default}" ;;
"context inspect") echo "${STUB_ENDPOINT:-unix:///var/run/docker.sock}" ;;
"compose version") echo "Docker Compose version v2.40.0" ;;
"compose ls" | "volume ls")
	[[ ${STUB_FAIL_LOOKUP:-} == "$1" ]] && exit 1
	[[ -n ${STUB_EXISTS:-} ]] && echo "$STUB_EXISTS" ;;
esac
exit 0
STUB
chmod +x "$stub/docker"
export PATH="$stub:$PATH" STUB_LOG=$log
[[ $(command -v docker) == "$stub/docker" ]] || { echo "dev-db-guard.test: docker does not resolve to the stub" >&2; exit 1; }

keys=$tmp/keys
local=$tmp/local
mkdir -m 700 "$keys"
mkdir "$local" "$tmp/userhome"

run=0 passed=0 failed=0 failed_names=()
result() {
	run=$((run + 1))
	if (($2)); then
		passed=$((passed + 1))
		echo "PASS $1"
	else
		failed=$((failed + 1))
		failed_names+=("$1")
		echo "FAIL $1 :: $out"
	fi
}

out="" rc=0
# go SCRIPT [env...]: runs SCRIPT up in a clean environment plus the given
# settings, with a fresh call log.
go_run() {
	local script=$1
	shift
	: >"$log"
	set +e
	out=$(env -u DOCKER_HOST -u DOCKER_CONTEXT -u AGENTMESH_KEYS_SELFTEST -u AGENTMESH_KEYS_DIR -u AGENTMESH_LOCAL_DIR \
		-u AGENTMESH_DEV_PROJECT -u AGENTMESH_DEV_PG_PORT -u AGENTMESH_DEV_LOCK_WAIT HOME="$tmp/userhome" "$@" bash "$script" up 2>&1)
	rc=$?
	set -e
}
calls() { grep -c . "$log" || true; }
# only_context: every recorded call is a context query (no other call, and so
# nothing that changes state or carries a credential).
only_context() { [[ -z $(grep -v -E '^context (show|inspect)( |$)' "$log" || true) ]]; }

# 1. A remote DOCKER_HOST: refused with no docker call, no key written.
go_run "$devdb" DOCKER_HOST=tcp://192.0.2.1:2376
ok=0
((rc != 0)) && [[ $out == *"from DOCKER_HOST (scheme tcp) is not a local unix socket"* && $(calls) -eq 0 && ! -e $tmp/userhome/.keys ]] && ok=1
result "dev-db.sh: a remote DOCKER_HOST is refused before any docker call" $ok

# 1b. A refused endpoint is never printed: only its source and a plain
# scheme. Each endpoint carries distinctive tokens (Q1..Q9 and the host
# hostq9) that must not appear; the last case has an unsafe scheme.
nl=$'\n'
eps=("tcp://userq1:paQ2?ssQ3@hostq9:2376" "tcp://userq1:paQ4#ssQ5@hostq9:2376"
	"tcp://hostq9:2376/?t=Q6a@Q7b" "ssh://userq1:paQ8/ssQ9@hostq9"
	"tcp://hostq9:2376${nl}Q1injected" "tcp://hostq9:2376" "Q2bad://hostq9")
schemes=(tcp tcp tcp ssh tcp tcp unknown)
for i in "${!eps[@]}"; do
	go_run "$devdb" DOCKER_HOST="${eps[$i]}"
	ok=0
	if ((rc != 0)) && [[ $out == *"the Docker endpoint from DOCKER_HOST (scheme ${schemes[$i]}) is not a local unix socket"* ]] &&
		[[ $out != *hostq9* && $out != *userq1* && $out != *Q[1-9]* ]]; then
		ok=1
	fi
	result "docker-endpoint.sh: refused endpoint $((i + 1)) printed as its source and scheme ${schemes[$i]} only" $ok
done

# 1c. An unsafe context name is not printed.
go_run "$devdb" STUB_CONTEXT='ctxQ3/../x y' STUB_ENDPOINT=tcp://hostq9:2376
ok=0
((rc != 0)) && [[ $out == *"from the active context (unnamed) (scheme tcp)"* && $out != *Q3* && $out != *hostq9* ]] && ok=1
result "docker-endpoint.sh: an unsafe context name is not printed" $ok

# 2. A remote active context: only the context queries are made.
go_run "$devdb" STUB_CONTEXT=remote STUB_ENDPOINT=tcp://192.0.2.2:2376
ok=0
((rc != 0)) && [[ $out == *"from the active context remote (scheme tcp) is not a local unix socket"* && $out != *192.0.2.2* ]] && only_context && ok=1
result "dev-db.sh: a remote context is refused after only the context queries" $ok

# 3. The self-test itself, with a remote context: it stops before any other
# docker call, and its exit trap makes none.
: >"$log"
set +e
out=$(env -u DOCKER_HOST HOME="$tmp/userhome" STUB_CONTEXT=remote STUB_ENDPOINT=tcp://192.0.2.3:2376 bash "$devdb_test" 2>&1)
rc=$?
set -e
ok=0
((rc != 0)) && [[ $out == *"from the active context remote (scheme tcp) is not a local unix socket"* && $out != *192.0.2.3* ]] && only_context && ok=1
result "dev-db.test.sh: a remote context stops it after only the context queries, on exit too" $ok

# 3b. A compose project or volume of the self-test's name already exists: it
# refuses, and its exit trap makes no teardown call.
: >"$log"
set +e
out=$(env -u DOCKER_HOST -u DOCKER_CONTEXT HOME="$tmp/userhome" STUB_EXISTS=x bash "$devdb_test" 2>&1)
rc=$?
set -e
ok=0
((rc != 0)) && [[ $out == *"already exists"* ]] && ! grep -q -e ' down' -e ' up' -e 'volume rm' -e '^run ' "$log" && ok=1
result "dev-db.test.sh: a pre-existing project is refused with no teardown call" $ok

# 3c. A failing lookup (compose project, then volume) stops the self-test
# with a message naming it, before teardown is armed: no teardown call.
for l in compose volume; do
	: >"$log"
	set +e
	out=$(env -u DOCKER_HOST -u DOCKER_CONTEXT HOME="$tmp/userhome" STUB_FAIL_LOOKUP=$l bash "$devdb_test" 2>&1)
	rc=$?
	set -e
	ok=0
	((rc != 0)) && [[ $out == *"$l lookup"*failed* ]] && ! grep -q -e ' down' -e ' up' -e 'volume rm' -e '^run ' "$log" && ok=1
	result "dev-db.test.sh: a failing $l lookup stops it with no teardown call" $ok
done

# 4. The self-test switch.
sw=(AGENTMESH_KEYS_SELFTEST=1)
full=(AGENTMESH_KEYS_DIR="$keys" AGENTMESH_LOCAL_DIR="$local" AGENTMESH_DEV_PROJECT=agentmesh-devtest-guard AGENTMESH_DEV_PG_PORT=56999)
refused() { # NAME TEXT: refused naming TEXT, with no docker call
	local ok=0
	((rc != 0)) && [[ $out == *"$2"* && $(calls) -eq 0 ]] && ok=1
	result "$1" $ok
}
go_run "$devdb" "${sw[@]}" AGENTMESH_KEYS_DIR="$keys" AGENTMESH_LOCAL_DIR="$local" AGENTMESH_DEV_PG_PORT=56999
refused "switch on, fixture keys without a project: refused" AGENTMESH_DEV_PROJECT
go_run "$devdb" "${sw[@]}" AGENTMESH_DEV_PROJECT=agentmesh-devtest-guard AGENTMESH_LOCAL_DIR="$local" AGENTMESH_DEV_PG_PORT=56999
refused "switch on, a project without fixture keys: refused" AGENTMESH_KEYS_DIR
for v in AGENTMESH_KEYS_DIR="$keys" AGENTMESH_LOCAL_DIR="$local" AGENTMESH_DEV_PROJECT=agentmesh-devtest-guard AGENTMESH_DEV_PG_PORT=56999 AGENTMESH_DEV_LOCK_WAIT=1; do
	go_run "$devdb" "$v"
	refused "switch off, ${v%%=*} set: refused naming it" "${v%%=*} is set but AGENTMESH_KEYS_SELFTEST is not 1"
done
go_run "$devdb" AGENTMESH_KEYS_SELFTEST=yes
refused "AGENTMESH_KEYS_SELFTEST other than 1: refused" "AGENTMESH_KEYS_SELFTEST is set to something other than 1"
go_run "$devdb" "${sw[@]}" "${full[@]}" AGENTMESH_DEV_PROJECT=agentmesh-dev
refused "switch on, the shared project agentmesh-dev: refused" "is not of the form agentmesh-devtest-"
go_run "$devdb" "${sw[@]}" "${full[@]}" AGENTMESH_DEV_PROJECT='agentmesh-devtest-X;y'
refused "switch on, a bad project name: refused" "is not of the form agentmesh-devtest-"
for p in 80 abc 70000; do
	go_run "$devdb" "${sw[@]}" "${full[@]}" AGENTMESH_DEV_PG_PORT=$p
	refused "switch on, port $p: refused" "port $p is not a number from 1024 to 65535"
done
for w in abc 12345 0; do
	go_run "$devdb" "${sw[@]}" "${full[@]}" AGENTMESH_DEV_LOCK_WAIT=$w
	refused "switch on, lock wait $w: refused" "AGENTMESH_DEV_LOCK_WAIT $w is not a positive integer"
done

# 5. Locks are released in one place: each lock directory is removed only in
# the exit cleanup, under this run's ownership flag, so a run interrupted
# after handing the lock to the next writer cannot remove the successor's.
lock_ok() { # FILE VAR FLAG: the only rmdir of $VAR is the flag-guarded one
	local lines
	lines=$(grep -n "rmdir \"\\\$$2\"" "$1" || true)
	[[ $(grep -c . <<<"$lines") -eq 1 && $lines == *"if (($3)); then rmdir \"\$$2\""* ]]
}
ok=0
lock_ok "$devdb" lock_dir own_lock && lock_ok "$devdb" json_lock own_json_lock &&
	lock_ok "$provision" copy_lock own_copy_lock && lock_ok "$provision" lock own_lock && ok=1
out="(see the rmdir lines of the scripts)"
result "every lock directory is removed only by the exit cleanup, under its ownership flag" $ok

echo "$run run, $passed passed, $failed failed"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
