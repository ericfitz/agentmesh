#!/usr/bin/env bash
# Self-test for the split done gate: make check-postgres, make check-oracle and
# make check (scripts/check-both.sh). Nothing here touches a database, Docker,
# a key or the cloud: the Makefile runs with -n (it prints the commands), and
# check-both.sh runs against a fake make. Prints one line per case and a count.
set -euo pipefail
unset CHECK_BASE MAKEFLAGS MFLAGS MAKEOVERRIDES MAKELEVEL CHANGED AGENTMESH_TEST_ENGINES AGENTMESH_API_ENGINE

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
[[ -f $root/Makefile ]] || { echo "check-split.test: $root/Makefile not found" >&2; exit 1; }
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

pass=0
fail=0
ok() {
	echo "PASS $1"
	pass=$((pass + 1))
}
bad() {
	echo "FAIL $1"
	fail=$((fail + 1))
}
# expect NAME CONDITION-EXIT-STATUS
expect() { if (($2 == 0)); then ok "$1"; else bad "$1"; fi; }

# dry TARGET [VAR=value ...]: the commands make would run, with CHANGED given.
dry() {
	local target=$1
	shift
	(cd "$root" && make -n --no-print-directory "$target" "$@" 2>&1)
}
has() { grep -q -- "$2" <<<"$1"; }
lacks() { ! grep -q -- "$2" <<<"$1"; }

# A change that selects every target of the Postgres half: a new package.
everything="CHANGED=internal/newpkg/x.go"

