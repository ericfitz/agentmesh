#!/usr/bin/env bash
# Sourced by scripts/dev-db.sh, scripts/dev-up.sh, scripts/dev-down.sh,
# scripts/dev-up-smoke.sh, scripts/cats-gate.sh and make image; running it does nothing.
#
# resolve_pg_target REPO: derives the Postgres compose project, default
# loopback port, lock names and canonical checkout path for REPO.
#   - Main checkout (.git is a directory): project=agentmesh-dev, port=55433.
#   - Linked worktree (.git is a file): project=agentmesh-wt-<8-hex>, default
#     port in 55434..56433 derived from the canonical worktree path.
# Sets pg_worktree, pg_is_main, pg_project, pg_base_port, pg_db_lock,
# pg_up_lock and pg_image_tag (the tag of agentmesh-server this checkout
# builds: dev, or the project name in a worktree). Prints a reason and returns 1 when REPO has no .git entry.
#
# pg_port_free PORT: returns 0 when a connection to 127.0.0.1:PORT is refused,
# nonzero otherwise (no answer within 2 s included). It connects instead of
# binding, because a connection closed a moment ago makes a bind fail too.
#
# pg_running_port PROJECT COMPOSE_FILE: prints the published loopback port of
# PROJECT's running postgres service, or empty if not running.

# shellcheck disable=SC2034 # variables are read by sourcing scripts
resolve_pg_target() {
	local repo=$1 hash
	pg_worktree=$(cd -- "$repo" && pwd -P) || {
		echo "pg-target: cannot resolve canonical path of $repo" >&2
		return 1
	}
	if [[ -d $pg_worktree/.git ]]; then
		pg_is_main=1
		pg_project=agentmesh-dev
		pg_base_port=55433
		pg_db_lock=.agentmesh-dev-db.lock
		pg_up_lock=.agentmesh-dev-up.lock
		pg_image_tag=dev
		return 0
	fi
	if [[ -f $pg_worktree/.git ]]; then
		pg_is_main=0
		hash=$(printf '%s' "$pg_worktree" | shasum -a 256 | awk '{print substr($1, 1, 8)}')
		if [[ ! $hash =~ ^[0-9a-f]{8}$ ]]; then
			echo "pg-target: could not hash worktree path $pg_worktree" >&2
			return 1
		fi
		pg_project="agentmesh-wt-$hash"
		pg_base_port=$((55434 + (16#${hash:0:4} % 1000)))
		pg_db_lock=".agentmesh-dev-db-${pg_project}.lock"
		pg_up_lock=".agentmesh-dev-up-${pg_project}.lock"
		pg_image_tag=$pg_project
		return 0
	fi
	echo "pg-target: $pg_worktree has no .git directory or worktree file" >&2
	return 1
}

pg_port_free() {
	perl -MIO::Socket::INET -MErrno=ECONNREFUSED -e '
		alarm 2;
		exit 1 if IO::Socket::INET->new(PeerAddr => "127.0.0.1", PeerPort => $ARGV[0], Proto => "tcp");
		exit($! == ECONNREFUSED ? 0 : 1);
	' "$1" 2>/dev/null
}

pg_running_port() {
	local published p
	published=$(docker compose -p "$1" -f "$2" port postgres 5432 2>/dev/null || true)
	if [[ $published =~ ^127\.0\.0\.1:([1-9][0-9]{0,4})$ ]]; then
		p=${BASH_REMATCH[1]}
		if ((p >= 1 && p <= 65535)); then
			printf '%s' "$p"
		fi
	fi
}
