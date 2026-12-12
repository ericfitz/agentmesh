#!/usr/bin/env bash
# Self-test for the Makefile's selection map: make selected-print (it runs
# nothing) prints the suites a CHANGED list selects. One case per row of the
# reset design's test-selection table. Prints one line per case and a count.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
[[ -f $root/Makefile ]] || { echo "selected-map.test: $root/Makefile not found" >&2; exit 1; }

pass=0
fail=0

# check NAME WANT PATH...: CHANGED is the paths; the printed selection must be WANT.
check() {
	local name=$1 want=$2 out rc=0
	shift 2
	out=$(cd "$root" && make --no-print-directory selected-print "CHANGED=$*" 2>&1) || rc=$?
	if [[ $rc -eq 0 && $out == "$want" ]]; then
		echo "PASS $name"
		pass=$((pass + 1))
	else
		echo "FAIL $name: want '$want', got '$out' (rc=$rc)"
		fail=$((fail + 1))
	fi
}

all="api-test scripts-test store-test"
check "empty change selects nothing" ""
check "docs file" "" docs/x.md
check "markdown anywhere" "" internal/store/README.md
check "LICENSE" "" LICENSE
check ".gitignore" "" .gitignore
check "docs and CLAUDE.md together" "" docs/a.md CLAUDE.md
check "tokens package only" "api-test store-test-tokens" internal/store/tokens/store.go
check "other store path" "api-test store-test" internal/store/dialect/dialect.go
check "tokens and another store path" "api-test store-test" internal/store/tokens/store.go internal/store/dialect/dialect.go
check "dbreset" "store-test" tools/dbreset/main.go
check "adbsetup" "store-test" tools/adbsetup/main.go
check "pgscram" "store-test" tools/pgscram/main.go
check "compose.yaml" "store-test" deploy/compose.yaml
check "dev-db.sh" "scripts-test store-test" scripts/dev-db.sh
check "test-preflight.sh" "scripts-test store-test" scripts/test-preflight.sh
check "middleware" "api-test" internal/middleware/auth.go
check "openapi" "api-test" api/openapi.yaml
check "api package" "api-test" internal/api/x.go
check "httpserver" "api-test" internal/httpserver/x.go
check "problem" "api-test" internal/problem/x.go
check "opmeta" "api-test" internal/opmeta/x.go
check "ratelimit" "api-test" internal/ratelimit/x.go
check "handlers" "api-test" internal/handlers/x.go
check "config" "api-test" internal/config/x.go
check "apitest" "api-test" internal/apitest/x.go
check "cmd" "api-test" cmd/agentmesh-server/main.go
check "go.mod" "api-test store-test" go.mod
check "go.sum" "api-test store-test" go.sum
check "access" "api-test store-test" internal/access/principal.go
check "secret" "api-test store-test" internal/secret/secret.go
check "script" "scripts-test" scripts/dev-up.sh
check "Makefile" "scripts-test store-test" Makefile
check "db-reset.sh" "scripts-test store-test" scripts/db-reset.sh
check "with-keys.sh" "scripts-test store-test" scripts/with-keys.sh
check "Dockerfile" "image" deploy/Dockerfile
check ".dockerignore" "image" .dockerignore
check "a new package" "$all" internal/newpkg/x.go
check "a new tool package" "$all" tools/newtool/main.go
check "a path no row names" "$all" somefile.txt
check "an unnamed path beside a named one" "$all" docs/x.md somefile.txt
check "tokens path beside an unnamed path selects store-test, not store-test-tokens" "$all" internal/store/tokens/store.go somefile.txt
check "a mix of rows" "api-test image scripts-test" scripts/x.sh deploy/Dockerfile internal/api/x.go

# A moved file selects by both its old and its new path (no rename detection).
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git -C "$tmp" init -q
git -C "$tmp" config user.email t@example.invalid
git -C "$tmp" config user.name t
cp "$root/Makefile" "$tmp/Makefile"
mkdir -p "$tmp/internal/store/dialect" "$tmp/docs"
printf 'package dialect\n\n// a file long enough for rename detection to pair it\nvar X = 1\nvar Y = 2\nvar Z = 3\n' >"$tmp/internal/store/dialect/a.go"
git -C "$tmp" add -A
git -C "$tmp" commit -qm base
git -C "$tmp" update-ref refs/remotes/origin/main HEAD
git -C "$tmp" mv internal/store/dialect/a.go docs/moved.md
rc=0
out=$(cd "$tmp" && make --no-print-directory selected-print 2>&1) || rc=$?
if [[ $rc -eq 0 && $out == "api-test store-test" ]]; then
	echo "PASS a file moved out of the store selects by its old path"
	pass=$((pass + 1))
else
	echo "FAIL a file moved out of the store selects by its old path: want 'api-test store-test', got '$out' (rc=$rc)"
	fail=$((fail + 1))
fi

echo "selected-map.test: $pass passed, $fail failed"
[[ $fail -eq 0 ]]
