#!/usr/bin/env bash
# Hermetic self-test for scripts/cats-gate.sh: a disposable repository copy,
# stub go, curl and cats binaries, and stub dev-db.sh, with-keys.sh, db-reset.sh
# and cats.sh. No Docker, no database, no network. Prints one line per case and
# a summary count.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
for f in scripts/cats-gate.sh scripts/check-tools.sh scripts/lib/filestat.sh api/cats-operations.txt api/cats-gate-fuzzers.txt api/openapi.yaml; do
	[[ -f $root/$f ]] || { echo "cats-gate.test: $root/$f not found" >&2; exit 1; }
done
bash_bin=$(command -v bash)
jq_bin=$(command -v jq)
perl_bin=$(command -v perl)

tmp=$(mktemp -d)
cleanup() { rm -rf "$tmp"; }
trap cleanup EXIT

copy=$tmp/repo
mkdir -p "$copy/scripts/lib" "$copy/api" "$copy/.local"
chmod 700 "$copy/.local"
cp "$root/scripts/cats-gate.sh" "$root/scripts/check-tools.sh" "$copy/scripts/"
cp "$root/scripts/lib/filestat.sh" "$copy/scripts/lib/"
cp "$root/api/cats-operations.txt" "$root/api/cats-gate-fuzzers.txt" "$root/api/openapi.yaml" "$copy/api/"
touch "$copy/api/cats.properties" "$copy/api/cats-refdata.yml"

rec=$tmp/rec
mkdir -p "$rec"

# Stub scripts the gate calls by path. Each records its arguments, never a secret.
cat >"$copy/scripts/dev-db.sh" <<'STUB'
#!/usr/bin/env bash
printf 'dev-db %s\n' "$*" >>"$STUB_REC/calls"
STUB
cat >"$copy/scripts/with-keys.sh" <<'STUB'
#!/usr/bin/env bash
# with-keys.sh [--scan DIR] NAME... -- cmd...
printf 'with-keys %s\n' "$*" >>"$STUB_REC/calls"
[[ ${1:-} == --scan ]] && shift 2
while [[ $# -gt 0 && $1 != -- ]]; do shift; done
shift
exec "$@"
STUB
cat >"$copy/scripts/db-reset.sh" <<'STUB'
#!/usr/bin/env bash
printf 'db-reset run=%s given=%s engines=%s args=%s\n' "${DB_RESET_RUN:-}" "${DB_RESET_RUN_GIVEN:-}" "${AGENTMESH_TEST_ENGINES:-}" "$*" >>"$STUB_REC/calls"
[[ ${STUB_DB_RESET_FAIL:-} == 1 ]] && exit 1
exit 0
STUB
cat >"$copy/scripts/cats.sh" <<'STUB'
#!/usr/bin/env bash
# Stub of scripts/cats.sh: records its arguments and the token file's state.
printf 'cats %s\n' "$*" >>"$STUB_REC/calls"
tf=""
prev=""
for a in "$@"; do
	[[ $prev == --token-file ]] && tf=$a
	prev=$a
done
if [[ -n $tf ]]; then
	perl -e 'printf "token-mode %o\n", (stat($ARGV[0]))[2] & 07777' "$tf" >>"$STUB_REC/calls"
	head -c 6 "$tf" >>"$STUB_REC/token-prefix"
fi
bf=""
prev=""
for a in "$@"; do
	[[ $prev == --basic-file ]] && bf=$a
	prev=$a
done
if [[ -n $bf ]]; then
	perl -e 'printf "basic-mode %o\n", (stat($ARGV[0]))[2] & 07777' "$bf" >>"$STUB_REC/calls"
	cut -d: -f1 "$bf" >"$STUB_REC/basic-id"
fi
case ${STUB_CATS_MODE:-pass} in
hang)
	: >"$STUB_REC/cats-started"
	sleep 30
	;;
fail)
	echo "cats: 10 run, 7 passed, 2 failed, 1 warnings (report: /x)"
	echo "  FAIL Test 4 [InvalidFields] POST /v1/channels -> 500 (Unexpected response code)"
	exit 1
	;;
*)
	echo "cats: 12 run, 12 passed, 0 failed, 3 warnings (report: /x)"
	;;
esac
STUB
chmod +x "$copy/scripts/"*.sh

