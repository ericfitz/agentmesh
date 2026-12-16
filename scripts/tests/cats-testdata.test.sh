#!/usr/bin/env bash
# Self-test for scripts/cats-scrub.sh and for the recorded CATS reports under
# scripts/tests/testdata/cats/: the recorded reports pass the check, a scratch
# copy with one planted value of each kind fails it kind by kind (so the check
# is itself tested), and the scrub turns a raw report holding every kind into
# one that passes. Planted values are assembled here at run time, so this file
# holds no home path of its own for scripts/public-scan.sh to find.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
scrub=$root/scripts/cats-scrub.sh
data=$root/scripts/tests/testdata/cats
[[ -f $scrub ]] || { echo "cats-testdata.test: $scrub not found" >&2; exit 1; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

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

check() {
	set +e
	out=$(bash "$scrub" check "$1" 2>&1)
	rc=$?
	set -e
}

# The recorded reports: three, each with its summary, and clean.
for name in clean error empty; do
	[[ -f $data/$name/cats-summary-report.json ]] && ok=1 || ok=0
	out="missing $data/$name/cats-summary-report.json" rc=-1
	result "recorded report $name exists" "$ok"
done
check "$data"
ok=0; [[ $rc -eq 0 ]] && ok=1
result "the recorded reports hold no secret, assertion, Bearer value or home path" $ok

# Planted values: one kind per scratch copy of the clean report.
pad=$(printf 'A%.0s' $(seq 1 48))
declare -a kinds=(amtok amsec amenr amreg amres client_assertion jws bearer authorization home)
plant() {
	case $1 in
	amtok) printf 'x amtok_%s y' "$pad" ;;
	amsec) printf 'x amsec_%s y' "$pad" ;;
	amenr) printf 'x amenr_%s y' "$pad" ;;
	amreg) printf 'x amreg_%s y' "$pad" ;;
	amres) printf 'x amres_%s y' "$pad" ;;
	client_assertion) printf 'client_assertion=%s&grant_type=x' "$pad" ;;
	jws) printf 'x eyJhbGciOiJFZERTQSJ9.eyJpc3MiOiJ4In0.c2lnbmF0dXJl y' ;;
	bearer) printf 'sent Bearer %s here' "$pad" ;;
	authorization) printf 'Authorization: %s' "$pad" ;;
	home) printf 'at /%s/planted/project' Users ;;
	esac
}
for kind in "${kinds[@]}"; do
	d=$tmp/plant-$kind
	rm -rf "$d"
	cp -R "$data" "$d"
	plant "$kind" >"$d/clean/planted.txt"
	check "$d"
	ok=0
	if [[ $rc -eq 1 && $out == *"planted.txt"* && $out == *"$kind"* && $out != *"$pad"* && $out != *planted/project* ]]; then ok=1; fi
	result "a planted $kind value fails the check, naming the kind and not the value" $ok
done

# A planted value inside a JSON string value of a report file is found too.
d=$tmp/plant-json
cp -R "$data" "$d"
jq --arg v "Bearer $pad" '.planted = $v' "$d/clean/cats-summary-report.json" >"$d/clean/x.json"
mv "$d/clean/x.json" "$d/clean/cats-summary-report.json"
check "$d"
ok=0; [[ $rc -eq 1 && $out == *"bearer"* ]] && ok=1
result "a Bearer value inside a JSON string fails the check" $ok

# The scrub: a raw report holding every kind passes the check afterwards, and
# keeps its JSON valid and its counts.
raw=$tmp/raw
mkdir -p "$raw/run"
host=$(hostname)
home_path=$(printf '/%s/planted' Users)
jq -n --arg pad "$pad" --arg home "$home_path" --arg host "$host" '{
	totalTests: "2", success: "1", warnings: "0", errors: "1", ioErrors: 0, runStatus: "COMPLETED",
	testCases: [
		{id: "Test 1", fuzzer: "HappyPath", result: "success", path: "/v1/info", httpMethod: "get", httpResponseCode: 200,
		 responseBody: ("{\"access_token\":\"amtok_" + $pad + "\",\"token_type\":\"Bearer\"}")},
		{id: "Test 2", fuzzer: "X", result: "error", path: "/oauth/register", httpMethod: "post", httpResponseCode: 500,
		 resultDetails: ("secret amsec_" + $pad + " amreg_" + $pad + " amres_" + $pad + " amenr_" + $pad + " at " + $home + "/p on " + $host)}
	]}' >"$raw/run/cats-summary-report.json"
jq -n --arg pad "$pad" --arg home "$home_path" '{
	contractPath: ($home + "/api/openapi.yaml"),
	request: {headers: [
		{key: "Authorization", value: ("Bearer amtok_" + $pad)},
		{key: "Content-Type", value: "application/x-www-form-urlencoded"}],
	  body: ("grant_type=x&client_assertion_type=urn&client_assertion=eyJhbGciOiJFZERTQSJ9.eyJpc3MiOiJ4In0.c2ln&client_assertion=" + $pad)}
}' >"$raw/run/Test2.json"
check "$raw"
ok=0; [[ $rc -eq 1 ]] && ok=1
result "the raw report fails the check before the scrub" $ok
set +e
out=$(bash "$scrub" scrub "$raw" "$tmp/scrubbed" 2>&1)
rc=$?
set -e
ok=0; [[ $rc -eq 0 ]] && ok=1
result "the scrub succeeds" $ok
check "$tmp/scrubbed"
ok=0; [[ $rc -eq 0 ]] && ok=1
result "the scrubbed report passes the check" $ok
ok=0
if jq -e '.totalTests == "2" and .errors == "1" and (.testCases | length) == 2 and .testCases[1].id == "Test 2"' "$tmp/scrubbed/run/cats-summary-report.json" >/dev/null 2>&1 &&
	jq -e '.request.headers | length == 2' "$tmp/scrubbed/run/Test2.json" >/dev/null 2>&1 &&
	! grep -rqF "$host" "$tmp/scrubbed"; then
	ok=1
fi
out="structure lost or host name kept"
result "the scrub keeps the report's structure and removes the host name" $ok

# The scrub refuses an output directory that exists.
set +e
out=$(bash "$scrub" scrub "$raw" "$tmp/scrubbed" 2>&1)
rc=$?
set -e
ok=0; [[ $rc -ne 0 && $out == *"exists"* ]] && ok=1
result "the scrub refuses an existing output directory" $ok

set +e
out=$(bash "$scrub" bogus "$raw" 2>&1)
rc=$?
set -e
ok=0; [[ $rc -eq 2 ]] && ok=1
result "an unknown mode is refused" $ok

echo "cats-testdata.test: $run run, $passed passed, $failed failed"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
