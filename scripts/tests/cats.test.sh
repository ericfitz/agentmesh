#!/usr/bin/env bash
# Hermetic self-test for scripts/cats.sh using stub cats and curl binaries in a
# temporary repository copy. Prints one line per case and a summary count.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
for f in scripts/cats.sh scripts/check-tools.sh scripts/lib/filestat.sh api/cats.properties api/openapi.yaml; do
	[[ -f $root/$f ]] || { echo "cats.test: $root/$f not found" >&2; exit 1; }
done
bash_bin=$(command -v bash)
jq_bin=$(command -v jq)

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# Disposable repo layout so tests never write into the real .local/.
copy=$tmp/repo
mkdir -p "$copy/scripts/lib" "$copy/api"
cp "$root/scripts/cats.sh" "$copy/scripts/cats.sh"
cp "$root/scripts/check-tools.sh" "$copy/scripts/check-tools.sh"
cp "$root/scripts/lib/filestat.sh" "$copy/scripts/lib/filestat.sh"
cp "$root/api/cats.properties" "$copy/api/cats.properties"
printf 'openapi: 3.1.0\n' >"$copy/api/openapi.yaml"
chmod +x "$copy/scripts/cats.sh" "$copy/scripts/check-tools.sh"

stubs=$tmp/stubs
mkdir -p "$stubs"
ln -s "$jq_bin" "$stubs/jq"

# Default curl stub: records argv if STUB_CURL_ARGV is set, succeeds unless CURL_FAIL=1.
cat >"$stubs/curl" <<'EOF'
#!/bin/sh
if [ -n "${STUB_CURL_ARGV:-}" ]; then
	printf '%s\n' "$@" >"$STUB_CURL_ARGV"
fi
if [ "${CURL_FAIL:-0}" = 1 ]; then exit 7; fi
exit 0
EOF
chmod +x "$stubs/curl"

# Default cats stub: prints version on --version, records argv/headers, and
# writes cats-summary-report.json controlled by STUB_CATS_MODE.
cat >"$stubs/cats" <<'EOF'
#!/bin/sh
set -eu
for a in "$@"; do
	if [ "$a" = "--version" ]; then
		echo "CATS version 15.6.0"
		exit 0
	fi
done
if [ -n "${STUB_ARGV_FILE:-}" ]; then
	printf '%s\n' "$@" >"$STUB_ARGV_FILE"
