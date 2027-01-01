#!/usr/bin/env bash
# Runs make targets at the same time, each with its output in its own log, and
# prints one line per step as it ends: PASS or FAIL, its seconds and its last
# line (the step's own summary). A failed step's last 60 lines follow its line.
#
#   scripts/steps.sh <log directory> "<name>|<target>[|<VAR=value>]..." ...
#
# A step is `make <target> <VAR=value>...`; a value may hold spaces. The logs
# are <log directory>/<name>.log, replaced on every run; the directory is made
# its owner's alone (no key or sentinel scan covers it). Exit 0 when every step
# passed, 1 when one failed, 2 for a refused command line.
#
# State: the steps share nothing here but the log directory, one file each.
# Two runs with the same log directory overwrite each other's logs; make check
# is one run per tree (see the Makefile).
set -euo pipefail

(($# >= 2)) || {
	echo "steps: usage: scripts/steps.sh <log directory> \"<name>|<target>[|<VAR=value>]...\" ..." >&2
	exit 2
}
out=$1
shift
mkdir -p "$out"
chmod 700 "$out"

# Each step is its own process group, so an interrupt can stop all of it (a
# background job of a script otherwise ignores INT).
set -m
pids=()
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
	(
		name=${part[0]} log=$out/${part[0]}.log rc=0
		"${MAKE:-make}" --no-print-directory "${part[@]:1}" >"$log" 2>&1 || rc=$?
		# One printf per step, so two steps that end together do not mix.
		if ((rc == 0)); then
			last=$(grep -v '^[[:space:]]*$' "$log" | tail -n 1 | cut -c1-200 || true)
			printf '%s\n' "PASS $name ($SECONDS s) $last"
		else
			printf '%s\n' "FAIL $name (rc=$rc, $SECONDS s); log: $log
$(tail -n 60 "$log" | sed 's/^/    /')"
		fi
		exit "$rc"
	) </dev/null &
	pids+=($!)
done

status=0
for pid in "${pids[@]}"; do wait "$pid" || status=1; done
exit "$status"
