#!/usr/bin/env bash
# check-gates.sh [--server|--host] [--list]
#   no group  all six steps
#   --server  the three steps that run server tests (postgres-unreachable-fails,
#             unit-tests-exclude-conformance, transport-env-rejects-unknown); on a host that is not
#             Linux `make check-gates` runs them in the Linux container (ADR 0030 addendum of 2026-12-04)
#   --host    the other three (no-skip-in-test-wiring, generator-reacts-to-schema, postgres-no-docker-fails)
#   --list    print the selected step names and run nothing
# Every check_* function is in exactly one group and in ALL_STEPS (exit 2 `check-gates: step <function> is in no
# group`, `is in N groups, expected exactly one` or `is not in ALL_STEPS` otherwise); an unknown argument is exit 2.
#
# Proves the negative halves of the done gate. Each check prints exactly
# "ok  <name>" or "FAIL <name>: <why>" (scripts/check-gates-selftest.sh greps
# these lines, so the format is a contract). Exit 1 when any check failed.
#
# The script never reads the ambient AGENTMESH_TEST_POSTGRES_DSN: checks 1 and
# 2 set their own value, checks 3 and 4 touch no database, check 5 runs in a
# container that inherits no host environment. Only check 5 needs Docker on the
# host (checks 3 and 4 need none, nor does check 6: the bus suite exits on an
# unknown AGENTMESH_BUS_TRANSPORT before dbtest.Run starts anything). All scratch files
# live in a temp dir removed on exit; nothing is written under the repository.
# shellcheck disable=SC2329  # the step functions run through the group dispatch at the end
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

BAD_DSN='postgres://agentmesh:agentmesh@127.0.0.1:1/agentmesh?sslmode=disable&connect_timeout=2'
failed=0

pass() { echo "ok  $1"; }
fail() {
	echo "FAIL $1: $2"
	failed=1
}

# has FILE TEXT: fixed-string search.
has() { grep -qF -- "$2" "$1"; }

# --- 1. postgres-unreachable-fails ---------------------------------------
check_unreachable() {
	local name=postgres-unreachable-fails log="$tmp/conf.log"
	if AGENTMESH_TEST_POSTGRES_DSN="$BAD_DSN" go test -v -count=1 -p 1 -timeout 120s ./internal/conformance/... >"$log" 2>&1; then
		fail "$name" "suites passed against an unreachable Postgres"
		return
	fi
	has "$log" '--- FAIL: TestScaffold/postgres' || { fail "$name" "log lacks '--- FAIL: TestScaffold/postgres'"; return; }
	has "$log" '--- PASS: TestScaffold/sqlite' || { fail "$name" "log lacks '--- PASS: TestScaffold/sqlite'"; return; }
	has "$log" 'postgres from AGENTMESH_TEST_POSTGRES_DSN is unreachable' || { fail "$name" "log lacks the unreachable text"; return; }
	if has "$log" '--- SKIP'; then
		fail "$name" "log contains '--- SKIP'"
		return
	fi
	pass "$name"
}

# --- 2. unit-tests-exclude-conformance -----------------------------------
check_unit_excludes() {
	local name=unit-tests-exclude-conformance log="$tmp/unit.log"
	if AGENTMESH_TEST_POSTGRES_DSN="$BAD_DSN" make test >"$log" 2>&1; then
		pass "$name"
	else
		# Each "--- FAIL" and panic line comes with the three lines after it,
		# where go test prints the test's own message (a t.Fatalf text).
		fail "$name" "make test failed with an unreachable Postgres (conformance leaked into the unit set?): $({ grep -E -A 3 '^\s*--- FAIL|^panic' "$log" | grep -vx -- '--' || true; grep -E '^FAIL' "$log" || true; tail -n 5 "$log"; } | tr '\n' ' ')"
	fi
}

# --- 3. no-skip-in-test-wiring -------------------------------------------
# Call sites only, on any receiver. Limits: /* */ comments are not stripped
# (the two trees use none) and a // inside a string literal truncates its line.
check_no_skip() {
	local name=no-skip-in-test-wiring hits="" f out
	while IFS= read -r f; do
		out="$(sed -E 's#//.*$##' "$f" | grep -nE '\.Skip(f|Now)?\(' || true)"
		if [ -n "$out" ]; then
			hits="$hits$(printf '%s\n' "$out" | sed "s#^#$f:#")"$'\n'
		fi
	done < <(find internal/dbtest internal/conformance -name '*.go' -type f | sort)
	if [ -n "$hits" ]; then
		fail "$name" "Skip call in test wiring: $(printf '%s' "$hits" | tr '\n' ' ')"
	else
		pass "$name"
	fi
}

