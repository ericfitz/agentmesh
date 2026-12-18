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

all="api-test cats scripts-test store-test"
check "empty change selects nothing" ""
check "docs file" "" docs/x.md
check "markdown anywhere" "" internal/store/README.md
check "LICENSE" "" LICENSE
check ".gitignore" "" .gitignore
check "docs and CLAUDE.md together" "" docs/a.md CLAUDE.md
# The part 2 store rows (inventory 6.5, Foundation 5): one target per area.
check "tokens package is in the identity area" "api-test cats store-test-identity" internal/store/tokens/store.go
check "identities package" "api-test cats store-test-identity" internal/store/identities/identities.go
check "bootstrap store package" "api-test cats store-test-identity" internal/store/bootstrap/apply.go
check "channels package" "api-test cats store-test-chat" internal/store/channels/channels.go
check "messages package" "api-test cats store-test-chat" internal/store/messages/messages.go
check "delivery package" "api-test cats store-test-delivery" internal/store/delivery/delivery.go
check "idempotency package" "api-test cats store-test-idempotency" internal/store/idempotency/idempotency.go
check "two areas" "api-test cats store-test-chat store-test-delivery" internal/store/channels/a.go internal/store/delivery/b.go
check "an area and a shared store path" "api-test cats store-test" internal/store/channels/a.go internal/store/store.go
check "idrow runs the whole suite" "api-test cats store-test" internal/store/idrow/idrow.go
check "fixture runs the whole suite" "api-test cats store-test" internal/store/fixture/fixture.go
check "schema runs the whole suite" "api-test cats store-test" internal/store/schema/postgres/0002_part2.sql
check "dialect runs the whole suite" "api-test cats store-test" internal/store/dialect/dialect.go
check "ora runs the whole suite" "api-test cats store-test" internal/store/ora/dialect.go
check "pg runs the whole suite" "api-test cats store-test" internal/store/pg/dialect.go
check "applier runs the whole suite" "api-test cats store-test" internal/store/applier/applier.go
check "ports runs the whole suite" "api-test cats store-test" internal/store/ports/ports.go
check "tokens and another store path" "api-test cats store-test" internal/store/tokens/store.go internal/store/dialect/dialect.go
check "handlers area selects api-test and cats" "api-test cats" internal/handlers/chat/handlers.go
check "handlers kit selects api-test and the identity area (it locks rows through idrow)" "api-test cats store-test-identity" internal/handlers/kit/kit.go
check "apitest area selects api-test and cats" "api-test cats" internal/apitest/delivery/main_test.go
check "wire selects api-test and cats" "api-test cats" internal/wire/app.go
check "dbreset" "store-test" tools/dbreset/main.go
check "adbsetup" "store-test" tools/adbsetup/main.go
check "pgscram" "store-test" tools/pgscram/main.go
check "compose.yaml" "store-test" deploy/compose.yaml
check "dev-db.sh" "scripts-test store-test" scripts/dev-db.sh
check "test-preflight.sh" "scripts-test store-test" scripts/test-preflight.sh
check "middleware" "api-test cats" internal/middleware/auth.go
check "openapi" "api-test cats" api/openapi.yaml
check "api package" "api-test cats" internal/api/x.go
check "httpserver" "api-test cats" internal/httpserver/x.go
check "problem" "api-test cats" internal/problem/x.go
check "opmeta" "api-test cats" internal/opmeta/x.go
check "ratelimit" "api-test cats" internal/ratelimit/x.go
check "handlers" "api-test cats" internal/handlers/x.go
check "oauth" "api-test cats" internal/oauth/decode.go
check "config" "api-test cats" internal/config/x.go
check "apitest" "api-test cats" internal/apitest/x.go
check "cmd" "api-test cats" cmd/agentmesh-server/main.go
check "go.mod" "api-test cats store-test" go.mod
check "go.sum" "api-test cats store-test" go.sum
check "bootstrapfile" "api-test cats store-test-identity" internal/bootstrapfile/load.go
check "access" "api-test cats store-test" internal/access/principal.go
check "secret" "api-test cats store-test" internal/secret/secret.go
check "credential" "api-test cats store-test" internal/credential/credential.go
check "cursor" "api-test cats store-test" internal/cursor/cursor.go
check "name" "api-test cats store-test" internal/name/name.go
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
check "a mix of rows" "api-test cats image scripts-test" scripts/x.sh deploy/Dockerfile internal/api/x.go