stubs=$tmp/stubs
mkdir -p "$stubs"
ln -s "$jq_bin" "$stubs/jq"
ln -s "$perl_bin" "$stubs/perl"
cat >"$stubs/cats" <<'STUB'
#!/bin/sh
if [ "$1" = list ]; then
	perl -ne 's/#.*//; s/\s//g; next unless length; print " * \e[1;32m$_\e[m - stub\n"' "$CATS_STUB_FUZZERS"
	exit 0
fi
echo "CATS version 15.6.0"
STUB
chmod +x "$stubs/cats"

# go stub: go build -o OUT PKG writes a stub program.
cat >"$stubs/go" <<'STUB'
#!/bin/sh
printf 'go %s\n' "$*" >>"$STUB_REC/calls"
[ "$1" = build ] || exit 2
out=""
pkg=""
while [ $# -gt 0 ]; do
	case $1 in
	-o) out=$2; shift ;;
	./*) pkg=$1 ;;
	esac
	shift
done
case $pkg in
./cmd/agentmesh-server)
	cat >"$out" <<'SRV'
#!/bin/sh
# Stub server: admin schema apply exits 0; serve records and waits.
if [ "$1" = admin ]; then
	printf 'server %s\n' "$*" >>"$STUB_REC/calls"
	exit 0
fi
printf 'server %s\n' "$*" >>"$STUB_REC/calls"
cfg=""
while [ $# -gt 0 ]; do [ "$1" = --config ] && cfg=$2; shift; done
printf '%s\n' "$$" >"$STUB_REC/server.pid"
[ "${STUB_SERVER_MODE:-}" = exit ] && exit 0
bf=$(sed -n 's/^bootstrap_file: *//p' "$cfg" | tr -d "'\"")
cp "$bf" "$STUB_REC/bootstrap.yaml"
sf=$(sed -n 's/^ *secret_file: *//p' "$bf" | tr -d "'\"")
perl -e 'printf "%o\n", (stat($ARGV[0]))[2] & 07777' "$sf" >"$STUB_REC/secret-mode"
head -c 6 "$sf" >"$STUB_REC/secret-prefix"
trap 'exit 0' TERM INT
while :; do sleep 1; done
SRV
	chmod +x "$out"
	;;
./tools/catsrun)
	cat >"$out" <<'TOOL'
#!/bin/sh
# Stub catsrun: create --dir D --listen ADDR --bootstrap-file F
printf 'catsrun %s\n' "$*" >>"$STUB_REC/calls"
[ "$1" = create ] || exit 2
dir=""; listen=""; bf=""
while [ $# -gt 0 ]; do
	case $1 in
	--dir) dir=$2; shift ;;
	--listen) listen=$2; shift ;;
	--bootstrap-file) bf=$2; shift ;;
	esac
	shift
done
printf 'rstub0000001\n' >"$dir/run-id"
printf 'owner-password\n' >"$dir/owner.pw"
printf 'runtime-password\n' >"$dir/runtime.pw"
printf "listen: '%s'\n" "$listen" >"$dir/serve.yaml"
printf "bootstrap_file: '%s'\n" "$bf" >>"$dir/serve.yaml"
printf "db_engine: postgres\n" >"$dir/apply.yaml"
printf 'run rstub0000001\n'
TOOL
	chmod +x "$out"
	;;
*) exit 2 ;;
esac
STUB
cat >"$stubs/curl" <<'STUB'
#!/bin/sh
printf 'curl %s\n' "$*" >>"$STUB_REC/calls"
case " $* " in
*" -K "*) printf '{"access_token":"amtok_STUBTOKENVALUE","token_type":"Bearer","expires_in":3600}\n' ;;
esac
exit 0
STUB
chmod +x "$stubs/go" "$stubs/curl"

gate_dir=$copy/.local/test-out/cats-gate
run=0 passed=0 failed=0 failed_names=()
out="" rc=0
result() {
	run=$((run + 1))
	if (($2)); then
		passed=$((passed + 1)); echo "PASS $1"
	else
		failed=$((failed + 1)); failed_names+=("$1"); echo "FAIL $1 (exit $rc): $out"
	fi
}
reset_rec() { rm -rf "$rec"; mkdir -p "$rec"; }
alive() { [[ -n $1 ]] && kill -0 "$1" 2>/dev/null; }

run_gate() {
	reset_rec
	set +e
	out=$(STUB_REC="$rec" CATS_STUB_FUZZERS="$tmp/fz.known" PATH="$stubs:/usr/bin:/bin" TMPDIR="$tmp" "$bash_bin" "$copy/scripts/cats-gate.sh" "$@" 2>&1)
	rc=$?
	set -e
}