# --- 4. generator-reacts-to-schema ---------------------------------------
# Plain sed to a new file, never sed -i (BSD and GNU differ).
check_generator() {
	local name=generator-reacts-to-schema
	sed 's/^        discover:$/        discover_probe:/' api/openapi.yaml >"$tmp/openapi.yaml"
	if diff -q "$tmp/openapi.yaml" api/openapi.yaml >/dev/null; then
		fail "$name" "the schema mutation changed nothing (pattern stale?)"
		return
	fi
	sed "s#^output:.*#output: $tmp/gen.go#" api/oapi-codegen.yaml >"$tmp/cfg.yaml"
	sed "s#^output:.*#output: $tmp/same.go#" api/oapi-codegen.yaml >"$tmp/cfg-same.yaml"
	go tool oapi-codegen -config "$tmp/cfg.yaml" "$tmp/openapi.yaml" >"$tmp/gen.out" 2>&1 || { fail "$name" "oapi-codegen failed on the mutated schema: $(tail -n 3 "$tmp/gen.out" | tr '\n' ' ')"; return; }
	if diff -q "$tmp/gen.go" internal/gen/gen.go >/dev/null; then
		fail "$name" "a changed schema produced identical generated code"
		return
	fi
	go tool oapi-codegen -config "$tmp/cfg-same.yaml" api/openapi.yaml >"$tmp/same.out" 2>&1 || { fail "$name" "oapi-codegen failed on the real schema: $(tail -n 3 "$tmp/same.out" | tr '\n' ' ')"; return; }
	if ! diff -q "$tmp/same.go" internal/gen/gen.go >/dev/null; then
		fail "$name" "regenerating the unmodified schema differs from internal/gen/gen.go (hand-edited or stale)"
		return
	fi
	sed "s#^output:.*#output: $tmp/same-spec.go#" api/oapi-codegen-spec.yaml >"$tmp/cfg-spec.yaml"
	go tool oapi-codegen -config "$tmp/cfg-spec.yaml" api/openapi.yaml >"$tmp/spec.out" 2>&1 || { fail "$name" "oapi-codegen failed on the real schema (embedded spec): $(tail -n 3 "$tmp/spec.out" | tr '\n' ' ')"; return; }
	if ! diff -q "$tmp/same-spec.go" internal/gen/spec/spec.go >/dev/null; then
		fail "$name" "regenerating the unmodified schema differs from internal/gen/spec/spec.go (hand-edited or stale)"
		return
	fi
	pass "$name"
}

# --- 5. postgres-no-docker-fails -----------------------------------------
# Needs Docker on the host. Suite binaries are cross-compiled static and run
# in busybox with no socket, no network and no host environment, so the
# variable is unset and testcontainers finds no Docker.
check_no_docker() {
	local name=postgres-no-docker-fails pkg arch log
	arch="$(go env GOARCH)"
	for pkg in store bus; do
		log="$tmp/nodocker-$pkg.log"
		if ! CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go test -c -o "$tmp/$pkg.test" "./internal/conformance/$pkg" >"$tmp/build-$pkg.log" 2>&1; then
			fail "$name" "cross-compile of $pkg suite failed: $(tail -n 3 "$tmp/build-$pkg.log" | tr '\n' ' ')"
			return
		fi
		if docker run --rm --network none --platform "linux/$arch" -v "$tmp:/t:ro" busybox:1.37.0 "/t/$pkg.test" -test.v -test.count=1 -test.timeout 180s >"$log" 2>&1; then
			fail "$name" "$pkg suite passed with no Docker and no AGENTMESH_TEST_POSTGRES_DSN"
			return
		fi
		has "$log" 'AGENTMESH_TEST_POSTGRES_DSN is unset and testcontainers could not start cgr.dev/chainguard/postgres' || { fail "$name" "$pkg log lacks the unset-and-could-not-start text; tail: $({ grep -E '^\s*--- FAIL|^FAIL|^panic' "$log" || true; tail -n 5 "$log"; } | tr '\n' ' ')"; return; }
		has "$log" '--- FAIL: TestScaffold/postgres' || { fail "$name" "$pkg log lacks '--- FAIL: TestScaffold/postgres'"; return; }
		has "$log" '--- PASS: TestScaffold/sqlite' || { fail "$name" "$pkg log lacks '--- PASS: TestScaffold/sqlite'"; return; }
		if has "$log" '--- SKIP'; then
			fail "$name" "$pkg log contains '--- SKIP'"
			return
		fi
	done
	pass "$name"
}

