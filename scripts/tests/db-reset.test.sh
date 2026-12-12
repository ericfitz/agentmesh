#!/usr/bin/env bash
# Self-test for scripts/db-reset.sh with inert recorders: a fake `go` first on
# the PATH and a fake preflight; nothing reaches a database. Prints one line
# per case and a count.
set -euo pipefail
# A run of this test under make RUN=<id> (make check, make scripts-test)
# inherits make's exported DB_RESET_* variables: no case may see them.
unset DB_RESET_RUN DB_RESET_RUN_GIVEN

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)
script=$here/../db-reset.sh
[[ -f $script ]] || { echo "db-reset.test: $script not found" >&2; exit 1; }
# shellcheck source=scripts/tests/selftest-keys.sh
. "$here/selftest-keys.sh"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
keys=$tmp/keys
mkdir -m 700 "$keys"
selftest_mark_keys "$tmp" "$keys"
for k in AGENTMESH_TEST_PG_PW AGENTMESH_TEST_ADB_PW; do
	(umask 077 && printf "export %s='selftest-value'\n" "$k" >"$keys/$k")
done
bin=$tmp/bin
mkdir "$bin"
log=$tmp/log
# The recorder writes each argument on its own line, then an end marker.
cat >"$bin/go" <<REC
#!/usr/bin/env bash
{ printf 'go argc=%d\n' "\$#"; for a in "\$@"; do printf 'arg=%s\n' "\$a"; done; } >>"$log"
REC
cat >"$bin/preflight" <<REC
#!/usr/bin/env bash
echo preflight >>"$log"
REC
chmod +x "$bin/go" "$bin/preflight"

pass=0
fail=0
ok() { echo "ok: $1"; pass=$((pass + 1)); }
bad() { echo "FAIL: $1" >&2; fail=$((fail + 1)); }

run() { # run <RUN value> [args...]: status in $st, output in $tmp/out
	local v=$1
	shift
	: >"$log"
	set +e
	env -u MAKEFLAGS -u MFLAGS -u MAKELEVEL -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN PATH="$bin:$PATH" AGENTMESH_KEYS_SELFTEST=1 AGENTMESH_KEYS_DIR="$keys" DB_RESET_PREFLIGHT="$bin/preflight" \
		AGENTMESH_TEST_ENGINES=postgres DB_RESET_RUN="$v" bash "$script" "$@" >"$tmp/out" 2>&1
	st=$?
	set -e
}

canary=$tmp/canary
nl=$'r0000000abcd\nr0000000abce'
for v in "r0000000abcd'" "\$(touch $canary)" "\`touch $canary\`" "r0000000abcd;touch $canary" \
	"r0000000abcd x" "$nl" "r0000000ABCD" "r0000000abc" "--stale"; do
	run "$v"
	label=$(printf '%q' "$v")
	if [[ $st -eq 2 && ! -s $log && ! -e $canary ]] && grep -q "RUN is not a run id" "$tmp/out" && ! grep -qF -- "$v" "$tmp/out"; then
		ok "refused $label"
	else
		bad "refused $label (status $st, ran: $(wc -l <"$log"))"
	fi
done

run r0000000abcd
want=$'preflight\ngo argc=6\narg=run\narg=./tools/dbreset\narg=--engine\narg=postgres\narg=--run\narg=r0000000abcd'
if [[ $st -eq 0 && $(cat "$log") == "$want" ]]; then ok "a valid id reaches dbreset as one argument"; else bad "valid id: status $st, log $(cat "$log")"; fi

run ""
if [[ $st -eq 0 && $(cat "$log") == *$'arg=postgres\narg=--stale' ]]; then ok "no RUN sweeps --stale"; else bad "no RUN: status $st"; fi

run "" --no-preflight
if [[ $st -eq 0 ]] && ! grep -q preflight "$log"; then ok "--no-preflight skips the preflight"; else bad "--no-preflight"; fi

: >"$log"
set +e
env -u MAKEFLAGS -u MFLAGS -u MAKELEVEL -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN -u AGENTMESH_KEYS_SELFTEST PATH="$bin:$PATH" DB_RESET_PREFLIGHT="$bin/preflight" AGENTMESH_TEST_ENGINES=postgres bash "$script" >"$tmp/out" 2>&1
st=$?
set -e
if [[ $st -eq 2 && ! -s $log ]] && grep -q "DB_RESET_PREFLIGHT is for the self-test only" "$tmp/out"; then ok "the preflight override outside a self-test is refused"; else bad "override outside a self-test: status $st"; fi

# The real make target, RUN given in each way: nothing is expanded by make,
# an explicit empty value is refused, an omitted RUN sweeps.
mk() { # mk <make args...>: status in $st
	: >"$log"
	set +e
	env -u MAKEFLAGS -u MFLAGS -u MAKELEVEL -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN PATH="$bin:$PATH" AGENTMESH_KEYS_SELFTEST=1 AGENTMESH_KEYS_DIR="$keys" DB_RESET_PREFLIGHT="$bin/preflight" \
		AGENTMESH_TEST_ENGINES=postgres make -s -C "$here/../.." db-reset "$@" >"$tmp/out" 2>&1
	st=$?
	set -e
}
mkcanary=$tmp/mkcanary
for v in "\$(UNDEFINED)" "\$(shell touch $mkcanary)" ''; do
	mk "RUN=$v"
	if [[ $st -eq 2 && ! -s $log && ! -e $mkcanary ]] && grep -q "RUN is not a run id" "$tmp/out"; then ok "make refuses RUN=$(printf '%q' "$v")"; else bad "make RUN=$(printf '%q' "$v"): status $st, ran $(wc -l <"$log")"; fi