ops=$(paste -sd, "$root/api/cats-operations.txt")
cp "$copy/api/cats-gate-fuzzers.txt" "$tmp/fz.known"
fz=$(sed -e 's/#.*//' -e 's/[[:space:]]//g' -e '/^$/d' "$root/api/cats-gate-fuzzers.txt" | paste -sd, -)

# 1. A clean run: both phases run, the totals add up, nothing is left behind.
run_gate
calls=$(cat "$rec/calls" 2>/dev/null || true)
server_pid=$(cat "$rec/server.pid" 2>/dev/null || true)
ok=0
if [[ $rc -eq 0 && $out == *"cats-gate: 24 run, 24 passed, 0 failed"* ]] &&
	grep -qF -- "--operations $ops --fuzzers $fz" <<<"$calls" &&
	grep -qF -- "--skip-operations $ops --fuzzers HappyPath" <<<"$calls" &&
	grep -q '^dev-db up$' <<<"$calls" &&
	grep -q '^db-reset run=rstub0000001 given=1 engines=postgres args=--no-preflight$' <<<"$calls" &&
	[[ -n $server_pid ]] && ! alive "$server_pid" &&
	[[ -z $(ls -A "$gate_dir" 2>/dev/null) ]]; then
	ok=1
fi
result "a clean run runs both phases, sums the counts, drops the run and leaves no directory or server" $ok

# 2. What the run created: a mode-600 secret file, an administrator in the
# bootstrap file, a mode-600 token file, and no secret or token on any argv.
secret_mode=$(cat "$rec/secret-mode" 2>/dev/null || true)
ok=0
if [[ $secret_mode == 600 ]] &&
	[[ $(cat "$rec/secret-prefix" 2>/dev/null) == amsec_ ]] &&
	grep -q '^version: 1$' "$rec/bootstrap.yaml" &&
	grep -qx '    kind: agent' "$rec/bootstrap.yaml" &&
	grep -q 'secret_file:' "$rec/bootstrap.yaml" &&
	grep -qE '^ *- identity: cats-admin$' "$rec/bootstrap.yaml" &&
	grep -qx 'token-mode 600' <<<"$calls" && grep -qx 'basic-mode 600' <<<"$calls" &&
	[[ $(cat "$rec/basic-id") == cats-admin ]] && grep -q 'cats-refdata.yml' <<<"$calls" &&
	grep -qE '^  - name: cats-scope$' "$rec/bootstrap.yaml" &&
	[[ $(head -c 6 "$rec/token-prefix") == amtok_ ]] &&
	! grep -q 'amsec_' <<<"$calls" && ! grep -q 'amtok_' <<<"$calls" && ! grep -q 'amsec_' <<<"$out"; then
	ok=1
fi
out="secret mode '$secret_mode'"
result "the administrator's secret file and the token file are mode 600; no secret or token is on an argument or in the output" $ok

# 3. The token call carries its credentials in a curl config file, not on argv.
ok=0
curl_k=$(grep -E '^curl .*-K ' <<<"$calls" || true)
if [[ -n $curl_k ]] && ! grep -q -e 'cats-admin' -e 'grant_type' -e 'client_credentials' <<<"$curl_k"; then ok=1; fi
out="$calls"
result "the token request names its credentials in a curl config file, not on the command line" $ok

# 4. A failing phase fails the gate, prints the failing name, still cleans up.
reset_rec
set +e
out=$(STUB_CATS_MODE=fail STUB_REC="$rec" CATS_STUB_FUZZERS="$tmp/fz.known" PATH="$stubs:/usr/bin:/bin" TMPDIR="$tmp" "$bash_bin" "$copy/scripts/cats-gate.sh" 2>&1)
rc=$?
set -e
server_pid=$(cat "$rec/server.pid" 2>/dev/null || true)
ok=0
if [[ $rc -eq 1 && $out == *"cats-gate: 20 run, 14 passed, 4 failed"* && $out == *"FAIL Test 4 [InvalidFields] POST /v1/channels -> 500"* ]] &&
	! alive "$server_pid" && [[ -z $(ls -A "$gate_dir" 2>/dev/null) ]] &&
	grep -q '^db-reset run=rstub0000001' "$rec/calls"; then
	ok=1
fi
result "a failing phase exits 1 with the failing name and the totals; the run is still cleaned up" $ok