fi
out_dir=""
hdr_file=""
prev=""
for a in "$@"; do
	if [ "$prev" = "--output" ]; then out_dir=$a; prev=""; continue; fi
	case $a in
	--output) prev="--output" ;;
	--output=*) out_dir=${a#--output=} ;;
	--headers=*) hdr_file=${a#--headers=} ;;
	--refData=*)
		ref_file=${a#--refData=}
		if [ ! -f "$ref_file" ]; then
			echo "missing refData: $ref_file" >&2
			exit 4
		fi
		;;
	esac
done
if [ -n "$hdr_file" ] && [ -n "${STUB_HDR_RECORD:-}" ]; then
	printf '%s\n' "$hdr_file" >"$STUB_HDR_RECORD"
	if [ -f "$hdr_file" ]; then
		ls -ld "$hdr_file" >"${STUB_HDR_RECORD}.ls"
	fi
fi
if [ "${STUB_CATS_MODE:-pass}" = "signal" ]; then
	kill -TERM "$PPID"
	sleep 10
	exit 0
fi
if [ "${STUB_CATS_MODE:-pass}" = "ignore_term" ]; then
	trap '' TERM
	kill -TERM "$PPID"
	exec sleep 30
fi
if [ "${STUB_CATS_MODE:-pass}" = "quit" ]; then
	kill -QUIT "$PPID"
	sleep 10
	exit 0
fi
# Simulate CATS writing replay.env.example into its current working directory.
printf 'Authorization=Bearer REDACTED\n' >replay.env.example
if [ "${STUB_CATS_MODE:-pass}" = "noreport" ]; then
	echo "cats internal boom"
	exit 2
fi
mkdir -p "$out_dir"
if [ "${STUB_CATS_MODE:-pass}" = "fail" ]; then
	cat >"$out_dir/cats-summary-report.json" <<'JSON'
{
  "totalTests": 10,
  "success": 7,
  "warnings": 1,
  "errors": 2,
  "testCases": [
    {"id": "Test 1", "fuzzer": "HappyPath", "httpMethod": "get", "path": "/v1/info", "result": "success", "httpResponseCode": 200, "responseBody": "SECRET_BODY_OK"},
    {"id": "Test 4", "fuzzer": "InvalidFields", "httpMethod": "post", "path": "/v1/channels", "result": "error", "httpResponseCode": 500, "resultReason": "Unexpected response code", "responseBody": "SECRET_BODY_LEAK"},
    {"id": "Test 9", "fuzzer": "BypassAuth", "httpMethod": "get", "path": "/v1/whoami", "result": "error", "httpResponseCode": 200, "resultReason": "Auth bypassed", "responseBody": "SECRET_BODY_LEAK_2"}
  ]
}
JSON
	exit 1
fi
cat >"$out_dir/cats-summary-report.json" <<'JSON'
{
  "totalTests": 12,
  "success": 12,
  "warnings": 0,
  "errors": 0,
  "testCases": []
}
JSON
exit 0
EOF
chmod +x "$stubs/cats"

run=0 passed=0 failed=0 failed_names=()
out="" rc=0
run_cats() {
	set +e
	out=$(env -u CATS_SERVER -u CATS_OPERATIONS -u CATS_PATHS -u CATS_TOKEN_FILE -u CATS_REF_DATA -u CATS_PROFILE -u CATS_MAX_RPM \
		PATH="$stubs:/usr/bin:/bin" TMPDIR="$tmp" "$bash_bin" "$copy/scripts/cats.sh" "$@" 2>&1)
	rc=$?
	set -e
}

result() {
	run=$((run + 1))
	if (($2)); then
		passed=$((passed + 1)); echo "PASS $1"
	else
		failed=$((failed + 1)); failed_names+=("$1"); echo "FAIL $1 (exit $rc): $out"
	fi
}

# 1. Missing --server refused (exit 2).
run_cats
ok=0; [[ $rc -eq 2 && $out == *"--server is required"* ]] && ok=1
result "missing --server refused" $ok

# 2. Unknown flag refused (exit 2).
run_cats --server http://127.0.0.1:8420 --bogus
ok=0; [[ $rc -eq 2 && $out == *"unknown argument '--bogus'"* ]] && ok=1
result "unknown flag refused" $ok

# 3. Non-loopback / localhost / non-HTTP / extra-path server URLs refused.
for bad in \
	"http://example.com:8420" \
	"http://localhost:8420" \
	"http://10.0.0.1:8420" \
	"https://127.0.0.1:8421" \
	"http://user@127.0.0.1:8420" \
	"http://127.0.0.1:8420/v1" \
	"http://127.0.0.1:0" \
	"http://127.0.0.1:70000"; do
	run_cats --server "$bad"
	ok=0; [[ $rc -eq 2 ]] && ok=1
	result "bad server URL refused: $bad" $ok
done

# 4. --operations and --paths mutually exclusive.
run_cats --server http://127.0.0.1:8420 --operations getLiveness --paths /livez
ok=0; [[ $rc -eq 2 && $out == *"mutually exclusive"* ]] && ok=1
result "--operations and --paths mutually exclusive" $ok

# 5. Invalid operationId, invalid path, invalid profile, invalid max-rpm refused.
run_cats --server http://127.0.0.1:8420 --operations "getLiveness;rm"
ok=0; [[ $rc -eq 2 && $out == *"invalid operationId"* ]] && ok=1
result "invalid operationId refused" $ok

run_cats --server http://127.0.0.1:8420 --operations "getLiveness,"
ok=0; [[ $rc -eq 2 && $out == *"empty entries"* ]] && ok=1
result "trailing comma in --operations refused" $ok

run_cats --server http://127.0.0.1:8420 --operations $'getLiveness\nbogus'
ok=0; [[ $rc -eq 2 && $out == *"newlines"* ]] && ok=1
result "newline in --operations refused" $ok

run_cats --server http://127.0.0.1:8420 --paths $'/livez\n/../../secret'
ok=0; [[ $rc -eq 2 && $out == *"newlines"* ]] && ok=1
result "newline in --paths refused" $ok

run_cats --server http://127.0.0.1:8420 --operations ""
ok=0; [[ $rc -eq 2 && $out == *"must not be empty"* ]] && ok=1
result "empty --operations refused" $ok

run_cats --server http://127.0.0.1:8420 --token-file ""
ok=0; [[ $rc -eq 2 && $out == *"must not be empty"* ]] && ok=1
result "empty --token-file refused" $ok

run_cats --server http://127.0.0.1:8420 --paths "/v1/../secret"
ok=0; [[ $rc -eq 2 && $out == *"invalid path"* ]] && ok=1
result "path traversal refused" $ok

run_cats --server http://127.0.0.1:8420 --profile bogus
ok=0; [[ $rc -eq 2 && $out == *"invalid --profile"* ]] && ok=1
result "invalid profile refused" $ok

run_cats --server http://127.0.0.1:8420 --max-rpm 99999
ok=0; [[ $rc -eq 2 && $out == *"--max-rpm"* ]] && ok=1
result "out-of-range --max-rpm refused" $ok

# 6. Unreachable server fails fast naming /livez.
set +e
out=$(CURL_FAIL=1 PATH="$stubs:/usr/bin:/bin" TMPDIR="$tmp" "$bash_bin" "$copy/scripts/cats.sh" --server http://127.0.0.1:8420 2>&1)
rc=$?
set -e
ok=0; [[ $rc -eq 1 && $out == *"/livez"* ]] && ok=1
result "unreachable server fails fast naming /livez" $ok

# 7. Token file checks: symlink and loose mode refused.
tok_good=$tmp/tok.good
printf 'amtok_SENTINEL_TOKEN_991122\n' >"$tok_good"
chmod 600 "$tok_good"

tok_loose=$tmp/tok.loose
cp "$tok_good" "$tok_loose"
chmod 644 "$tok_loose"
run_cats --server http://127.0.0.1:8420 --token-file "$tok_loose"
ok=0; [[ $rc -eq 1 && $out == *"mode"* ]] && ok=1
result "group/world-readable token file refused" $ok

tok_link=$tmp/tok.link
ln -s "$tok_good" "$tok_link"
run_cats --server http://127.0.0.1:8420 --token-file "$tok_link"
ok=0; [[ $rc -eq 1 && $out == *"symlink"* ]] && ok=1
result "symlinked token file refused" $ok

# 8. Happy pass with valid 0600 token file: flags present, curl -q first,
# replay.env.example kept inside .local/, stale .hdr.* swept, token off argv/output.
mkdir -p "$copy/.local/test-out/cats"
chmod 700 "$copy/.local" "$copy/.local/test-out" "$copy/.local/test-out/cats"
mkdir -m 700 "$copy/.local/test-out/cats/.hdr.stale1"
printf '999999\n' >"$copy/.local/test-out/cats/.hdr.stale1/pid"
printf 'stale\n' >"$copy/.local/test-out/cats/.hdr.stale1/headers.yaml"
mkdir -m 700 "$copy/.local/test-out/cats/.hdr.nopid"
printf 'stale\n' >"$copy/.local/test-out/cats/.hdr.nopid/headers.yaml"
mkdir -m 700 "$copy/.local/test-out/cats/.hdr-stage.dead1"
printf '999999\n' >"$copy/.local/test-out/cats/.hdr-stage.dead1/pid"
mkdir -m 700 "$copy/.local/test-out/cats/.hdr-stage.fresh1"

argv_file=$tmp/argv.txt
curl_argv=$tmp/curl-argv.txt
hdr_record=$tmp/hdr.txt
set +e
out=$(STUB_ARGV_FILE="$argv_file" STUB_CURL_ARGV="$curl_argv" STUB_HDR_RECORD="$hdr_record" PATH="$stubs:/usr/bin:/bin" TMPDIR="$tmp" \
	"$bash_bin" "$copy/scripts/cats.sh" --server http://127.0.0.1:8420 --operations getLiveness,getInfo --token-file "$tok_good" 2>&1)
rc=$?
set -e
hdr_path=$(cat "$hdr_record" 2>/dev/null || true)
curl_first=$(head -n 1 "$curl_argv" 2>/dev/null || true)
ok=0
if [[ $rc -eq 0 && $out == *"12 run, 12 passed, 0 warnings, 0 errors"* ]] &&
	[[ $out != *"SENTINEL_TOKEN"* ]] &&
	[[ $curl_first == "-q" ]] &&
	! grep -q "SENTINEL_TOKEN" "$argv_file" &&
	! grep -q -- "--showSecrets" "$argv_file" &&
	grep -qx -- "--noEnvFile" "$argv_file" &&
	grep -qx -- "--no-checkUpdate" "$argv_file" &&
	grep -qx -- "--no-color" "$argv_file" &&
	grep -q -- "--operationIds=getLiveness,getInfo" "$argv_file" &&
	[[ ! -e "$copy/replay.env.example" ]] &&
	[[ ! -e "$copy/.local/test-out/cats/.hdr.stale1" ]] &&
	[[ ! -e "$copy/.local/test-out/cats/.hdr.nopid" ]] &&
	[[ ! -e "$copy/.local/test-out/cats/.hdr-stage.dead1" ]] &&
	[[ -d "$copy/.local/test-out/cats/.hdr-stage.fresh1" ]] &&
	[[ -n $hdr_path && ! -e $hdr_path && ! -e "$(dirname "$hdr_path")" ]]; then
	ok=1
fi
rmdir "$copy/.local/test-out/cats/.hdr-stage.fresh1" 2>/dev/null || true
result "passing run passes safety flags, curl -q, isolates replay.env.example, sweeps stale .hdr.* and dead .hdr-stage.*, keeps fresh .hdr-stage.*, cleans headers dir" $ok

# 9. Failing run prints failing test names without leaking response bodies and exits 1.
set +e
out=$(STUB_CATS_MODE=fail PATH="$stubs:/usr/bin:/bin" TMPDIR="$tmp" \
	"$bash_bin" "$copy/scripts/cats.sh" --server http://127.0.0.1:8420 --paths /v1/channels,/v1/whoami 2>&1)
rc=$?
set -e
ok=0
if [[ $rc -eq 1 && $out == *"10 run, 7 passed, 1 warnings, 2 errors"* ]] &&
	[[ $out == *"Test 4 [InvalidFields] POST /v1/channels -> 500"* ]] &&
	[[ $out == *"Test 9 [BypassAuth] GET /v1/whoami -> 200"* ]] &&
	[[ $out != *"SECRET_BODY_LEAK"* ]]; then
	ok=1
fi
result "failing run prints summary and failing cases without response bodies" $ok

# 10. Missing summary report fails naming cats.log.
set +e
out=$(STUB_CATS_MODE=noreport PATH="$stubs:/usr/bin:/bin" TMPDIR="$tmp" \
	"$bash_bin" "$copy/scripts/cats.sh" --server "http://[::1]:8420" 2>&1)
rc=$?
set -e
ok=0; [[ $rc -eq 1 && $out == *"cats.log"* && $out != *"cats internal boom"* ]] && ok=1
result "missing summary report exits 1 naming cats.log without dumping log" $ok

# 11. TERM signal interrupts background cats immediately and removes headers dir.
hdr_sig=$tmp/hdr-sig.txt
begun=$(date +%s)
set +e
out=$(STUB_CATS_MODE=signal STUB_HDR_RECORD="$hdr_sig" PATH="$stubs:/usr/bin:/bin" TMPDIR="$tmp" \
	"$bash_bin" "$copy/scripts/cats.sh" --server http://127.0.0.1:8420 --token-file "$tok_good" 2>&1)
rc=$?
set -e
elapsed=$(( $(date +%s) - begun ))
hdr_sig_path=$(cat "$hdr_sig" 2>/dev/null || true)
ok=0
if [[ $rc -eq 143 && $elapsed -lt 5 && -n $hdr_sig_path && ! -e $hdr_sig_path && ! -e "$(dirname "$hdr_sig_path")" ]]; then
	ok=1
fi
result "TERM stops background cats promptly (<5s) and removes temporary headers directory" $ok

# 11b. QUIT exits 131 and removes temporary headers directory.
hdr_quit=$tmp/hdr-quit.txt
set +e
out=$(STUB_CATS_MODE=quit STUB_HDR_RECORD="$hdr_quit" PATH="$stubs:/usr/bin:/bin" TMPDIR="$tmp" \
	"$bash_bin" "$copy/scripts/cats.sh" --server http://127.0.0.1:8420 --token-file "$tok_good" 2>&1)
rc=$?
set -e
hdr_quit_path=$(cat "$hdr_quit" 2>/dev/null || true)
ok=0
if [[ $rc -eq 131 && -n $hdr_quit_path && ! -e $hdr_quit_path && ! -e "$(dirname "$hdr_quit_path")" ]]; then
	ok=1
fi
result "QUIT exits 131 and removes temporary headers directory" $ok

# 11c. cats ignoring TERM is escalated to KILL within bounded wait, and headers dir is removed.
hdr_ign=$tmp/hdr-ign.txt
begun=$(date +%s)
set +e
out=$(STUB_CATS_MODE=ignore_term STUB_HDR_RECORD="$hdr_ign" PATH="$stubs:/usr/bin:/bin" TMPDIR="$tmp" \
	"$bash_bin" "$copy/scripts/cats.sh" --server http://127.0.0.1:8420 --token-file "$tok_good" 2>&1)
rc=$?
set -e
elapsed=$(( $(date +%s) - begun ))
hdr_ign_path=$(cat "$hdr_ign" 2>/dev/null || true)
ok=0
if [[ $rc -eq 143 && $elapsed -lt 8 && -n $hdr_ign_path && ! -e $hdr_ign_path && ! -e "$(dirname "$hdr_ign_path")" ]]; then
	ok=1
fi
result "cats ignoring TERM is escalated to KILL and headers dir removed" $ok

# 12. Relative --ref-data is resolved to an absolute path readable from cats's run cwd.
ref_dir=$tmp/rel-caller
mkdir -p "$ref_dir"
printf 'all:\n  channel_id: 1\n' >"$ref_dir/ref.yaml"
argv_rel=$tmp/argv-rel.txt
set +e
out=$(cd "$ref_dir" && STUB_ARGV_FILE="$argv_rel" PATH="$stubs:/usr/bin:/bin" TMPDIR="$tmp" \
	"$bash_bin" "$copy/scripts/cats.sh" --server http://127.0.0.1:8420 --ref-data ref.yaml 2>&1)
rc=$?
set -e
ok=0
if [[ $rc -eq 0 ]] && grep -qE -- "^--refData=/.*ref\.yaml$" "$argv_rel"; then
	ok=1
fi
result "relative --ref-data resolved to absolute path and readable from run cwd" $ok

# 13. Symlinked .local/test-out/cats refused.
rm -rf "$copy/.local/test-out/cats"
mkdir -p "$copy/.local/test-out" "$tmp/target"
ln -s "$tmp/target" "$copy/.local/test-out/cats"
run_cats --server http://127.0.0.1:8420
ok=0; [[ $rc -eq 1 && $out == *"symlink"* ]] && ok=1
result "symlinked report parent refused" $ok

echo "cats.test: $run run, $passed passed, $failed failed"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