# --- Selection: the Oracle half.
for c in "internal/newpkg/x.go:store-test" "internal/store/dialect/dialect.go:store-test" \
	"internal/store/channels/a.go:store-test-chat" "internal/store/delivery/a.go:store-test-delivery" \
	"scripts/dev-up.sh:" "deploy/Dockerfile:" "internal/handlers/chat/h.go:" "internal/api/x.go:" "docs/x.md:" "api/openapi.yaml:"; do
	path=${c%%:*} want=${c#*:}
	got=$(cd "$root" && make --no-print-directory selected-print-oracle "CHANGED=$path" 2>&1)
	if [[ $got == "$want" ]]; then ok "check-oracle selects '$want' for $path"; else bad "check-oracle for $path: want '$want', got '$got'"; fi
done
got=$(cd "$root" && make --no-print-directory selected-print-oracle "CHANGED=internal/store/channels/a.go internal/store/delivery/a.go" 2>&1)
if [[ $got == "store-test-chat store-test-delivery" ]]; then ok "check-oracle selects two areas"; else bad "two areas: got '$got'"; fi

# --- check-oracle runs no Postgres, Docker, lint or unit step, and only the Oracle key.
out=$(dry check-oracle "$everything")
expect "check-oracle runs the store suite" "$(has "$out" 'selected-oracle AGENTMESH_TEST_ENGINES=oracle' && echo 0 || echo 1)"
expect "check-oracle prints the Oracle with-keys invocation" "$(has "$out" 'with-keys.sh --scan .local/test-out/oracle' && echo 0 || echo 1)"
expect "check-oracle loads the Oracle key" "$(has "$out" 'AGENTMESH_TEST_ADB_PW' && echo 0 || echo 1)"
for word in AGENTMESH_TEST_PG_PW dev-db docker 'agentmesh-server' golangci-lint 'gotestsum.*unit.json' govulncheck api-test scripts/tests 'image' 'generate-check' 'TEST_ENGINES=postgres'; do
	expect "check-oracle output lacks '$word'" "$(lacks "$out" "$word" && echo 0 || echo 1)"
done
out=$(dry check-oracle CHANGED=scripts/dev-up.sh)
expect "check-oracle says so when nothing selected needs Oracle" "$(has "$out" 'nothing selected needs Oracle' && echo 0 || echo 1)"
expect "check-oracle with nothing selected runs no suite" "$(lacks "$out" 'with-keys' && echo 0 || echo 1)"
# The caller's environment cannot widen the Oracle half.
out=$(cd "$root" && AGENTMESH_TEST_ENGINES=postgres,oracle make -n --no-print-directory check-oracle "$everything" 2>&1)
expect "check-oracle pins oracle against the caller's engines" "$(lacks "$out" AGENTMESH_TEST_PG_PW && has "$out" AGENTMESH_TEST_ADB_PW && echo 0 || echo 1)"

# --- check-postgres runs the gates and every selected target on Postgres only.
out=$(dry check-postgres "$everything")
for word in golangci-lint 'generate-check.sh' 'govulncheck' 'scripts/tests' 'AGENTMESH_TEST_ENGINES=postgres AGENTMESH_API_ENGINE=postgres' AGENTMESH_TEST_PG_PW 'dev-db.sh up'; do
	expect "check-postgres output has '$word'" "$(has "$out" "$word" && echo 0 || echo 1)"
done
for word in AGENTMESH_TEST_ADB_PW 'TEST_ENGINES=oracle' 'API_ENGINE=oracle' 'with-keys.sh --scan .local/test-out/oracle' 'test-preflight.sh.*oracle' 'oci '; do
	expect "check-postgres output lacks '$word'" "$(lacks "$out" "$word" && echo 0 || echo 1)"
done
# The caller cannot send it to Oracle, by either selector.
out=$(cd "$root" && AGENTMESH_TEST_ENGINES=oracle AGENTMESH_API_ENGINE=oracle make -n --no-print-directory check-postgres "$everything" AGENTMESH_API_ENGINE=oracle 2>&1)
expect "check-postgres pins both selectors to postgres" "$(lacks "$out" AGENTMESH_TEST_ADB_PW && lacks "$out" 'api-test-oracle' && has "$out" AGENTMESH_TEST_PG_PW && echo 0 || echo 1)"
out=$(dry check-postgres "$everything" GENERATE_CHECK_STEP=)
expect "check-postgres skips generate-check when make check ran it" "$(lacks "$out" 'generate-check.sh' && has "$out" golangci-lint && echo 0 || echo 1)"

# --- Per-engine output paths: the jsonfile, the key scan and the sentinel scan agree.
out=$(dry store-test AGENTMESH_TEST_ENGINES=oracle)
expect "store-test on oracle writes only under test-out/oracle" "$(has "$out" '--scan .local/test-out/oracle ' && has "$out" 'jsonfile .local/test-out/oracle/store.json' && has "$out" 'sentinel-scan.sh store-test .local/test-out/oracle' && lacks "$out" 'test-out/postgres' && echo 0 || echo 1)"
out=$(dry store-test AGENTMESH_TEST_ENGINES=postgres)
expect "store-test on postgres writes only under test-out/postgres" "$(has "$out" '--scan .local/test-out/postgres ' && has "$out" 'jsonfile .local/test-out/postgres/store.json' && has "$out" 'sentinel-scan.sh store-test .local/test-out/postgres' && lacks "$out" 'test-out/oracle' && echo 0 || echo 1)"
out=$(dry store-test)
expect "store-test on both engines uses its own directory" "$(has "$out" 'jsonfile .local/test-out/postgres-oracle/store.json' && has "$out" '--scan .local/test-out/postgres-oracle ' && echo 0 || echo 1)"
out=$(dry store-test AGENTMESH_TEST_ENGINES=oracle,postgres)
expect "the engine order does not change the directory" "$(has "$out" 'jsonfile .local/test-out/postgres-oracle/store.json' && echo 0 || echo 1)"
out=$(dry store-test 'AGENTMESH_TEST_ENGINES=oracle,../../x')
expect "an unknown engine name never reaches a path" "$(lacks "$out" 'test-out[^ ]*\.\.' && has "$out" 'jsonfile .local/test-out/oracle/store.json' && echo 0 || echo 1)"
out=$(dry api-test-postgres)
expect "api-test-postgres writes only under test-out/postgres" "$(has "$out" '--scan .local/test-out/postgres ' && has "$out" 'jsonfile .local/test-out/postgres/api.json' && has "$out" 'sentinel-scan.sh api-test .local/test-out/postgres' && lacks "$out" 'test-out/oracle' && echo 0 || echo 1)"
out=$(dry api-test-oracle)
expect "api-test-oracle writes only under test-out/oracle" "$(has "$out" '--scan .local/test-out/oracle ' && has "$out" 'jsonfile .local/test-out/oracle/api.json' && has "$out" 'sentinel-scan.sh api-test .local/test-out/oracle' && lacks "$out" 'test-out/postgres' && echo 0 || echo 1)"
out=$(dry unit)
expect "unit keeps its own file under test-out" "$(has "$out" 'jsonfile .local/test-out/unit.json' && echo 0 || echo 1)"

# --- check-both.sh against a fake make: generate-check first and alone, then the
# halves at the same time (each waits for the other's marker, so a serial run
# times out), a log per half, and a failure in either fails the run.
mkdir -p "$tmp/tree/scripts"
cp "$root/scripts/check-both.sh" "$root/scripts/sentinel-scan.sh" "$tmp/tree/scripts/"
cat >"$tmp/fake-make" <<'FAKE'
#!/usr/bin/env bash
set -u
rec=$FAKE_DIR/calls
printf '%s\n' "$*" >>"$rec"
rendezvous() { # mine theirs
	: >"$FAKE_DIR/$1"
	for _ in $(seq 1 100); do
		[[ -e $FAKE_DIR/$2 ]] && return 0
		perl -e 'select(undef,undef,undef,0.1)'
	done
	echo "no overlap: $2 never appeared" >&2
	return 7
}
hang() { # a long-running grandchild, as a test process under make
	if [[ -n ${FAKE_HANG:-} ]]; then
		[[ -z ${FAKE_SLOWTERM:-} ]] || trap 'sleep 3; : >"$FAKE_DIR/cleaned-'"$1"'"; exit 0' TERM
		sleep 300 &
		echo $! >"$FAKE_DIR/child-$1"
		wait
	fi
}
case " $* " in
*" check-parity "*)
	[[ -e $FAKE_DIR/pg-started && -e $FAKE_DIR/ora-started ]] || { echo "parity ran before both halves" >&2; exit 9; }
	echo "parity output"
	exit "${FAKE_PAR_RC:-0}"
	;;
