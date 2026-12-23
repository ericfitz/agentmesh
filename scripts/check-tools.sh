#!/usr/bin/env bash
# Checks the named tools on PATH against their minimum versions ("X or newer").
# Each make target names only the tools it uses: check-tools.sh TOOL...
set -euo pipefail

failures=0

fail() {
	echo "check-tools: $*" >&2
	failures=$((failures + 1))
}

# version_ge A B: true when dotted version A >= B.
version_ge() {
	local IFS=.
	local -a a b
	read -r -a a <<<"$1"
	read -r -a b <<<"$2"
	local i x y
	for i in 0 1 2; do
		x=${a[i]:-0}
		y=${b[i]:-0}
		if ((10#$x > 10#$y)); then return 0; fi
		if ((10#$x < 10#$y)); then return 1; fi
	done
	return 0
}

# first_version TEXT: the first dotted number in TEXT.
first_version() {
	grep -Eo '[0-9]+\.[0-9]+(\.[0-9]+)?' <<<"$1" | head -n 1 || true
}

# check NAME MINIMUM OUTPUT
check() {
	local name=$1 min=$2 out=$3 found
	found=$(first_version "$out")
	if [[ -z $found ]]; then
		fail "$name: no version found in its output (minimum $min)"
	elif ! version_ge "$found" "$min"; then
		fail "$name: found $found, minimum $min"
	fi
}

have() {
	if command -v "$1" >/dev/null 2>&1; then return 0; fi
	fail "$1: not found on PATH"
	return 1
}

usage() {
	echo "usage: check-tools.sh TOOL... (TOOL is one of: ${known[*]})" >&2
	exit 2
}

known=(vacuum golangci-lint shellcheck compose oci openssl make jq unzip cats)
[[ $# -gt 0 ]] || usage
for t in "$@"; do
	case " ${known[*]} " in
	*" $t "*) ;;
	*)
		echo "check-tools: unknown tool '$t'" >&2
		usage
		;;
	esac
done

for t in "$@"; do
	case $t in
	vacuum)
		if have vacuum; then check vacuum 0.36.2 "$(vacuum version 2>&1)"; fi
		;;
	golangci-lint)
		if have golangci-lint; then
			out=$(golangci-lint version 2>&1)
			check golangci-lint 2.14.0 "$out"
			gover=$(grep -Eo 'built with go[0-9]+\.[0-9]+(\.[0-9]+)?' <<<"$out" | sed 's/built with go//' || true)
			if [[ -z $gover ]]; then
				fail "golangci-lint: Go version it was built with not found (minimum 1.27)"
			elif ! version_ge "$gover" 1.27; then
				fail "golangci-lint: built with Go $gover, minimum 1.27"
			fi
		fi
		;;
	shellcheck)
		if have shellcheck; then check shellcheck 0.10.0 "$(shellcheck --version 2>&1 | grep '^version:')"; fi
		;;
	compose)
		if have docker; then check "docker compose" 2.24 "$(docker compose version 2>&1)"; fi
		;;
	oci)
		if have oci; then check oci 3.50 "$(oci --version 2>&1)"; fi
		;;
	openssl)
		if have openssl; then
			out=$(openssl version 2>&1)
			if [[ $out != "OpenSSL "* ]]; then
				fail "openssl: $(command -v openssl) is not the OpenSSL project's build ($(head -n 1 <<<"$out" | cut -d' ' -f1)); minimum OpenSSL 3.0"
			else
				check openssl 3.0 "$out"
			fi
		fi
		;;
	jq)
		if have jq; then check jq 1.6 "$(jq --version 2>&1)"; fi
		;;
	unzip)
		if have unzip; then check unzip 6.0 "$(unzip -v 2>&1 | head -n 1)"; fi
		;;
	make)
		if have make; then
			out=$(make --version 2>&1 | head -n 1)
			if [[ $out != "GNU Make "* ]]; then
				fail "make: not GNU Make (minimum GNU Make 3.81)"
			else
				check make 3.81 "$out"
			fi
		fi
		;;
	cats)
		if have cats; then
			out=$(cats --version 2>&1)
			check cats 16.0.0 "$(grep -m 1 'CATS version' <<<"$out" || true)"
		fi
		;;
	esac
done

if ((failures > 0)); then
	echo "check-tools: $failures problem(s)" >&2
	exit 1
fi
echo "check-tools: $* meet their minimums"
