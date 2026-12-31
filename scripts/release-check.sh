#!/usr/bin/env bash
# The release run: every suite once, in order, on both engines (make
# release-check). Each step's full output goes to its own log in a fresh
# directory of this run under .local/test-out/release-check/; only a summary
# is printed. The run stops at the first failing step and prints its name,
# its exit status, its duration and its log path, never the log's text.
#
#   scripts/release-check.sh
#
# Steps: lint, generate-check, unit, vuln, store-test (both
# engines), api-test on Postgres, the store and API suites on Postgres again
# under the race detector (not on the ADB: go-ora has a known race), the CATS
# gate, api-test on the ADB, the unit tests in a
# Linux container, the image, and the compose smoke test (make dev-up-test,
# which leaves the local stack up; make dev-down stops it).
#
# Each step runs with the listed variables cleared (MAKEFLAGS, STORE_PKGS, every
# AGENTMESH_* variable, HTTP_PROXY, HTTPS_PROXY, ALL_PROXY, NO_PROXY,
# SSL_CERT_FILE, SSL_CERT_DIR and everything else not allow-listed) and the
# allow-listed ones kept: PATH, HOME, USER, LOGNAME, TMPDIR, LANG, LC_ALL,
# TERM, SHELL, DOCKER_HOST, DOCKER_CONTEXT, DOCKER_CONFIG, XDG_CONFIG_HOME and
# the Go settings GOPATH, GOROOT, GOCACHE, GOMODCACHE, GOTOOLCHAIN, GOPROXY,
# GOSUMDB, GONOSUMDB, GONOPROXY, GOPRIVATE, GOENV and GOTMPDIR (as
# docs/deployment.md lists them). GOFLAGS=-count=1 comes through the cleared
# environment; only the engine selectors are make command-line assignments. So
# nothing the caller exported or passed to make (MAKEFLAGS, GOFLAGS, STORE_PKGS,
# an engine) changes the step list, the engine assignments or the test flags.
# The two race steps alone set GOFLAGS on the make command line, to -race
# (tools/shardtest never uses the test cache).
# The kept settings are not neutralized (PATH, GOENV and GOPROXY, say, change
# what a step does). The ADB steps load their key and run the preflight
# through their make targets; nothing here touches a key.
#
# State: one lock per user, ~/.keys/.agentmesh-release.lock (a directory),
# covers the shared resources (the test databases, the compose project, the
# image tag, the Docker daemon) whatever the checkout or output directory. It
# is held for the whole run and never taken over: a second run, in any
# checkout, is refused naming it; one left by a killed run is removed by hand
# once no run is active. Logs go to a fresh mktemp directory (mode 700) of
# the run, under .local/test-out/release-check/, which must be a chain of real
# directories you own that group and others cannot write, never symlinks; nothing outside the run directory is
# written. Old run directories are left in place (remove them by hand).
# There are no overrides: the script runs the `make` found on PATH, the lock
# above and the output parent above.
# Clearing the proxy variables does not force traffic through a proxy: a site
# that requires all traffic through one enforces that in its network
# configuration.
set -euo pipefail
set +xv

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
lock=${HOME:?HOME is not set}/.keys/.agentmesh-release.lock
# The mode probe (GNU stat first, BSD second, each result validated: GNU
# `stat -f` selects filesystem status, so its output is not a mode).
# shellcheck source=scripts/lib/filestat.sh
. "$repo/scripts/lib/filestat.sh"

die() {
	echo "release-check: $*" >&2
	exit 1
}

[[ $# -eq 0 ]] || die "takes no argument (got '$1')"

# ensure_dir PATH: PATH is a real directory owned by this user (created when
# absent) that no other user can write to (neither group nor other), never a
# symlink.
ensure_dir() {
	local d=$1
	if [[ -L $d ]]; then die "$d is a symlink; refusing to write through it"; fi
	if [[ -e $d && ! -d $d ]]; then die "$d exists and is not a directory"; fi
	if [[ ! -e $d ]]; then mkdir -m 700 "$d" || die "cannot create $d"; fi
	check_dir "$d"
}

# check_dir PATH: owned by this user, writable by no one else.
check_dir() {
	local d=$1 mode
	[[ -O $d ]] || die "$d is not owned by you"
	mode=$(file_mode "$d") || die "cannot read the mode of $d"
	if ((8#$mode & 8#022)); then die "$d is group- or other-writable (mode $mode); refusing to write there"; fi
}

ensure_dir "$repo/.local"
ensure_dir "$repo/.local/test-out"
parent=$repo/.local/test-out/release-check
ensure_dir "$parent"

lock_parent=$(dirname "$lock")
[[ -d $lock_parent && ! -L $lock_parent ]] || die "$lock_parent is not a real directory (the lock lives there)"
check_dir "$lock_parent"
mkdir -m 700 "$lock" 2>/dev/null || die "another run holds $lock (it is never taken over; remove it by hand when no run is active)"
trap 'rmdir "$lock" 2>/dev/null || true' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

out=$(mktemp -d "$parent/run.XXXXXX") || die "cannot create a run directory under $parent"
chmod 700 "$out"

# The environment a step may see.
allow=(PATH HOME USER LOGNAME TMPDIR LANG LC_ALL TERM SHELL
	DOCKER_HOST DOCKER_CONTEXT DOCKER_CONFIG XDG_CONFIG_HOME
	GOPATH GOROOT GOCACHE GOMODCACHE GOTOOLCHAIN GOPROXY GOSUMDB GONOSUMDB GONOPROXY GOPRIVATE GOENV GOTMPDIR)
base_env=()
for v in "${allow[@]}"; do
	if [[ -n ${!v+x} ]]; then base_env+=("$v=${!v}"); fi
done
base_env+=(GOFLAGS=-count=1)

# name|target|make command-line assignments (space separated)
steps=(
	"lint|lint|"
	"generate-check|generate-check|"
	"unit|unit|"
	"vuln|vuln|"
	"store-test|store-test|AGENTMESH_TEST_ENGINES=postgres,oracle"
	"api-test-postgres|api-test|AGENTMESH_API_ENGINE=postgres"
	"race-store|store-test|AGENTMESH_TEST_ENGINES=postgres GOFLAGS=-race"
	"race-api|api-test|AGENTMESH_API_ENGINE=postgres GOFLAGS=-race"
	"cats|cats|"
	"api-test-oracle|api-test|AGENTMESH_API_ENGINE=oracle"
	"unit-linux|unit-linux|"
	"image|image|"
	"dev-up-test|dev-up-test|"
)

cd "$repo"
passed=0
for step in "${steps[@]}"; do
	IFS='|' read -r name target assigns <<<"$step"
	assign=()
	if [[ -n $assigns ]]; then read -r -a assign <<<"$assigns"; fi
	log=$out/$name.log
	start=$SECONDS
	rc=0
	env -i "${base_env[@]}" make "$target" ${assign[@]+"${assign[@]}"} >"$log" 2>&1 || rc=$?
	if [[ $rc -ne 0 ]]; then
		echo "FAIL $name (rc=$rc, $((SECONDS - start)) s); log: $log"
		echo "release-check: $passed of ${#steps[@]} steps passed; stopped at $name" >&2
		exit 1
	fi
	passed=$((passed + 1))
	echo "PASS $name ($((SECONDS - start)) s)"
done
echo "release-check: $passed of ${#steps[@]} steps passed; logs in $out"