*" generate-check "*)
	[[ ! -e $FAKE_DIR/pg-started && ! -e $FAKE_DIR/ora-started ]] || { echo "generate-check ran after a half started" >&2; exit 9; }
	: >"$FAKE_DIR/gen-done"
	;;
*" check-postgres "*)
	[[ -e $FAKE_DIR/gen-done ]] || exit 8
	echo "postgres half output"
	rendezvous pg-started ora-started || exit $?
	[[ -z ${FAKE_LEAK:-} ]] || echo "leak $FAKE_LEAK"
	hang pg
	exit "${FAKE_PG_RC:-0}"
	;;
*" check-oracle "*)
	[[ -e $FAKE_DIR/gen-done ]] || exit 8
	echo "oracle half output"
	rendezvous ora-started pg-started || exit $?
	hang ora
	exit "${FAKE_ORA_RC:-0}"
	;;
esac
FAKE
chmod +x "$tmp/fake-make"

both() { # runs check-both.sh in the tree with the fake make; sets out, rc
	rm -rf "$tmp/fake" "$tmp/tree/.local"
	mkdir -p "$tmp/fake"
	rc=0
	out=$(cd "$tmp/tree" && MAKE="$tmp/fake-make" FAKE_DIR="$tmp/fake" "$@" bash scripts/check-both.sh 2>&1) || rc=$?
}
both env
expect "check-both: both halves pass, run at the same time" "$([[ $rc -eq 0 ]] && has "$out" 'check-postgres passed' && has "$out" 'check-oracle passed' && echo 0 || echo 1)"
expect "check-both: generate-check ran once, first" "$([[ $(head -n1 "$tmp/fake/calls") == *generate-check* && $(grep -c generate-check "$tmp/fake/calls") -eq 1 ]] && echo 0 || echo 1)"
expect "check-both: check-postgres skips generate-check" "$(grep -q 'check-postgres GENERATE_CHECK_STEP=$' "$tmp/fake/calls" && echo 0 || echo 1)"
expect "check-both: a log per half" "$(grep -q 'postgres half output' "$tmp/tree/.local/test-out/check/check-postgres.log" && grep -q 'oracle half output' "$tmp/tree/.local/test-out/check/check-oracle.log" && ! grep -q 'oracle half' "$tmp/tree/.local/test-out/check/check-postgres.log" && echo 0 || echo 1)"
both env FAKE_PG_RC=3
expect "check-both: a failing Postgres half fails the run, names it and shows its log" "$([[ $rc -ne 0 ]] && has "$out" 'check-postgres FAILED with exit 3' && has "$out" 'postgres half output' && has "$out" 'check-oracle passed' && echo 0 || echo 1)"
both env FAKE_ORA_RC=4
expect "check-both: a failing Oracle half fails the run, names it and shows its log" "$([[ $rc -ne 0 ]] && has "$out" 'check-oracle FAILED with exit 4' && has "$out" 'oracle half output' && has "$out" 'check-postgres passed' && echo 0 || echo 1)"
rm -rf "$tmp/fake" "$tmp/tree/.local"
mkdir -p "$tmp/fake"
rc=0
out=$(cd "$tmp/tree" && FAKE_DIR="$tmp/fake" env -u MAKE bash scripts/check-both.sh 2>&1) || rc=$?
expect "check-both: an unset MAKE is refused naming it" "$([[ $rc -ne 0 ]] && has "$out" 'MAKE is not set' && echo 0 || echo 1)"
rc=0
out=$(cd "$tmp/tree" && MAKE="$tmp/fake-make" FAKE_DIR="$tmp/fake" bash scripts/check-both.sh extra 2>&1) || rc=$?
expect "check-both: an argument is refused" "$([[ $rc -ne 0 ]] && has "$out" 'takes no argument' && echo 0 || echo 1)"
mkdir -p "$tmp/tree/.local" "$tmp/elsewhere"
rm -rf "$tmp/tree/.local/test-out"
ln -s "$tmp/elsewhere" "$tmp/tree/.local/test-out"
rc=0
out=$(cd "$tmp/tree" && MAKE="$tmp/fake-make" FAKE_DIR="$tmp/fake" bash scripts/check-both.sh 2>&1) || rc=$?
expect "check-both: a symlinked output directory is refused" "$([[ $rc -ne 0 && -z $(ls "$tmp/elsewhere") ]] && has "$out" 'is a symlink' && echo 0 || echo 1)"

