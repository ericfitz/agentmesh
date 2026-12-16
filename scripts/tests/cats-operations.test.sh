#!/usr/bin/env bash
# Self-test: api/cats-operations.txt lists every operation the server
# implements (handlers.Implemented). Runs tools/catsrun's
# TestOperationsFileCoversImplemented against the real file (must pass) and
# against a copy that lacks one implemented operation (must fail naming it).
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$root"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

run=0 passed=0 failed=0
result() {
	run=$((run + 1))
	if (($2)); then passed=$((passed + 1)); echo "PASS $1"; else failed=$((failed + 1)); echo "FAIL $1"; fi
}
t() { go test -count=1 -run '^TestOperationsFileCoversImplemented$' ./tools/catsrun/ 2>&1; }

ok=0
if t >"$tmp/real.out"; then ok=1; fi
result "the real api/cats-operations.txt covers every implemented operation" $ok
((ok)) || cat "$tmp/real.out"

# A copy without getLiveness (always implemented) must fail and name it.
grep -vx 'getLiveness' "$root/api/cats-operations.txt" >"$tmp/missing.txt"
ok=0
if ! CATS_OPERATIONS_FILE="$tmp/missing.txt" t >"$tmp/bad.out" && grep -q 'lacks implemented operation(s): .*getLiveness' "$tmp/bad.out"; then ok=1; fi
result "a file that lacks an implemented operation fails the test, naming it" $ok
((ok)) || cat "$tmp/bad.out"

echo "cats-operations.test: $run run, $passed passed, $failed failed"
((failed == 0))