# Every existing top-level internal/<pkg> directory is classified and must not
# silently fall through to UNNAMED_CHANGED ($all).
for d in "$root"/internal/*/; do
	pkg=${d#"$root/"}
	out=$(cd "$root" && make --no-print-directory selected-print "CHANGED=${pkg}x.go" 2>&1) || true
	if [[ -n $out && $out != "$all" ]]; then
		echo "PASS classified ${pkg%/}"
		pass=$((pass + 1))
	else
		echo "FAIL unclassified ${pkg%/}: got '$out'"
		fail=$((fail + 1))
	fi
done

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
if [[ $rc -eq 0 && $out == "api-test cats store-test" ]]; then
	echo "PASS a file moved out of the store selects by its old path"
	pass=$((pass + 1))
else
	echo "FAIL a file moved out of the store selects by its old path: want 'api-test cats store-test', got '$out' (rc=$rc)"
	fail=$((fail + 1))
fi

# CHECK_BASE (ADR 0005 Decision 22): the changed paths are computed against
# it. A second repository has origin/main at the base commit and origin/part-2
# one commit later, which changed the store; a branch from part-2 that touches
# only internal/handlers/chat/ selects api-test and cats against origin/part-2, and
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
base_case "CHECK_BASE=origin/part-2: only the chat handlers changed" "api-test cats" CHECK_BASE=origin/part-2
base_case "the default base is origin/main: the part-2 store change shows" "api-test cats store-test-chat"
base_case "CHECK_BASE=origin/main names the same base" "api-test cats store-test-chat" CHECK_BASE=origin/main

# The dialect seam selects the whole store suite and the API suite against any base.
mkdir -p "$tmp/internal/store/pg"
printf 'package pg\n\nvar D = 1\n' >"$tmp/internal/store/pg/dialect.go"
git -C "$tmp" add -A
git -C "$tmp" commit -qm "the dialect changes"
base_case "internal/store/pg/dialect.go selects the whole store suite and api-test under origin/part-2" "api-test cats store-test" CHECK_BASE=origin/part-2
base_case "internal/store/pg/dialect.go selects the whole store suite and api-test under origin/main" "api-test cats store-test" CHECK_BASE=origin/main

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

# CATS joins the API row (Task C.10): a handler change runs cats after api-test,
# and cats never reaches the Oracle half (Postgres only).
rc=0
out=$(cd "$root" && make --no-print-directory selected-print-oracle "CHANGED=internal/handlers/chat/handlers.go" 2>&1) || rc=$?
if [[ $rc -eq 0 && -z $out ]]; then
	echo "PASS a handler change selects nothing for the Oracle half (cats is Postgres only)"
	pass=$((pass + 1))
else
	echo "FAIL a handler change selects nothing for the Oracle half: got '$out' (rc=$rc)"
	fail=$((fail + 1))
fi

# #47: the store and API suite recipes never answer from the test cache, so a
# gate log cannot show (cached) packages. make -n api-test only prints the
# dispatch script; its two engine targets print the gotestsum line.
for target in store-test api-test-postgres api-test-oracle; do
	rc=0
	out=$(cd "$root" && make --no-print-directory -n "$target" CHANGED= 2>&1) || rc=$?
	# The recipe is one command over several lines: join them.
	flat=$(tr '\n' ' ' <<<"$out")
	flat=${flat//\\/ }
	if [[ $rc -eq 0 && $flat =~ gotestsum[^\&\;]*\ --\ [^\&\;]*\ -count=1\  ]]; then
		echo "PASS make -n $target passes -count=1 to gotestsum"
		pass=$((pass + 1))
	else
		echo "FAIL make -n $target passes -count=1 to gotestsum: rc=$rc, recipe '$flat'"
		fail=$((fail + 1))
	fi
done

echo "selected-map.test: $pass passed, $fail failed"
[[ $fail -eq 0 ]]
