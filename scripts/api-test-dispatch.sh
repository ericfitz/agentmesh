#!/usr/bin/env bash
# make api-test's engine selector: maps AGENTMESH_API_ENGINE to one of the two
# fixed targets, api-test-postgres or api-test-oracle.
#
#   API_ENGINE_SET=1 API_ENGINE_GIVEN=<value> MAKE=<make> scripts/api-test-dispatch.sh
#
# The Makefile passes the selector unexpanded, as data, in API_ENGINE_GIVEN, and
# whether it was given at all in API_ENGINE_SET (non-empty: given, even when
# empty). Absent means postgres; anything given that is not exactly postgres or
# oracle (empty included) is refused naming the value as given, before any
# target runs. The value is only ever compared and printed through a "%s", never
# run or expanded. MAKE names the make to re-enter (the Makefile's $(MAKE)); an
# unset or empty MAKE fails naming it.
#
# State: it only starts the chosen target, so a second run, an overlapping run
# or a run after a failed one behaves as that target does (see the Makefile).
set -euo pipefail

die() {
	echo "api-test: $*" >&2
	exit 1
}

(($# == 0)) || die "dispatch takes no argument (got $#)"
[[ -n ${MAKE:-} ]] || die "MAKE is not set (run through make api-test)"

if [[ -n ${API_ENGINE_SET:-} ]]; then
	engine=${API_ENGINE_GIVEN-}
else
	engine=postgres
fi
case "$engine" in
postgres) exec "$MAKE" --no-print-directory api-test-postgres ;;
oracle) exec "$MAKE" --no-print-directory api-test-oracle ;;
*)
	printf "api-test: AGENTMESH_API_ENGINE is '%s', want postgres or oracle\n" "$engine" >&2
	exit 1
	;;
esac
