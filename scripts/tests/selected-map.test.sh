#!/usr/bin/env bash
# Self-test for the Makefile's selection map: make selected-print (it runs
# nothing) prints the suites a CHANGED list selects. One case per row of the
# reset design's test-selection table. Prints one line per case and a count.
set -euo pipefail
# make hands a command-line CHECK_BASE (make check CHECK_BASE=origin/part-2) to
# this test, in the environment and in MAKEFLAGS, which the make runs below would
# read again; each case sets the base it means, so drop all of them.
unset CHECK_BASE MAKEFLAGS MFLAGS MAKEOVERRIDES MAKELEVEL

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
# The part 2 store rows (inventory 6.5, Foundation 5): one target per area.
check "tokens package is in the identity area" "api-test store-test-identity" internal/store/tokens/store.go
check "identities package" "api-test store-test-identity" internal/store/identities/identities.go
check "bootstrap store package" "api-test store-test-identity" internal/store/bootstrap/apply.go
check "channels package" "api-test store-test-chat" internal/store/channels/channels.go
check "messages package" "api-test store-test-chat" internal/store/messages/messages.go
check "delivery package" "api-test store-test-delivery" internal/store/delivery/delivery.go
check "idempotency package" "api-test store-test-idempotency" internal/store/idempotency/idempotency.go
check "two areas" "api-test store-test-chat store-test-delivery" internal/store/channels/a.go internal/store/delivery/b.go
check "an area and a shared store path" "api-test store-test" internal/store/channels/a.go internal/store/store.go
check "idrow runs the whole suite" "api-test store-test" internal/store/idrow/idrow.go
check "fixture runs the whole suite" "api-test store-test" internal/store/fixture/fixture.go
check "schema runs the whole suite" "api-test store-test" internal/store/schema/postgres/0002_part2.sql
check "dialect runs the whole suite" "api-test store-test" internal/store/dialect/dialect.go
check "ora runs the whole suite" "api-test store-test" internal/store/ora/dialect.go
check "pg runs the whole suite" "api-test store-test" internal/store/pg/dialect.go
check "applier runs the whole suite" "api-test store-test" internal/store/applier/applier.go
check "ports runs the whole suite" "api-test store-test" internal/store/ports/ports.go
check "tokens and another store path" "api-test store-test" internal/store/tokens/store.go internal/store/dialect/dialect.go
check "handlers area selects api-test only" "api-test" internal/handlers/chat/handlers.go
check "handlers kit selects api-test and the identity area (it locks rows through idrow)" "api-test store-test-identity" internal/handlers/kit/kit.go
check "apitest area selects api-test only" "api-test" internal/apitest/delivery/main_test.go
check "wire selects api-test only" "api-test" internal/wire/app.go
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
check "tokens path beside an unnamed path selects store-test, not an area target" "$all" internal/store/tokens/store.go somefile.txt
check "a mix of rows" "api-test image scripts-test" scripts/x.sh deploy/Dockerfile internal/api/x.go

# A moved file selects by both its old and its new path (no rename detection).
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git -C "$tmp" init -q
git -C "$tmp" config user.email t@example.invalid
git -C "$tmp" config user.name t
cp "$root/Makefile" "$tmp/Makefile"
mkdir -p "$tmp/scripts" "$tmp/internal/store/dialect" "$tmp/docs"
cp "$root/scripts/check-base.sh" "$tmp/scripts/check-base.sh"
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

# CHECK_BASE (ADR 0005 Decision 22): the changed paths are computed against
# it. A second repository has origin/main at the base commit and origin/part-2
# one commit later, which changed the store; a branch from part-2 that touches
# only internal/handlers/chat/ selects api-test alone against origin/part-2, and
# the store change as well against origin/main.
rm -rf "$tmp"
tmp=$(mktemp -d)
git -C "$tmp" init -q
git -C "$tmp" config user.email t@example.invalid
git -C "$tmp" config user.name t
mkdir -p "$tmp/scripts" "$tmp/internal/store/channels" "$tmp/internal/handlers/chat"
cp "$root/Makefile" "$tmp/Makefile"
cp "$root/scripts/check-base.sh" "$tmp/scripts/check-base.sh"
printf 'package channels\n' >"$tmp/internal/store/channels/a.go"
git -C "$tmp" add -A
git -C "$tmp" commit -qm base
git -C "$tmp" update-ref refs/remotes/origin/main HEAD
printf 'package channels\n\nvar A = 1\n' >"$tmp/internal/store/channels/a.go"
git -C "$tmp" commit -qam "part-2 changes the store"
git -C "$tmp" update-ref refs/remotes/origin/part-2 HEAD
printf 'package chat\n' >"$tmp/internal/handlers/chat/handlers.go"
git -C "$tmp" add -A
git -C "$tmp" commit -qm "task branch"

