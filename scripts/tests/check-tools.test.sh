#!/usr/bin/env bash
# Self-test for scripts/check-tools.sh with stub binaries first on PATH.
# Prints one line per case and a count.
set -euo pipefail

script="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/check-tools.sh"
[[ -f $script ]] || { echo "check-tools.test: $script not found" >&2; exit 1; }
bash_bin=$(command -v bash)

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
stubs=$tmp/stubs
mkdir "$stubs"

# stub NAME OUTPUT: a binary NAME that prints OUTPUT whatever its arguments.
stub() {
	printf '#!/bin/sh\ncat <<'"'"'STUB'"'"'\n%s\nSTUB\n' "$2" >"$stubs/$1"
	chmod +x "$stubs/$1"
}
good_stubs() {
	stub vacuum "0.43.0"
	stub golangci-lint "golangci-lint has version 2.14.0 built with go1.27.2 from (unknown)"
	stub shellcheck "ShellCheck - shell script analysis tool
version: 0.12.0"
	stub openssl "OpenSSL 4.1.1 1 Dec 2026 (Library: OpenSSL 4.1.1 1 Dec 2026)"
	stub make "GNU Make 3.81"
	stub docker "Docker Compose version v5.8.1"
	stub oci "3.97.1"
	stub jq "jq-1.8.2"
	stub unzip "UnZip 6.00 of 20 April 2009, by Info-ZIP"
	stub cats "CATS version 15.6.0"
}

run=0 passed=0 failed=0 failed_names=()
out="" rc=0
check() {
	set +e
	out=$(PATH="$stubs:/usr/bin:/bin" "$bash_bin" "$script" "$@" 2>&1)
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

good_stubs
check vacuum golangci-lint shellcheck openssl make compose oci jq unzip cats
ok=0; [[ $rc -eq 0 ]] && ok=1; result "tools at or above their minimums pass" $ok

check vacuum bogus
ok=0; [[ $rc -eq 2 && $out == *"unknown tool 'bogus'"* ]] && ok=1; result "unknown tool name refused" $ok

check
ok=0; [[ $rc -eq 2 && $out == *usage* ]] && ok=1; result "empty tool list refused" $ok

stub vacuum "0.30.0"
check vacuum
ok=0; [[ $rc -eq 1 && $out == *"vacuum: found 0.30.0, minimum 0.36.2"* ]] && ok=1; result "version below the minimum fails naming found and minimum" $ok
good_stubs

stub openssl "LibreSSL 3.3.6"
check openssl
ok=0; [[ $rc -eq 1 && $out == *"$stubs/openssl"*"LibreSSL"* ]] && ok=1; result "LibreSSL refused by name" $ok
good_stubs

stub make "bmake 20240711"
check make
ok=0; [[ $rc -eq 1 && $out == *"make: not GNU Make"* ]] && ok=1; result "non-GNU make refused" $ok
good_stubs

stub golangci-lint "golangci-lint has version 2.14.0 built with go1.26.3 from (unknown)"
check golangci-lint
ok=0; [[ $rc -eq 1 && $out == *"built with Go 1.26.3, minimum 1.27"* ]] && ok=1; result "golangci-lint built with an older Go refused" $ok
good_stubs

stub jq "jq-1.5"
check jq unzip
ok=0; [[ $rc -eq 1 && $out == *"jq: found 1.5, minimum 1.6"* ]] && ok=1; result "jq below the minimum fails naming found and minimum" $ok
good_stubs

stub unzip "UnZip 5.52 of 28 February 2005, by Info-ZIP"
check unzip
ok=0; [[ $rc -eq 1 && $out == *"unzip: found 5.52, minimum 6.0"* ]] && ok=1; result "unzip below the minimum fails naming found and minimum" $ok
good_stubs

stub cats "CATS version 15.0.0"
check cats
ok=0; [[ $rc -eq 1 && $out == *"cats: found 15.0.0, minimum 15.6.0"* ]] && ok=1; result "cats below the minimum fails naming found and minimum" $ok
good_stubs

echo "$run run, $passed passed, $failed failed"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
