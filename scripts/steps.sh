#!/usr/bin/env bash
# Runs make targets at the same time, each with its output in its own log, and
# prints one line per step: PASS or FAIL, its seconds and its last line (the
# step's own summary). A failed step's last 60 lines follow its line.
#
#   scripts/steps.sh <log directory> "<name>|<target>[|<VAR=value>]..." ...
#
# A step is `make <target> <VAR=value>...`; a value may hold spaces. The logs
# are <log directory>/<name>.log (and <name>.secs, the step's seconds),
# replaced on every run. Exit 0 when every
# step passed, 1 when one failed, 2 for a refused command line.
#
# State: the steps share nothing here but the log directory, one file each.
# Two runs with the same log directory overwrite each other's logs; make check
# is one run per tree (see the Makefile).
set -euo pipefail

(($# >= 1)) || {
	echo "steps: usage: scripts/steps.sh <log directory> \"<name>|<target>[|<VAR=value>]...\" ..." >&2
	exit 2
}
out=$1
shift
mkdir -p "$out"

# Each step is its own process group, so an interrupt can stop all of it (a
# background job of a script otherwise ignores INT).
set -m
names=() pids=()
# shellcheck disable=SC2329 # called by the trap below
stop() {
	trap '' INT TERM HUP
	for pid in ${pids[@]+"${pids[@]}"}; do kill -TERM -- "-$pid" 2>/dev/null || true; done
	wait
	# A step's own cleanup (the CATS server, say) may outlive its make.
	for pid in ${pids[@]+"${pids[@]}"}; do
		while kill -0 -- "-$pid" 2>/dev/null; do sleep 0.2; done
	done
	echo "steps: interrupted; the steps were stopped" >&2
	exit 130
}
trap stop INT TERM HUP
for spec in "$@"; do
	IFS='|' read -r -a part <<<"$spec"
	((${#part[@]} >= 2)) || {
		echo "steps: '$spec' is not <name>|<target>[|<VAR=value>]..." >&2
		exit 2
	}
	rm -f "$out/${part[0]}.secs"
	(
		rc=0
		"${MAKE:-make}" --no-print-directory "${part[@]:1}" >"$out/${part[0]}.log" 2>&1 || rc=$?
		echo "$SECONDS" >"$out/${part[0]}.secs"
		exit "$rc"
	) </dev/null &
	names+=("${part[0]}") pids+=($!)
done

status=0
for i in "${!names[@]}"; do
	name=${names[$i]} log=$out/${names[$i]}.log rc=0
	wait "${pids[$i]}" || rc=$?
	took=$(cat "$out/$name.secs" 2>/dev/null || echo "?")
	last=$(grep -v '^[[:space:]]*$' "$log" | tail -n 1 | cut -c1-200 || true)
	if ((rc == 0)); then
		echo "PASS $name (${took} s) $last"
	else
		echo "FAIL $name (rc=$rc, ${took} s); log: $log"
		tail -n 60 "$log" | sed 's/^/    /'
		status=1
	fi
done
exit "$status"