# --- Parity is a gate step: it runs after both halves passed, has its own log,
# and fails the run; it is skipped, and the run fails, when a half failed.
both env
expect "check-both: check-parity ran after both halves and has a log" "$([[ $(tail -n1 "$tmp/fake/calls") == *check-parity* ]] && grep -q 'parity output' "$tmp/tree/.local/test-out/check/check-parity.log" && has "$out" 'check-parity passed' && echo 0 || echo 1)"
both env FAKE_PAR_RC=5
expect "check-both: a failing parity step fails the run" "$([[ $rc -ne 0 ]] && has "$out" 'check-parity FAILED with exit 5' && echo 0 || echo 1)"
both env FAKE_PG_RC=3
expect "check-both: parity is not run when a half failed" "$([[ $rc -ne 0 ]] && ! grep -q check-parity "$tmp/fake/calls" && has "$out" 'check-parity not run' && echo 0 || echo 1)"
# shellcheck disable=SC2016 # the pattern is literal text
expect "no gate path can skip parity: check-both.sh runs it, the Makefile defines it, the agreement requires it" "$(grep -q '"\$MAKE" --no-print-directory check-parity' "$root/scripts/check-both.sh" && grep -q '^check-parity:' "$root/Makefile" && grep -q 'check-parity' "$root/docs/team/working-agreement.md" && echo 0 || echo 1)"
out=$(dry check-parity CHANGED=internal/store/store.go)
expect "check-parity compares the two engines' catalog directories" "$(has "$out" 'go run ./tools/catalogparity .local/test-out/postgres .local/test-out/oracle' && echo 0 || echo 1)"
out=$(dry check-parity CHANGED=internal/store/channels/a.go)
expect "check-parity has nothing to compare when only an area suite is selected" "$(has "$out" 'full store suite is not selected' && lacks "$out" 'go run' && echo 0 || echo 1)"
out=$(dry check-parity CHANGED=scripts/dev-up.sh)
expect "check-parity has nothing to compare when no store suite is selected" "$(has "$out" 'full store suite is not selected' && echo 0 || echo 1)"
# The halves print the facts of their tree when they start, and each store run
# gets its own output directory for dumps and snapshots.
out=$(dry check-postgres "$everything")
expect "check-postgres prints head, merge base, tree and selection first" "$([[ $(grep -v '^:$' <<<"$out" | head -n1) == 'echo "check-postgres: head='* ]] && has "$out" 'selected=api-test cats scripts-test store-test' && echo 0 || echo 1)"
out=$(dry check-oracle CHANGED=scripts/dev-up.sh)
expect "check-oracle's nothing-selected line carries the same facts" "$(has "$out" 'check-oracle: head=' && has "$out" 'selected=nothing' && echo 0 || echo 1)"
out=$(dry store-test AGENTMESH_TEST_ENGINES=oracle)
expect "store-test gives the test process its engine's directory" "$(has "$out" "AGENTMESH_TEST_OUT='$root/.local/test-out/oracle'" && has "$out" 'rm -f .local/test-out/oracle/catalog-\*.json' && echo 0 || echo 1)"
out=$(dry api-test-postgres)
expect "api-test-postgres gives the test process its engine's directory" "$(has "$out" "AGENTMESH_TEST_OUT='$root/.local/test-out/postgres'" && echo 0 || echo 1)"
# Facts reach the halves from the environment make exports (a real base, no CHANGED given).
out=$(cd "$root" && make -n --no-print-directory check-oracle 2>&1) || true
out=${out%%$'\n'*}
expect "the facts are real when CHANGED is not given" "$([[ $out =~ head=[0-9a-f]{40}\ merge-base=[0-9a-f]{40}\ tree=(clean|dirty)\  ]] && echo 0 || echo 1)"