# --- 6. transport-env-rejects-unknown ------------------------------------
# Docker-free: the suite's TestMain refuses an unknown value before dbtest.Run.
check_transport_env() {
	local name=transport-env-rejects-unknown log="$tmp/transport.log"
	if AGENTMESH_BUS_TRANSPORT=bogus go test -count=1 -run '^TestScaffold$' ./internal/conformance/bus/ >"$log" 2>&1; then
		fail "$name" "the bus suite passed with AGENTMESH_BUS_TRANSPORT=bogus"
		return
	fi
	has "$log" 'AGENTMESH_BUS_TRANSPORT must be local or inproc' || { fail "$name" "log lacks 'AGENTMESH_BUS_TRANSPORT must be local or inproc'; tail: $(tail -n 3 "$log" | tr '\n' ' ')"; return; }
	pass "$name"
}

# The groups: the steps that run server tests, and the rest. An entry is function=step name; ALL_STEPS is
# the order of a run without a group.
SERVER_STEPS=(check_unreachable=postgres-unreachable-fails check_unit_excludes=unit-tests-exclude-conformance check_transport_env=transport-env-rejects-unknown)
HOST_STEPS=(check_no_skip=no-skip-in-test-wiring check_generator=generator-reacts-to-schema check_no_docker=postgres-no-docker-fails)
ALL_STEPS=(check_unreachable check_unit_excludes check_no_skip check_generator check_no_docker check_transport_env)

step_name() { # step_name FUNCTION: print the step name, or nothing
	local e
	for e in "${SERVER_STEPS[@]}" "${HOST_STEPS[@]}"; do
		[ "${e%%=*}" != "$1" ] || { printf '%s\n' "${e#*=}"; return 0; }
	done
}

usage() {
	echo "usage: check-gates.sh [--server|--host] [--list]" >&2
	exit 2
}

group=all list=0
for arg in "$@"; do
	case "$arg" in
	--server | --host)
		[ "$group" = all ] || usage
		group=${arg#--}
		;;
	--list) list=1 ;;
	*) usage ;;
	esac
done

# Every step function is in exactly one group and in ALL_STEPS; every entry of a group is a function that
# exists and is in ALL_STEPS (a group naming a step a full run would not run is refused).
in_all() { # in_all FUNCTION: return 0 when the function is in ALL_STEPS
	local a
	for a in "${ALL_STEPS[@]}"; do
		[ "$a" != "$1" ] || return 0
	done
	return 1
}
while IFS= read -r fn; do
	n=0
	for e in "${SERVER_STEPS[@]}" "${HOST_STEPS[@]}"; do
		[ "${e%%=*}" != "$fn" ] || n=$((n + 1))
	done
	if [ "$n" = 0 ]; then
		echo "check-gates: step $fn is in no group" >&2
		exit 2
	elif [ "$n" -gt 1 ]; then
		echo "check-gates: step $fn is in $n groups, expected exactly one" >&2
		exit 2
	fi
	in_all "$fn" || { echo "check-gates: step $fn is not in ALL_STEPS" >&2; exit 2; }
done < <(declare -F | awk '$3 ~ /^check_/ { print $3 }')
for e in "${SERVER_STEPS[@]}" "${HOST_STEPS[@]}"; do
	in_all "${e%%=*}" || { echo "check-gates: step ${e%%=*} is in a group but not in ALL_STEPS" >&2; exit 2; }
done

selected=()
for fn in "${ALL_STEPS[@]}"; do
	e=$(step_name "$fn")
	case "$group" in
	server) for g in "${SERVER_STEPS[@]}"; do [ "${g%%=*}" != "$fn" ] || selected+=("$fn"); done ;;
	host) for g in "${HOST_STEPS[@]}"; do [ "${g%%=*}" != "$fn" ] || selected+=("$fn"); done ;;
	*) [ -z "$e" ] || selected+=("$fn") ;;
	esac
done
[ "${#selected[@]}" -gt 0 ] || { echo "check-gates: no step selected" >&2; exit 2; }

if [ "$list" = 1 ]; then
	for fn in "${selected[@]}"; do step_name "$fn"; done
	exit 0
fi
for fn in "${selected[@]}"; do
	"$fn"
done

exit "$failed"