done
: >"$log"
set +e
env -u MAKEFLAGS -u MFLAGS -u MAKELEVEL -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN PATH="$bin:$PATH" AGENTMESH_KEYS_SELFTEST=1 AGENTMESH_KEYS_DIR="$keys" DB_RESET_PREFLIGHT="$bin/preflight" \
	AGENTMESH_TEST_ENGINES=postgres RUN="\$(shell touch $mkcanary)" make -s -C "$here/../.." db-reset >"$tmp/out" 2>&1
st=$?
set -e
if [[ $st -eq 2 && ! -s $log && ! -e $mkcanary ]] && grep -q "RUN is not a run id" "$tmp/out"; then ok "make refuses RUN from the environment"; else bad "make env RUN: status $st"; fi
mk
if [[ $st -eq 0 && $(cat "$log") == *$'arg=postgres\narg=--stale' ]]; then ok "make without RUN sweeps"; else bad "make without RUN: status $st $(cat "$tmp/out")"; fi
mk RUN=r0000000abcd
if [[ $st -eq 0 && $(cat "$log") == *$'arg=--run\narg=r0000000abcd' ]]; then ok "make passes a valid RUN as one argument"; else bad "make valid RUN: status $st $(cat "$tmp/out")"; fi

# The internal variables cannot be set from outside make: not on the command
# line, not from the environment, not with -e.
mk DB_RESET_RUN_GIVEN=1 DB_RESET_RUN=r0000000zzzz
if [[ $st -eq 0 && $(cat "$log") == *$'arg=postgres\narg=--stale' ]]; then ok "make ignores DB_RESET_RUN(_GIVEN) on the command line"; else bad "make internal command line: status $st $(cat "$log")"; fi
mk DB_RESET_RUN_ORIGIN=command
if [[ $st -eq 0 && $(cat "$log") == *$'arg=postgres\narg=--stale' ]]; then ok "make ignores DB_RESET_RUN_ORIGIN on the command line"; else bad "make origin command line: status $st $(cat "$log")"; fi
# An empty RUN stays a refused run id whatever the internals are set to.
for extra in DB_RESET_RUN_ORIGIN=undefined DB_RESET_RUN_GIVEN=; do
	mk RUN= "$extra"
	if [[ $st -eq 2 && ! -s $log ]] && grep -q "RUN is not a run id" "$tmp/out"; then ok "make refuses RUN= with $extra"; else bad "make RUN= $extra: status $st $(cat "$log")"; fi
done
mk RUN=r0000000abcd DB_RESET_RUN=r0000000zzzz
if [[ $st -eq 0 && $(cat "$log") == *$'arg=--run\narg=r0000000abcd' ]]; then ok "make passes RUN, not a command-line DB_RESET_RUN"; else bad "make RUN with DB_RESET_RUN: status $st $(cat "$log")"; fi
: >"$log"
set +e
env -u MAKEFLAGS -u MFLAGS -u MAKELEVEL -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN PATH="$bin:$PATH" AGENTMESH_KEYS_SELFTEST=1 AGENTMESH_KEYS_DIR="$keys" DB_RESET_PREFLIGHT="$bin/preflight" \
	AGENTMESH_TEST_ENGINES=postgres DB_RESET_RUN_GIVEN=1 DB_RESET_RUN=r0000000zzzz DB_RESET_RUN_ORIGIN=command make -e -s -C "$here/../.." db-reset >"$tmp/out" 2>&1
st=$?
set -e
if [[ $st -eq 0 && $(cat "$log") == *$'arg=postgres\narg=--stale' ]]; then ok "make -e ignores the internal variables from the environment"; else bad "make -e internal: status $st $(cat "$log")"; fi
# make store-test's sweep clears both variables.
if grep -q -- 'env -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN scripts/db-reset.sh' <<<"$(make -n -s -C "$here/../.." store-test 2>/dev/null)"; then ok "store-test's sweep clears DB_RESET_RUN and DB_RESET_RUN_GIVEN"; else bad "store-test's sweep does not clear both"; fi

# The script itself: GIVEN without a value is refused with exit 2.
: >"$log"
set +e
env -u MAKEFLAGS -u MFLAGS -u MAKELEVEL -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN PATH="$bin:$PATH" AGENTMESH_KEYS_SELFTEST=1 AGENTMESH_KEYS_DIR="$keys" DB_RESET_PREFLIGHT="$bin/preflight" \
	AGENTMESH_TEST_ENGINES=postgres DB_RESET_RUN_GIVEN=1 bash "$script" >"$tmp/out" 2>&1
st=$?
set -e
if [[ $st -eq 2 && ! -s $log ]] && grep -q "RUN is not a run id" "$tmp/out"; then ok "DB_RESET_RUN_GIVEN=1 without a value is refused"; else bad "GIVEN without a value: status $st"; fi

for v in '' $'postgres\noracle' 'postgres;oracle' 'post gres'; do
	: >"$log"
	set +e
	env -u MAKEFLAGS -u MFLAGS -u MAKELEVEL -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN PATH="$bin:$PATH" AGENTMESH_KEYS_SELFTEST=1 AGENTMESH_KEYS_DIR="$keys" DB_RESET_PREFLIGHT="$bin/preflight" \
		AGENTMESH_TEST_ENGINES="$v" bash "$script" >"$tmp/out" 2>&1
	st=$?
	set -e
	if [[ $st -eq 2 && ! -s $log ]] && grep -q "AGENTMESH_TEST_ENGINES" "$tmp/out"; then ok "engine list $(printf '%q' "$v") refused"; else bad "engine list $(printf '%q' "$v"): status $st"; fi
done

echo "db-reset.test: $pass passed, $fail failed"
((fail == 0))
