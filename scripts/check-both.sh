#!/usr/bin/env bash
# make check: both halves of the done gate at once, one log per half.
#
#   MAKE=<make> scripts/check-both.sh
#
# 1. make generate-check, alone and first: it regenerates internal/api/api.gen.go
#    and puts it back, so nothing may compile while it runs.
# 2. make check-postgres (lint, unit, vuln, then the selected targets on
#    Postgres) and make check-oracle (the selected store suites on Oracle) at the
#    same time, each in its own process group. Each half's full output goes to
#    its own log under .local/test-out/check/; each log starts with the head
#    commit, merge base, tree state and selection of the run.
# 3. When both passed, make check-parity (no database): the two engines' applied
#    catalogs, written by the halves, are equal and were taken on this tree.
# 4. The logs are scanned for a test sentinel password before anything is
#    printed from them; a hit fails the run and no log line is shown.
#
# The halves share no output file: each engine writes under .local/test-out/<engine>/
# (its goroutine dumps and catalog snapshot included), and .local/test-db.json is
# merged per engine under its lock. The caller holds the dev-stack and test-adb
# locks (docs/team/working-agreement.md).
#
# Exit 0 when both halves and the parity step pass; 1 otherwise, or when a
# precondition fails. MAKE names the make to re-enter (the Makefile's $(MAKE));
# unset or empty fails naming it. CHANGED and the CHECK_* facts reach every step
# through the environment (the Makefile exports them), so they agree on what
# changed and which tree this is, and the base is fetched once.
#
# State: logs of an earlier run are overwritten. A second run in the same tree
# at the same time is not supported (see the Makefile header). HUP, INT and TERM
# send TERM to both halves' whole process groups and wait, without limit, for
# them to exit. There is no KILL, and no timeout that leads to one: dev-db.sh
# keeps a machine-wide lock in the keys directory that only a human may clear,
# so it must always run its exit trap. A killed run leaves its database schemas
# and users until the next stale sweep (the harness tears a run down only when
# its test process ends normally); a half that failed leaves its log.
#
# Stop a run with TERM or INT sent to this script (Ctrl-C does). SIGKILL of the
# script cannot reach the halves: they run in their own process groups, so they
# keep running. Their group ids are printed at start and kept in
# .local/test-out/check/groups; stop them by hand with
# `kill -TERM -- -<postgres group> -<oracle group>` and let them finish.
set -euo pipefail

die() {
	echo "check: $*" >&2
	exit 1
}

(($# == 0)) || die "takes no argument (got $#)"
[[ -n ${MAKE:-} ]] || die "MAKE is not set (run through make check)"
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
cd "$root"

out=$root/.local/test-out
logs=$out/check
for d in "$root/.local" "$out" "$logs"; do
	[[ ! -L $d ]] || die "$d is a symlink"
	[[ -d $d ]] || mkdir -m 700 "$d" || die "could not create $d"
done

# Job control gives each background half its own process group (its pid is the
# group id), so a signal reaches the test processes under make too.
set -m
pg_pid="" ora_pid=""
# shellcheck disable=SC2329 # run by the traps
stop() {
	trap '' HUP INT TERM
	local sig=$1 p alive
	for p in "$pg_pid" "$ora_pid"; do
		[[ -z $p ]] || kill -TERM -- "-$p" 2>/dev/null || true
	done
	# Wait for every process of both groups to exit; a second signal is ignored.
	while :; do
		alive=0
		for p in "$pg_pid" "$ora_pid"; do
			[[ -z $p ]] || ! kill -0 -- "-$p" 2>/dev/null || alive=1
		done
		((alive)) || break
		sleep 1
	done
	echo "check: stopped by signal $sig; the halves' database runs are left for the next stale sweep" >&2
	exit $((128 + sig))
}
trap 'stop 1' HUP
trap 'stop 2' INT
trap 'stop 15' TERM

# The halves are started by name, not by the caller's goals, and see the
# caller's command-line variables through MAKEFLAGS. generate-check runs once,
# here.
"$MAKE" --no-print-directory generate-check || die "generate-check failed; the halves were not started"

pg_log=$logs/check-postgres.log
ora_log=$logs/check-oracle.log
par_log=$logs/check-parity.log
rm -f "$par_log"
"$MAKE" --no-print-directory check-postgres GENERATE_CHECK_STEP= >"$pg_log" 2>&1 </dev/null &
pg_pid=$!
"$MAKE" --no-print-directory check-oracle >"$ora_log" 2>&1 </dev/null &
ora_pid=$!
printf 'postgres %s\noracle %s\n' "$pg_pid" "$ora_pid" >"$logs/groups"
echo "check: check-postgres (process group $pg_pid) and check-oracle (process group $ora_pid) are running; logs: $logs"
echo "check: stop them with TERM or INT to this script (pid $$), or by hand: kill -TERM -- -$pg_pid -$ora_pid"

pg_rc=0 ora_rc=0 par_rc=skipped
wait "$pg_pid" || pg_rc=$?
wait "$ora_pid" || ora_rc=$?
if ((pg_rc == 0 && ora_rc == 0)); then
	par_rc=0
	"$MAKE" --no-print-directory check-parity >"$par_log" 2>&1 </dev/null || par_rc=$?
fi
trap - HUP INT TERM

# Nothing from a log is printed before the scan: a log may hold a test password.
if ! scripts/sentinel-scan.sh check "$logs"; then
	die "a log holds a test sentinel password (files above); nothing from the logs is shown"
fi

fail=0
report() {
	local name=$1 rc=$2 log=$3
	if [[ $rc == skipped ]]; then
		fail=1
		echo "check: $name not run: a half failed" >&2
	elif ((rc == 0)); then
		echo "check: $name passed (log $log)"
		sed -n '1p' "$log" | grep -E '^check-[a-z]+: head=' || true
	else
		fail=1
		echo "check: $name FAILED with exit $rc (log $log); last 40 lines:" >&2
		tail -n 40 "$log" >&2
	fi
}
report check-postgres "$pg_rc" "$pg_log"
report check-oracle "$ora_rc" "$ora_log"
report check-parity "$par_rc" "$par_log"
exit "$fail"