# --- A log with a test sentinel password fails the run before any of it is shown.
both env FAKE_LEAK=SENTINEL-pw-7f3a
expect "check-both: a sentinel in a log fails the run and shows no log line" "$([[ $rc -ne 0 ]] && has "$out" 'nothing from the logs is shown' && lacks "$out" 'postgres half output' && lacks "$out" 'check-postgres passed' && echo 0 || echo 1)"

# --- A signal stops both halves' whole process groups, the test processes included.
rm -rf "$tmp/fake" "$tmp/tree/.local"
mkdir -p "$tmp/fake"
(cd "$tmp/tree" && MAKE="$tmp/fake-make" FAKE_DIR="$tmp/fake" FAKE_HANG=1 exec bash scripts/check-both.sh >"$tmp/sig.out" 2>&1) &
script_pid=$!
for _ in $(seq 1 100); do
	[[ -e $tmp/fake/child-pg && -e $tmp/fake/child-ora ]] && break
	perl -e 'select(undef,undef,undef,0.1)'
done
kill -TERM "$script_pid"
rc=0
wait "$script_pid" || rc=$?
alive=0
for _ in $(seq 1 30); do
	alive=0
	for c in pg ora; do
		kill -0 "$(cat "$tmp/fake/child-$c")" 2>/dev/null && alive=1
	done
	((alive == 0)) && break
	perl -e 'select(undef,undef,undef,0.1)'
done
expect "check-both: TERM stops both halves and their test processes" "$([[ $rc -eq 143 && $alive -eq 0 ]] && grep -q 'stopped by signal 15' "$tmp/sig.out" && echo 0 || echo 1)"
for c in pg ora; do kill -KILL "$(cat "$tmp/fake/child-$c" 2>/dev/null)" 2>/dev/null || true; done
expect "check-both: the process groups are printed and recorded for a stop by hand" "$(has "$(cat "$tmp/sig.out")" 'kill -TERM -- -' && [[ $(wc -l <"$tmp/tree/.local/test-out/check/groups") -eq 2 ]] && echo 0 || echo 1)"
expect "check-both: no KILL is ever sent to a half" "$(! grep -q -- '-KILL' "$root/scripts/check-both.sh" && echo 0 || echo 1)"