# 5. An interrupt removes the temporary directory, stops the server and drops the run.
reset_rec
STUB_REC="$rec" STUB_CATS_MODE=hang CATS_STUB_FUZZERS="$tmp/fz.known" PATH="$stubs:/usr/bin:/bin" TMPDIR="$tmp" "$bash_bin" "$copy/scripts/cats-gate.sh" >"$tmp/term.out" 2>&1 &
gate_pid=$!
for _ in $(seq 1 100); do
	[[ -f $rec/cats-started ]] && break
	sleep 0.1
done
server_pid=$(cat "$rec/server.pid" 2>/dev/null || true)
during_dir=$(ls -A "$gate_dir" 2>/dev/null || true)
kill -TERM "$gate_pid"
set +e
wait "$gate_pid"
rc=$?
set -e
sleep 0.3
ok=0
if [[ -f $rec/cats-started && -n $during_dir && $rc -eq 143 ]] && [[ -n $server_pid ]] && ! alive "$server_pid" &&
	[[ -z $(ls -A "$gate_dir" 2>/dev/null) ]] && grep -q '^db-reset run=rstub0000001' "$rec/calls"; then
	ok=1
fi
out=$(cat "$tmp/term.out")
result "TERM during the fuzz run exits 143, stops the server, removes the temporary directory and drops the run" $ok

# 6. A run directory of a dead gate is swept; one of a live process is kept.
reset_rec
mkdir -p "$gate_dir/run.dead00" "$gate_dir/run.live00"
chmod 700 "$gate_dir" "$gate_dir/run.dead00" "$gate_dir/run.live00"
printf '999999\n' >"$gate_dir/run.dead00/pid"
printf '%s\n' "$$" >"$gate_dir/run.live00/pid"
run_gate
ok=0; [[ $rc -eq 0 && ! -e $gate_dir/run.dead00 && -d $gate_dir/run.live00 ]] && ok=1
rm -rf "$gate_dir/run.live00"
result "a run directory whose gate is dead is swept at the start; a live one is kept" $ok

# 7. An operation the contract does not know stops the run before anything starts.
cp "$copy/api/cats-operations.txt" "$tmp/ops.good"
printf 'noSuchOperation\n' >>"$copy/api/cats-operations.txt"
run_gate
ok=0; [[ $rc -eq 1 && $out == *"noSuchOperation"* && ! -s $rec/calls ]] && ok=1
cp "$tmp/ops.good" "$copy/api/cats-operations.txt"
result "an operation missing from the contract stops the run naming it, before dev-db or any build" $ok

# 7b. A fuzzer name this CATS does not know stops the run naming it.
printf 'NoSuchFuzzer\n' >>"$copy/api/cats-gate-fuzzers.txt"
run_gate
ok=0; [[ $rc -eq 1 && $out == *"NoSuchFuzzer"* && ! -s $rec/calls ]] && ok=1
cp "$tmp/fz.known" "$copy/api/cats-gate-fuzzers.txt"
result "a fuzzer unknown to CATS stops the run naming it, before dev-db or any build" $ok

# 7c. A server that exited while something else answers /livez: no credentials go out.
export STUB_SERVER_MODE=exit
run_gate
unset STUB_SERVER_MODE
ok=0
if [[ $rc -eq 1 && $out == *"stopped"* ]] && ! grep -q '^curl .*-K ' "$rec/calls" &&
	! grep -q '^cats ' "$rec/calls" && grep -q '^db-reset run=rstub0000001' "$rec/calls" &&
	[[ -z $(ls -A "$gate_dir" 2>/dev/null) ]]; then
	ok=1
fi
result "a server that is gone when /livez answers stops the run before the token request, and the run is dropped" $ok

# 7d. A run that cannot be dropped fails the gate even when CATS passed.
export STUB_DB_RESET_FAIL=1
run_gate
unset STUB_DB_RESET_FAIL
ok=0
if [[ $rc -ne 0 && $out == *"cats-gate: 24 run, 24 passed, 0 failed"* && $out == *"could not drop the run rstub0000001"* ]]; then
	ok=1
fi
result "a failed drop of the run makes the gate exit non-zero although CATS passed" $ok

# 8. Arguments are refused (the gate takes none).
run_gate --server http://127.0.0.1:1
ok=0; [[ $rc -eq 2 && ! -s $rec/calls ]] && ok=1
result "an argument is refused" $ok

echo "cats-gate.test: $run run, $passed passed, $failed failed"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
