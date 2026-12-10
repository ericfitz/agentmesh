#!/usr/bin/env bash
# Drops test runs on each engine AGENTMESH_TEST_ENGINES selects (default
# postgres,oracle) with tools/dbreset, loading only that engine's key through
# scripts/with-keys.sh. It never passes --as-admin.
#
#   scripts/db-reset.sh [--no-preflight]
#
# DB_RESET_RUN, when set and non-empty, or whenever DB_RESET_RUN_GIVEN=1 (make
# db-reset with RUN given at all, even empty), must be one run id (--run);
# otherwise every stale run is dropped (--stale). The run id reaches this script only as data
# (make db-reset RUN=<id> exports it) and is checked against the run-id form
# before the preflight and before any key is loaded; a refused value exits 2
# and is never printed. --no-preflight skips scripts/test-preflight.sh (make
# store-test has run it already).
#
# Self-test only: DB_RESET_PREFLIGHT replaces the preflight command, honored
# only when AGENTMESH_KEYS_SELFTEST=1 and AGENTMESH_KEYS_DIR holds the
# self-test marker .agentmesh-selftest-keys.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)

refuse() {
	echo "db-reset: $*" >&2
	exit 2
}

preflight=yes
for arg in "$@"; do
	case $arg in
	--no-preflight) preflight=no ;;
	*) refuse "unknown argument (accepted: --no-preflight)" ;;
	esac
done

mode=(--stale)
if [[ ${DB_RESET_RUN_GIVEN:-} == 1 || -n ${DB_RESET_RUN:-} ]]; then
	[[ ${DB_RESET_RUN:-} =~ ^r[0-9a-z]{11}$ ]] ||
		refuse "RUN is not a run id (r followed by 11 lower-case letters or digits); nothing was run"
	mode=(--run "$DB_RESET_RUN")
fi

engines=()
# Unset means both engines; set and empty selects none and is refused, as
# make store-test refuses it.
spec=${AGENTMESH_TEST_ENGINES-postgres,oracle}
[[ -n $spec ]] || refuse "AGENTMESH_TEST_ENGINES is empty: it selects no engine"
[[ $spec =~ ^[a-z]+(,[a-z]+)*$ ]] ||
	refuse "AGENTMESH_TEST_ENGINES is not a comma-separated list of engine names"
IFS=',' read -r -a list <<<"$spec"
for e in "${list[@]}"; do
	case $e in
	postgres | oracle) engines+=("$e") ;;
	*) refuse "AGENTMESH_TEST_ENGINES names an unknown engine (want postgres or oracle)" ;;
	esac
done
((${#engines[@]} > 0)) || refuse "AGENTMESH_TEST_ENGINES selects no engine"

preflight_cmd=("$root/scripts/test-preflight.sh")
if [[ -n ${DB_RESET_PREFLIGHT:-} ]]; then
	[[ ${AGENTMESH_KEYS_SELFTEST:-} == 1 && -n ${AGENTMESH_KEYS_DIR:-} && -f ${AGENTMESH_KEYS_DIR}/.agentmesh-selftest-keys ]] ||
		refuse "DB_RESET_PREFLIGHT is for the self-test only"
	preflight_cmd=("$DB_RESET_PREFLIGHT")
fi
if [[ $preflight == yes ]]; then
	"${preflight_cmd[@]}"
fi

cd "$root"
for e in "${engines[@]}"; do
	case $e in
	postgres) key=AGENTMESH_TEST_PG_PW ;;
	oracle) key=AGENTMESH_TEST_ADB_PW ;;
	esac
	"$root/scripts/with-keys.sh" "$key" -- go run ./tools/dbreset --engine "$e" "${mode[@]}"
done