# A half that takes a while to clean up on TERM is waited for, not cut off.
rm -rf "$tmp/fake" "$tmp/tree/.local"
mkdir -p "$tmp/fake"
(cd "$tmp/tree" && MAKE="$tmp/fake-make" FAKE_DIR="$tmp/fake" FAKE_HANG=1 FAKE_SLOWTERM=1 exec bash scripts/check-both.sh >"$tmp/sig2.out" 2>&1) &
script_pid=$!
for _ in $(seq 1 100); do
	[[ -e $tmp/fake/child-pg && -e $tmp/fake/child-ora ]] && break
	perl -e 'select(undef,undef,undef,0.1)'
done
kill -TERM "$script_pid"
rc=0
wait "$script_pid" || rc=$?
expect "check-both: the script returns only after both halves finished their TERM cleanup" "$([[ $rc -eq 143 && -e $tmp/fake/cleaned-pg && -e $tmp/fake/cleaned-ora ]] && echo 0 || echo 1)"
for c in pg ora; do kill -KILL "$(cat "$tmp/fake/child-$c" 2>/dev/null)" 2>/dev/null || true; done

# --- The working-state digest (scripts/check-state.sh).
sr=$tmp/staterepo
mkdir -p "$sr/scripts"
cp "$root/scripts/check-state.sh" "$sr/scripts/"
git -C "$sr" init -q
git -C "$sr" config user.email t@example.invalid
git -C "$sr" config user.name t
printf '.local/\n' >"$sr/.gitignore"
printf 'one\n' >"$sr/a.txt"
git -C "$sr" add -A
git -C "$sr" commit -qm base
digest() { (cd "$sr" && bash scripts/check-state.sh); }
d0=$(digest)
expect "check-state: a clean tree has a stable 64-hex digest" "$([[ $d0 =~ ^[0-9a-f]{64}$ && $(digest) == "$d0" ]] && echo 0 || echo 1)"
printf 'two\n' >"$sr/a.txt"
d1=$(digest)
printf 'three\n' >"$sr/a.txt"
d2=$(digest)
expect "check-state: two different edits of one commit differ from each other and from clean" "$([[ $d1 != "$d0" && $d2 != "$d1" && $d2 != "$d0" ]] && echo 0 || echo 1)"
git -C "$sr" checkout -q -- a.txt
printf 'x\n' >"$sr/new.txt"
d3=$(digest)
printf 'y\n' >"$sr/new.txt"
d4=$(digest)
expect "check-state: an untracked file, and its content, change the digest" "$([[ $d3 != "$d0" && $d4 != "$d3" ]] && echo 0 || echo 1)"
rm "$sr/new.txt"
mkdir -p "$sr/.local" && printf 'z\n' >"$sr/.local/ignored"
expect "check-state: an ignored file does not" "$([[ $(digest) == "$d0" ]] && echo 0 || echo 1)"
# A FIFO that would block a reader is never opened (git does not list a FIFO as
# untracked at all, so the digest is unchanged; a symlink it does list is counted, not followed).
mkfifo "$sr/pipe"
rc=0
d5=$(cd "$sr" && perl -e 'alarm 10; exec @ARGV' bash scripts/check-state.sh) || rc=$?
expect "check-state: an untracked FIFO does not block the digest" "$([[ $rc -eq 0 && $d5 == "$d0" ]] && echo 0 || echo 1)"
rm "$sr/pipe"
ln -s /dev/zero "$sr/link"
rc=0
d6=$(cd "$sr" && perl -e 'alarm 10; exec @ARGV' bash scripts/check-state.sh) || rc=$?
expect "check-state: an untracked symlink is counted, not followed" "$([[ $rc -eq 0 && $d6 != "$d0" ]] && echo 0 || echo 1)"
rm "$sr/link"
out=$(dry check-parity CHANGED=scripts/dev-up.sh)
expect "check-parity prints the facts line even when it has nothing to compare" "$([[ $(head -n1 <<<"$out") == 'echo "check-parity: head='* ]] && has "$out" 'state=' && echo 0 || echo 1)"
out=$(dry store-test AGENTMESH_TEST_ENGINES=postgres)
expect "store-test runs uncached, so the parity snapshot is always written" "$(has "$out" '-tags store -count=1 ' && echo 0 || echo 1)"

