#!/usr/bin/env bash
# Milestone 11: the client import rule (ADR 0030 Proposal 5, issue #84).
#   usage: m11-exit-checks.sh --deps-only   (the only mode; Docker-free)
# Three clauses, each a list of binaries and a set of forbidden packages in the
# output of `go list -deps`:
#   full     the client proper: ./cmd/agentmesh-mcponly and ./cmd/agentmesh-deploy.
#            They link no
#            internal/store/... (the contract package included: the name rules
#            moved to internal/names, so no client needs it; Eric 2026-12-03,
#            no exception), no internal/server/..., no internal/core/... and no
#            pgx. The one exception is internal/core/notify, the ADR's leaf.
#   interim  the binary at the module root (`.`, the agentmesh client). It still
#            links local mode (SQLite, the core, the server handlers), so the
#            full clause cannot hold yet (ruling 3 of the plan). The clause
#            forbids exactly what the split removed from its set: the server
#            command, its config and telemetry, the Postgres engine and its
#            doorbell, write inspection, the Slack bridge and its port, pgx's
#            stdlib and pool packages, puddle, slack-go and OpenTelemetry.
#   sdk      ./cmd/agentmesh-deploy links no Docker SDK (docker, moby,
#            containerd or testcontainers packages): the tool drives the
#            docker CLI only (ADR 0030 Proposal 6, no Docker SDK dependency).
# Plan 2 added ./cmd/agentmesh-deploy to FULL and the sdk clause; plan 3 moves
# `.` from INTERIM to FULL and deletes the interim clause.
# Prints deps_ok=1 and exits 0, or one
#   deps_violation=<binary import path> links <package> [rule full|interim|sdk]
# line per hit and exits 1. Any other argument list is a usage error (exit 2);
# a go list failure exits 2 naming the pattern.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MOD=github.com/ericfitz/agentmesh

FULL=(./cmd/agentmesh-mcponly ./cmd/agentmesh-deploy) # plan 3 moves . here
INTERIM=(.)                                           # plan 3 deletes this clause
SDK=(./cmd/agentmesh-deploy)

full_re="^$MOD/internal/(store|server|core)(/|\$)|^github.com/jackc/pgx(/|\$)"
full_skip="$MOD/internal/core/notify"
interim_re="^$MOD/internal/(server/(cmd|config|telemetry)|store/postgres|core/notify/pgnotify|core/inspect|slackbridge)\$|^$MOD/internal/slackapi(/|\$)|^github.com/jackc/pgx/v5\$|^github.com/jackc/pgx/v5/(stdlib|pgxpool)\$|^github.com/jackc/puddle/|^github.com/slack-go/slack(/|\$)|^go\.opentelemetry\.io/"

sdk_re="^github.com/(docker|moby|containerd|testcontainers)/"

usage() { echo "usage: $0 --deps-only" >&2; }

if [ "$#" -ne 1 ] || [ "$1" != "--deps-only" ]; then
	usage
	exit 2
fi

cd "$ROOT"
violations=0

# check_clause RULE SKIP REGEX PATTERN...
check_clause() {
	local rule="$1" skip="$2" re="$3" pattern pkg path deps
	shift 3
	for pattern in "$@"; do
		path="$(go list -f '{{.ImportPath}}' "$pattern")" || {
			echo "m11-exit-checks: go list $pattern failed" >&2
			exit 2
		}
		deps="$(go list -deps "$pattern")" || {
			echo "m11-exit-checks: go list -deps $pattern failed" >&2
			exit 2
		}
		while IFS= read -r pkg; do
			[ -n "$pkg" ] || continue
			[ -n "$skip" ] && [ "$pkg" = "$skip" ] && continue
			if printf '%s\n' "$pkg" | grep -E -q -- "$re"; then
				echo "deps_violation=$path links $pkg [rule $rule]"
				violations=$((violations + 1))
			fi
		done <<<"$deps"
	done
}

check_clause full "$full_skip" "$full_re" "${FULL[@]}"
check_clause interim "" "$interim_re" "${INTERIM[@]}"
check_clause sdk "" "$sdk_re" "${SDK[@]}"

if [ "$violations" -ne 0 ]; then
	exit 1
fi
echo "deps_ok=1"