# base_case NAME WANT [VAR=value ...]: selected-print in the second repository.
base_case() {
	local name=$1 want=$2 out rc=0
	shift 2
	out=$(cd "$tmp" && make --no-print-directory selected-print "$@" 2>/dev/null) || rc=$?
	if [[ $rc -eq 0 && $out == "$want" ]]; then
		echo "PASS $name"
		pass=$((pass + 1))
	else
		echo "FAIL $name: want '$want', got '$out' (rc=$rc)"
		fail=$((fail + 1))
	fi
}
base_case "CHECK_BASE=origin/part-2: only the chat handlers changed" "api-test" CHECK_BASE=origin/part-2
base_case "the default base is origin/main: the part-2 store change shows" "api-test store-test-chat"
base_case "CHECK_BASE=origin/main names the same base" "api-test store-test-chat" CHECK_BASE=origin/main

# The dialect seam selects the whole store suite and the API suite against any base.
mkdir -p "$tmp/internal/store/pg"
printf 'package pg\n\nvar D = 1\n' >"$tmp/internal/store/pg/dialect.go"
git -C "$tmp" add -A
git -C "$tmp" commit -qm "the dialect changes"
base_case "internal/store/pg/dialect.go selects the whole store suite and api-test under origin/part-2" "api-test store-test" CHECK_BASE=origin/part-2
base_case "internal/store/pg/dialect.go selects the whole store suite and api-test under origin/main" "api-test store-test" CHECK_BASE=origin/main

# An unknown base is an error naming it, with no suite list (never "nothing changed").
rc=0
out=$(cd "$tmp" && make --no-print-directory selected-print CHECK_BASE=origin/no-such-branch 2>"$tmp/err.txt") || rc=$?
err=$(cat "$tmp/err.txt")
if [[ $rc -ne 0 && -z $out && $err == *origin/no-such-branch* ]]; then
	echo "PASS an unknown CHECK_BASE fails naming it and prints no suite"
	pass=$((pass + 1))
else
	echo "FAIL an unknown CHECK_BASE: rc=$rc, stdout '$out', stderr '$err'"
	fail=$((fail + 1))
fi

# A base with shell or make syntax is refused as data and nothing it names runs.
# shellcheck disable=SC2016 # the make syntax is the point: it must not expand
for evil in 'origin/main; touch pwned' '$(shell touch pwned)' "origin/main' ; touch pwned ; echo '" '-x' 'origin/main..HEAD'; do
	rc=0
	out=$(cd "$tmp" && make --no-print-directory selected-print "CHECK_BASE=$evil" 2>&1) || rc=$?
	if [[ $rc -ne 0 && ! -e $tmp/pwned && $out != *"api-test"* ]]; then
		echo "PASS CHECK_BASE '$evil' is refused and runs nothing"
		pass=$((pass + 1))
	else
		echo "FAIL CHECK_BASE '$evil': rc=$rc, output '$out'"
		fail=$((fail + 1))
	fi
done

# The Makefile's API_PKGS default and override.
if grep -q '^API_PKGS ?= ./internal/apitest/... ./cmd/...$' "$root/Makefile"; then
	echo "PASS API_PKGS defaults to the apitest packages and cmd"
	pass=$((pass + 1))
else
	echo "FAIL API_PKGS default"
	fail=$((fail + 1))
fi

echo "selected-map.test: $pass passed, $fail failed"
[[ $fail -eq 0 ]]