# --- scripts-test runs its tests from a clean make environment: under the
# variables a gate half pins, the engine-selector self-test still passes
# (without the clean environment, the pinned AGENTMESH_API_ENGINE beat the
# test's own and "something ran before the refusal"). Only that one test runs
# (SCRIPTS_TESTS), so this case does not start scripts-test inside scripts-test.
rc=0
out=$(cd "$root" && make --no-print-directory scripts-test SCRIPTS_TESTS=scripts/tests/api-test-engine.test.sh AGENTMESH_TEST_ENGINES=postgres AGENTMESH_API_ENGINE=postgres GENERATE_CHECK_STEP= 2>&1) || rc=$?
expect "scripts-test passes under the variables check-postgres pins" "$([[ $rc -eq 0 ]] && has "$out" '8 run, 8 passed' && echo 0 || echo 1)"
rc=0
out=$(cd "$root" && CHANGED=docs/x.md CHECK_HEAD=x AGENTMESH_TEST_ENGINES=oracle make --no-print-directory scripts-test SCRIPTS_TESTS=scripts/tests/api-test-engine.test.sh 2>&1) || rc=$?
expect "scripts-test passes with the exported variables set too" "$([[ $rc -eq 0 ]] && has "$out" '8 run, 8 passed' && echo 0 || echo 1)"

# --- SCRIPTS_TESTS narrows only a direct scripts-test, from the command line.
out=$(cd "$root" && SCRIPTS_TESTS=bogus.test.sh make -n --no-print-directory scripts-test 2>&1) || true
expect "an environment SCRIPTS_TESTS is ignored" "$(has "$out" "'scripts/tests/api-test-engine.test.sh'" && lacks "$out" bogus && echo 0 || echo 1)"
out=$(cd "$root" && make -n --no-print-directory scripts-test SCRIPTS_TESTS=scripts/tests/api-test-engine.test.sh 2>&1) || true
expect "a command-line SCRIPTS_TESTS narrows a direct scripts-test" "$(has "$out" "'scripts/tests/api-test-engine.test.sh'" && lacks "$out" "'scripts/tests/cats.test.sh'" && echo 0 || echo 1)"
rc=0
out=$(cd "$root" && make --no-print-directory scripts-test SCRIPTS_TESTS= 2>&1) || rc=$?
expect "an empty list fails scripts-test with a message" "$([[ $rc -ne 0 ]] && has "$out" 'list of self-tests is empty' && echo 0 || echo 1)"
rc=0
out=$(cd "$root" && make --no-print-directory scripts-test SCRIPTS_TESTS=scripts/tests/no-such.test.sh 2>&1) || rc=$?
expect "a name that is no file fails scripts-test naming it" "$([[ $rc -ne 0 ]] && has "$out" 'no-such.test.sh is not a file' && echo 0 || echo 1)"
for g in check-postgres check; do
	rc=0
	# A real run: the guard is the first prerequisite, so nothing else starts.
	out=$(cd "$root" && make --no-print-directory "$g" CHANGED=Makefile SCRIPTS_TESTS=scripts/tests/api-test-engine.test.sh 2>&1) || rc=$?
	expect "$g refuses a command-line SCRIPTS_TESTS before running anything" "$([[ $rc -ne 0 ]] && has "$out" 'SCRIPTS_TESTS is set outside the Makefile' && lacks "$out" golangci-lint && lacks "$out" check-both && echo 0 || echo 1)"
done
out=$(cd "$root" && SCRIPTS_TESTS=x make -n --no-print-directory check-postgres CHANGED=Makefile 2>&1) || true
expect "check-postgres accepts an environment SCRIPTS_TESTS (it is ignored)" "$(has "$out" golangci-lint && echo 0 || echo 1)"

echo "check-split.test: $pass passed, $fail failed"
[[ $fail -eq 0 ]]
