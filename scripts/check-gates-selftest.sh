#!/usr/bin/env bash
# check-gates-selftest.sh [COMMIT | --anchors-only]: self-test of the gate harness (Definition of Done C): one
# real mutation per check, applied in a throwaway worktree of COMMIT (default HEAD), with the exact expected
# FAIL/ok vector asserted for scripts/check-gates.sh, plus proofs that
# scripts/ci-gate-negative.sh and scripts/ci-sim.sh fire.
#
# It tests COMMIT, not the working tree: commit changes to scripts/, the Makefile
# or internal/dbtest before running it. The main tree is never written. Every
# block runs even after a failure so one run reports every broken check.
# Overlapping runs are unsupported (fixed container name and port in block 6);
# a killed run leaves a worktree under $TMPDIR and maybe one container:
# `git worktree prune` and `docker rm -f agentmesh-ci-sim-selftest` clear them.
#
# --anchors-only (issue #87; part of make verify as anchors-check, seconds): checks the working tree
# instead of a commit and runs nothing. The worktree is a snapshot of the working tree's tracked
# content (git stash create), and only the blocks that call a covered helper run. Each covered helper
# (anchor_once) counts the whole-string occurrences of its anchor text in the snapshot and records a
# problem when the count is not 1, then returns before it writes or tests anything; the probe helpers
# (deps_probe, m7_probe, m7_probe_rules, m7_stub_pkg) return at once, and every other command of those
# blocks sits behind `if ! anchors_only`. Covered: mutate_block (so inproc_mutation_block),
# mutate_auth_block, mutate_replicas_block, mutate_file (so mutate_lint_block), mutate_unit_block,
# mutate_lint_multi, mutate_pen, sites_probe, mutate_rm_block (the anchor is the file) and
# mutate_spec_block (the scope line, then the text in its span: one anchor). Not covered, and marked
# `uncovered` in the block list at the end (they mutate with sed or awk directly, or only add probe
# files, so they have no anchor text that must be unique): block_skip_in_wiring,
# block_gen_edited, block_gen_stray, block_gen_spec_edited, block_ci_gate_negative, block_ci_sim,
# block_search_postgres_phrase and block_search_sqlite_prefix (the sed mutations of
# search_mutation_block), block_inproc_crosses_the_wire, block_deps_rule_fires,
# block_transport_check_fires, block_m5_deps_rule_fires, block_m6_exit_script_fires,
# block_m8_exit_script_fires, block_tui_hint_mutation, block_slackbridge_catchup_before_drain,
# block_m10_deps_rule_fires and block_m11_deps_rule_fires. The output ends with `check-gates-selftest: anchors OK (N checked)` (exit 0) or
# `check-gates-selftest: anchors FAILED (N checked)` (exit 1, one `selftest: FAIL` line per bad anchor).
# Two runs at once use two temporary directories; a killed run leaves a worktree that
# `git worktree prune` clears.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
usage="usage: check-gates-selftest.sh [COMMIT | --anchors-only]"
ANCHORS_ONLY=0
if [ "${1:-}" = --anchors-only ]; then
	[ $# -eq 1 ] || { echo "$usage" >&2; exit 2; }
	ANCHORS_ONLY=1
	COMMIT=HEAD
else
	[ $# -le 1 ] || { echo "$usage" >&2; exit 2; }
	COMMIT=${1:-HEAD}
fi
git -C "$ROOT" rev-parse --verify "$COMMIT^{commit}" >/dev/null 2>&1 || { echo "check-gates-selftest: '$COMMIT' is not a commit" >&2; exit 2; }
# A SIGTERM, SIGINT, SIGHUP or SIGALRM must reach the foreground children too (issue #72): bash defers a
# trap while a foreground command runs, so a signalled run would otherwise orphan a go test child and exit
# only after it. SIGALRM is the 5400 s bound of scripts/pre-push.sh (perl alarm), which signals this outer
# process only. The outer process runs the real script as CHECK_GATES_SELFTEST_INNER=1 in the background
# and, on a signal, tells the inner process to exit (its EXIT trap cleans up), terminates the inner
# process's descendants (listed again while it waits, because the inner script may start a child between
# the first listing and the TERM) and waits up to 30 s for the inner cleanup before killing what is left.
# The inner script's own INT trap never fires (a background job of a non-interactive bash starts with
# SIGINT ignored); the outer process always sends TERM. scripts/check-gates-signal-selftest.sh proves it.
descendants() { # descendants PID: every descendant PID, deepest first
	local c
	for c in $(pgrep -P "$1" 2>/dev/null || true); do
		descendants "$c"
		echo "$c"
	done
}
if [ -z "${CHECK_GATES_SELFTEST_INNER:-}" ]; then
	CHECK_GATES_SELFTEST_INNER=1 bash "${BASH_SOURCE[0]}" "$@" &
	inner=$!
	# shellcheck disable=SC2329 # invoked through the traps below
	stop_inner() { # stop_inner EXIT_CODE
		local p n=0
		trap '' TERM INT ALRM HUP
		kill -TERM "$inner" 2>/dev/null || true
		while kill -0 "$inner" 2>/dev/null; do
			for p in $(descendants "$inner"); do kill -TERM "$p" 2>/dev/null || true; done
			n=$((n + 1))
			if [ "$n" -gt 300 ]; then # 30 s: a child that ignores TERM
				for p in $(descendants "$inner") "$inner"; do kill -KILL "$p" 2>/dev/null || true; done
				break
			fi
			sleep 0.1
		done
		wait "$inner" 2>/dev/null || true
		exit "$1"
	}
	trap 'stop_inner 143' TERM
	trap 'stop_inner 130' INT
	trap 'stop_inner 129' HUP
	trap 'stop_inner 142' ALRM
	rc=0
	wait "$inner" || rc=$?
	exit "$rc"
fi
SIM_NAME=agentmesh-ci-sim-selftest
SIM_PORT=5434
BAD_DSN='postgres://agentmesh:agentmesh@127.0.0.1:1/agentmesh?sslmode=disable&connect_timeout=2'
CHECKS=(postgres-unreachable-fails unit-tests-exclude-conformance no-skip-in-test-wiring generator-reacts-to-schema postgres-no-docker-fails transport-env-rejects-unknown)

tmp="$(mktemp -d)"
wt="$tmp/wt"
anchors_only() { [ "$ANCHORS_ONLY" -eq 1 ]; }
cleanup() {
	git -C "$ROOT" worktree remove --force "$wt" >/dev/null 2>&1 || true
	git -C "$ROOT" worktree prune
	# a full run may own the container: the anchor-only mode never calls docker
	if ! anchors_only; then docker rm -f "$SIM_NAME" >/dev/null 2>&1 || true; fi
	rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 143' TERM
trap 'exit 130' INT # never fires in the background inner run (SIGINT is ignored at entry); kept for a direct run
trap 'exit 129' HUP
trap 'exit 142' ALRM

if anchors_only; then
	snap=$(git -C "$ROOT" -c user.name=selftest -c user.email=selftest@localhost stash create)
	git -C "$ROOT" worktree add -q --detach "$wt" "${snap:-HEAD}" >/dev/null
else
	git -C "$ROOT" worktree add --detach "$wt" "$COMMIT" >/dev/null
fi

bad=0
block_ok=1
status=0

# problem LABEL MESSAGE: record a failure of the current block.
problem() {
	echo "selftest: FAIL $1: $2"
	bad=1
	block_ok=0
}

begin() { block_ok=1; }
finish() {
	if anchors_only; then return 0; fi
	if [ "$block_ok" -eq 1 ]; then echo "selftest: ok $1"; fi
}

anchor_count=0
# anchor_file LABEL FILE: count one anchor that is the file itself; a problem (return 1) when it is
# absent from the snapshot.
anchor_file() {
	local label="$1" file="$2"
	anchor_count=$((anchor_count + 1))
	file_present "$label" "$file"
}
# file_present LABEL FILE: a problem (return 1) when $wt/FILE does not exist; a file that exists in
# the working tree only is untracked, so the snapshot lacks it.
file_present() {
	local label="$1" file="$2"
	[ ! -f "$wt/$file" ] || return 0
	if [ -e "$ROOT/$file" ]; then
		problem "$label" "file absent from the snapshot: $file (untracked in the working tree: git add it)"
	else
		problem "$label" "file absent from the snapshot: $file"
	fi
	return 1
}
# anchor_once LABEL FILE FROM: count the whole-string occurrences of FROM in $wt/FILE (length arithmetic,
# so a multi-line anchor counts right; the file is read so trailing newlines survive), add one to the
# global anchor_count and record a problem unless the count is 1. Returns 1 on a problem, so every
# caller uses it in a condition (the script runs under set -e). An empty FROM never occurs.
anchor_once() {
	local label="$1" file="$2" from="$3" f="$wt/$2" content rest n=0
	anchor_count=$((anchor_count + 1))
	file_present "$label" "$file" || return 1
	if [ -n "$from" ]; then
		content="$(cat "$f"; printf x)"
		content="${content%x}"
		rest="${content//"$from"/}"
		n=$(((${#content} - ${#rest}) / ${#from}))
	fi
	if [ "$n" -ne 1 ]; then
		problem "$label" "anchor text occurs $n times (want 1) in $file: $from"
		return 1
	fi
}

# go_test_linux LOG ARGS...: `go test ARGS` in the worktree with the output in LOG; on a host that is not
# Linux it runs in the Linux container (scripts/verify-linux.sh --tree), for tests in *_linux_test.go files.
go_test_linux() {
	local out=$1
	shift
	if [ "$(uname -s)" = Linux ]; then
		(cd "$wt" && go test "$@" >"$out" 2>&1)
	else
		(cd "$wt" && bash scripts/verify-linux.sh --tree --log "$out" -- go test "$@" >/dev/null 2>&1)
	fi
}
# revert: undo every mutation in the throwaway worktree.
revert() {
	if anchors_only; then return 0; fi
	git -C "$wt" checkout -- .
	git -C "$wt" clean -fd -- internal >/dev/null
}

# run_gates LOG [make args...]: run make check-gates in the worktree; sets $status.
run_gates() {
	local log="$1"
	shift
	if make -C "$wt" check-gates "$@" >"$log" 2>&1; then status=0; else status=$?; fi
}

# expect_checks LABEL LOG FAIL_NAMES...: every check named must have FAILed,
# every other check must be ok, and make check-gates must have exited non-zero.
expect_checks() {
	local label="$1" log="$2" name want f
	shift 2
	local -a fails=("$@")
	if [ "$status" -eq 0 ]; then problem "$label" "make check-gates exited 0, expected non-zero"; fi
	for name in "${CHECKS[@]}"; do
		want=ok
		for f in "${fails[@]}"; do
			if [ "$f" = "$name" ]; then want=FAIL; fi
		done
		if [ "$want" = FAIL ]; then
			grep -q "^FAIL $name" "$log" || problem "$label" "$name expected FAIL, log has: $(grep "$name" "$log" | head -n 1)"
		else
			grep -q "^ok  $name" "$log" || problem "$label" "$name expected ok, log has: $(grep "$name" "$log" | head -n 1)"
		fi
	done
}

# --- 1. skip-in-wiring ---------------------------------------------------------
block_skip_in_wiring() {
	local label=skip-in-wiring log="$tmp/b1.log" f="$wt/internal/dbtest/dbtest.go"
	begin
	sed 's/t.Fatalf("%v", err)/t.Skipf("%v", err)/' "$f" >"$tmp/x" && cp "$tmp/x" "$f"
	if ! grep -q 'Skipf' "$f"; then
		problem "$label" "mutation changed nothing (no t.Fatalf(\"%v\", err) line in dbtest.go)"
	else
		run_gates "$log"
		expect_checks "$label" "$log" postgres-unreachable-fails no-skip-in-test-wiring postgres-no-docker-fails
	fi
	finish "$label"
	revert
}

# --- 2. unit-set-leaks-conformance -----------------------------------------------
# The `test` recipe of the Makefile filters internal/conformance out of the package selection; with
# the filter gone `make test` runs the suites against check 2's unreachable DSN. (On a host that is
# not Linux check 2 runs in the Linux container, on the worktree's snapshot.)
block_unit_leak() {
	local label=unit-set-leaks-conformance log="$tmp/b2.log"
	begin
	if mutate_file "$label" Makefile " | grep -v '^github.com/ericfitz/agentmesh/internal/conformance')" ")"; then
		run_gates "$log"
		expect_checks "$label" "$log" unit-tests-exclude-conformance
		# The gate line carries the failing test's own message (the line after its
		# "--- FAIL"), not only the test's name: here the unreachable text.
		grep -q '^FAIL unit-tests-exclude-conformance: .*is unreachable' "$log" ||
			problem "$label" "the gate line lacks the failing test's message: $(grep '^FAIL unit-tests-exclude-conformance' "$log" | head -n 1 | cut -c 1-400)"
	fi
	finish "$label"
	revert
}

# --- 3. gen-hand-edited ------------------------------------------------------------
block_gen_edited() {
	local label=gen-hand-edited log="$tmp/b3.log"
	begin
	printf '\n' >>"$wt/internal/gen/gen.go"
	run_gates "$log"
	expect_checks "$label" "$log" generator-reacts-to-schema
	finish "$label"
	revert
}

# --- 4. gen-stray-file -------------------------------------------------------------
block_gen_stray() {
	local label=gen-stray-file log="$tmp/b4.log"
	begin
	touch "$wt/internal/gen/stray.go"
	if make -C "$wt" generate-check >"$log" 2>&1; then
		problem "$label" "make generate-check passed with an untracked file in internal/gen"
	elif ! grep -qF '?? internal/gen/stray.go' "$log"; then
		problem "$label" "log lacks '?? internal/gen/stray.go': $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	finish "$label"
	revert
}

# --- gen-spec-hand-edited ------------------------------------------------------------
# make generate-check regenerates before it looks at git status, so it cannot
# be the negative proof for a hand edit of the embedded document; check 4 can.
block_gen_spec_edited() {
	local label=gen-spec-hand-edited log="$tmp/b4s.log"
	begin
	printf '\n' >>"$wt/internal/gen/spec/spec.go"
	run_gates "$log"
	expect_checks "$label" "$log" generator-reacts-to-schema
	finish "$label"
	revert
}

# --- 5. ci-gate-negative-fires ---------------------------------------------------------
block_ci_gate_negative() {
	local label=ci-gate-negative-fires log="$tmp/b5a.log" rc
	begin
	if AGENTMESH_TEST_POSTGRES_DSN="$BAD_DSN" bash "$wt/scripts/ci-gate-negative.sh" 'postgres from AGENTMESH_TEST_POSTGRES_DSN is unreachable' >"$log" 2>&1; then
		grep -qF 'gate-negative: ok' "$log" || problem "$label" "matching run exited 0 but did not print 'gate-negative: ok'"
	else
		problem "$label" "matching run should exit 0: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	log="$tmp/b5b.log"
	if AGENTMESH_TEST_POSTGRES_DSN="$BAD_DSN" bash "$wt/scripts/ci-gate-negative.sh" 'selftest: text that never appears' >"$log" 2>&1; then
		problem "$label" "non-matching run exited 0, expected 1"
	else
		rc=$?
		[ "$rc" -eq 1 ] || problem "$label" "non-matching run exited $rc, expected 1"
		grep -qF 'gate-negative: FAIL: log lacks the expected text' "$log" || problem "$label" "non-matching run did not print 'gate-negative: FAIL: log lacks the expected text'"
	fi
	finish "$label"
	revert
}

# --- 6. ci-sim-fails-and-cleans-up ---------------------------------------------------------
block_ci_sim() {
	local label=ci-sim-fails-and-cleans-up log="$tmp/b6.log" left
	begin
	touch "$wt/internal/gen/stray.go" # empty .go file: compile error, verify fails at build-all
	if CI_SIM_NAME="$SIM_NAME" CI_SIM_PORT="$SIM_PORT" bash "$wt/scripts/ci-sim.sh" >"$log" 2>&1; then
		problem "$label" "ci-sim.sh exited 0 on a tree that cannot build"
	fi
	left="$(docker ps -a --filter "name=$SIM_NAME" --format '{{.Names}}')"
	[ -z "$left" ] || problem "$label" "container left behind: $left"
	finish "$label"
	revert
}

# search_mutation_block LABEL FILE SED_EXPR PROOF_PATTERN BROKEN_ENGINE OTHER_ENGINE:
# mutate one engine's search translation in the worktree and require the
# corpus test to FAIL on that engine and PASS on the other (the suite is
# load-bearing per engine). Uses the ambient AGENTMESH_TEST_POSTGRES_DSN
# (testcontainers when unset), like make test-conformance.
search_mutation_block() {
	local label="$1" file="$2" expr="$3" proof="$4" broken="$5" other="$6"
	local log="$tmp/$1.log" f="$wt/$2" t=TestSearchTextMatchesAgreeAcrossEngines
	begin
	sed "$expr" "$f" >"$tmp/x" && cp "$tmp/x" "$f"
	if ! grep -q "$proof" "$f"; then
		problem "$label" "mutation changed nothing ($proof absent from $file)"
	else
		(cd "$wt" && go test -count=1 -p 1 -v -run "^${t}\$" ./internal/conformance/store/ >"$log" 2>&1) || true
		grep -qF -- "--- FAIL: $t/$broken" "$log" || problem "$label" "log lacks '--- FAIL: $t/$broken': $(tail -n 3 "$log" | tr '\n' ' ')"
		grep -qF -- "--- PASS: $t/$other" "$log" || problem "$label" "log lacks '--- PASS: $t/$other'"
	fi
	finish "$label"
	revert
}

# --- 7. search-postgres-phrase ---------------------------------------------------------
# plainto_tsquery ANDs word terms anywhere within a column, so "rate limit" and
# commit:e159e8c match rows the phrase query rejects.
block_search_postgres_phrase() {
	search_mutation_block search-postgres-phrase internal/store/postgres/postgres.go \
		's/phraseto_tsquery/plainto_tsquery/g' plainto_tsquery postgres sqlite
}

# --- 8. search-sqlite-prefix ------------------------------------------------------------
# Without the FTS5 "*" suffix, e159* and commit:e159* return nothing.
block_search_sqlite_prefix() {
	search_mutation_block search-sqlite-prefix internal/store/sqlite/sqlite.go \
		's/ftsPrefix = "\*"/ftsPrefix = ""/' 'ftsPrefix = ""' sqlite postgres
}

# mutate_block LABEL FILE FROM TO TEST WANT...: replace the exact text FROM with
# TO in the worktree (through a temp file and cp), require TO to be present
# afterwards, run the named Bus conformance test and require every WANT line in
# its log. Runs against the ambient Postgres like block 7.
mutate_block() {
	local label="$1" file="$2" from="$3" to="$4" test="$5"
	shift 5
	local log="$tmp/$label.log" f="$wt/$file" want content
	begin
	if ! anchor_once "$label" "$file" "$from"; then
		: # the problem is recorded
	elif anchors_only; then
		: # the anchor is the whole check in this mode
	else
		content="$(cat "$f")"
		printf '%s\n' "${content//"$from"/"$to"}" >"$tmp/x" && cp "$tmp/x" "$f"
		if ! grep -qF -- "$to" "$f"; then
			problem "$label" "mutation changed nothing ($to absent from $file)"
		else
			(cd "$wt" && go test -count=1 -p 1 -v -run "^${test}\$" ./internal/conformance/bus/ >"$log" 2>&1) || true
			for want in "$@"; do
				grep -qF -- "$want" "$log" || problem "$label" "log lacks '$want': $(tail -n 3 "$log" | tr '\n' ' ')"
			done
		fi
	fi
	finish "$label"
	revert
}

# --- 9. acl-check-removed -------------------------------------------------------------
# Receive without the readable-channel check must fail the ACL matrix on both engines.
block_acl_check_removed() {
	mutate_block acl-check-removed internal/core/delivery/receive.go \
		'if !readable[sub.ChannelID] {' 'if false {' TestACLMatrix \
		'--- FAIL: TestACLMatrix/sqlite' '--- FAIL: TestACLMatrix/postgres'
}

# --- 10. pending-batch-wakes ------------------------------------------------------------
# A watch floor that ignores the pending batch wakes on messages already delivered.
block_pending_batch_wakes() {
	mutate_block pending-batch-wakes internal/core/delivery/peek.go \
		'floor := max(c.CursorSeq, c.PendingEndSeq, after)' 'floor := max(c.CursorSeq, after)' \
		TestWatchIgnoresPendingBatch \
		'--- FAIL: TestWatchIgnoresPendingBatch/sqlite' '--- FAIL: TestWatchIgnoresPendingBatch/postgres'
}

# --- 11. inproc-crosses-the-wire -----------------------------------------------------
# Dropping the send's idempotency key in the remote Bus must break the replay
# test under inproc (two rows instead of one replay) and be invisible under
# local, which proves the inproc run goes through the wire.
block_inproc_crosses_the_wire() {
	local label=inproc-crosses-the-wire f="$wt/internal/bus/remote/messages.go" from='IdempotencyKey: key(in.IdempotencyKey)' log t=TestSendIdempotencyReplay
	begin
	if ! grep -qF -- "$from" "$f"; then
		problem "$label" "anchor text absent from internal/bus/remote/messages.go: $from"
	else
		sed 's/IdempotencyKey: key(in.IdempotencyKey)/IdempotencyKey: nil/' "$f" >"$tmp/x" && cp "$tmp/x" "$f"
		if [ "$(grep -c 'IdempotencyKey: nil' "$f")" -eq 0 ]; then
			problem "$label" "mutation changed nothing (IdempotencyKey: nil absent)"
		else
			log="$tmp/b11a.log"
			(cd "$wt" && AGENTMESH_BUS_TRANSPORT=inproc go test -count=1 -p 1 -v -run "^${t}\$" ./internal/conformance/bus/ >"$log" 2>&1) || true
			grep -qF -- "--- FAIL: $t/sqlite" "$log" || problem "$label" "inproc log lacks '--- FAIL: $t/sqlite': $(tail -n 3 "$log" | tr '\n' ' ')"
			grep -qF -- "--- FAIL: $t/postgres" "$log" || problem "$label" "inproc log lacks '--- FAIL: $t/postgres'"
			log="$tmp/b11b.log"
			(cd "$wt" && AGENTMESH_BUS_TRANSPORT=local go test -count=1 -p 1 -v -run "^${t}\$" ./internal/conformance/bus/ >"$log" 2>&1) || true
			grep -qF -- "--- PASS: $t/sqlite" "$log" || problem "$label" "local log lacks '--- PASS: $t/sqlite': $(tail -n 3 "$log" | tr '\n' ' ')"
			grep -qF -- "--- PASS: $t/postgres" "$log" || problem "$label" "local log lacks '--- PASS: $t/postgres'"
			if grep -qF -- '--- FAIL' "$log"; then problem "$label" "local run has a FAIL: the mutation must be invisible to the local path"; fi
		fi
	fi
	finish "$label"
	revert
}

# --- 12. deps-rule-fires -----------------------------------------------------------------
# Docker-free. Each probe file adds one forbidden production import; the exit
# script must exit 1 and name the package and the forbidden import. A
# third-party subpackage is caught only by the prefix match.
# deps_probe LABEL FILE IMPORT WANT [SCRIPT]: SCRIPT defaults to m4-exit-checks.sh.
deps_probe() {
	local label="$1" file="$2" import="$3" want="$4" script="${5:-m4-exit-checks.sh}" log="$tmp/b12.log" rc=0 pkgname
	if anchors_only; then return 0; fi
	pkgname="$(basename "$(dirname "$file")")"
	case "$file" in cmd/*) pkgname=main ;; esac # a command directory holds package main
	case "$file" in probe*.go) pkgname=main ;; esac # a root-level file is the agentmesh main package
	printf 'package %s\n\nimport _ "%s"\n' "$pkgname" "$import" >"$wt/$file"
	bash "$wt/scripts/$script" --deps-only >"$log" 2>&1 || rc=$?
	if [ "$rc" -ne 1 ]; then
		problem "$label" "$file importing $import: exit $rc, expected 1"
	fi
	grep -qF -- "$want" "$log" || problem "$label" "$file importing $import: log lacks '$want': $(tail -n 3 "$log" | tr '\n' ' ')"
	rm -f "$wt/$file"
}

block_deps_rule_fires() {
	local label=deps-rule-fires m=github.com/ericfitz/agentmesh log="$tmp/b12z.log"
	begin
	deps_probe "$label" internal/core/probe_m4.go "$m/internal/gen" "deps_violation=$m/internal/core imports $m/internal/gen"
	deps_probe "$label" internal/bus/remote/probe_m4.go "$m/internal/server" "deps_violation=$m/internal/bus/remote imports $m/internal/server"
	deps_probe "$label" internal/bus/remote/probe_m4.go github.com/getkin/kin-openapi/openapi3 "deps_violation=$m/internal/bus/remote imports github.com/getkin/kin-openapi"
	deps_probe "$label" cmd/agentmesh-mcponly/probe_m4.go "$m/internal/respcheck" "deps_violation=$m/cmd/agentmesh-mcponly imports $m/internal/respcheck"
	deps_probe "$label" probe_m4.go "$m/internal/respcheck" "deps_violation=$m imports $m/internal/respcheck"
	deps_probe "$label" cmd/agentmesh-server/probe_m4.go "$m/internal/respcheck" "deps_violation=$m/cmd/agentmesh-server imports $m/internal/respcheck"
	deps_probe "$label" probe_m4.go "$m/internal/bus/local" "deps_violation=$m imports $m/internal/bus/local"
	deps_probe "$label" cmd/agentmesh-mcponly/probe_m4.go "$m/internal/bus/local" "deps_violation=$m/cmd/agentmesh-mcponly imports $m/internal/bus/local"
	deps_probe "$label" cmd/agentmesh-server/probe_m4.go "$m/internal/bus/local" "deps_violation=$m/cmd/agentmesh-server imports $m/internal/bus/local"
	deps_probe "$label" cmd/agentmesh-deploy/probe_m4.go "$m/internal/trusttest" "deps_violation=$m/cmd/agentmesh-deploy imports $m/internal/trusttest"
	deps_probe "$label" cmd/agentmesh-deploy/probe_m4.go "$m/internal/bus/local" "deps_violation=$m/cmd/agentmesh-deploy imports $m/internal/bus/local"
	if bash "$wt/scripts/m4-exit-checks.sh" --deps-only >"$log" 2>&1; then
		grep -qF 'deps_ok=1' "$log" || problem "$label" "clean tree: exit 0 without deps_ok=1"
	else
		problem "$label" "clean tree: expected exit 0: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	finish "$label"
	revert
}

# --- 16. m5-deps-rule-fires ------------------------------------------------------------
# Docker-free. The Milestone 5 import rule: a forbidden in-module subpackage is
# caught only by the prefix match, a third-party import under internal/auth
# only by the allowlist.
block_m5_deps_rule_fires() {
	local label=m5-deps-rule-fires m=github.com/ericfitz/agentmesh log="$tmp/b16z.log"
	begin
	deps_probe "$label" internal/core/maintenance/probe_m5.go "$m/internal/server/config" "deps_violation=$m/internal/core/maintenance imports $m/internal/server" m5-exit-checks.sh
	deps_probe "$label" internal/bus/probe_m5.go "$m/internal/gen" "deps_violation=$m/internal/bus imports $m/internal/gen" m5-exit-checks.sh
	deps_probe "$label" internal/auth/keys/probe_m5.go github.com/jmoiron/sqlx "deps_violation=$m/internal/auth/keys imports github.com/jmoiron/sqlx" m5-exit-checks.sh
	# internal/atomicfile is allowlisted in the auth rule; a dependency it grows
	# must still trip the rule of the package above it.
	deps_probe "$label" internal/atomicfile/probe_m5.go "$m/internal/oidctest" "deps_violation=$m/internal/auth/keys imports $m/internal/oidctest" m5-exit-checks.sh
	if bash "$wt/scripts/m5-exit-checks.sh" --deps-only >"$log" 2>&1; then
		grep -qF 'deps_ok=1' "$log" || problem "$label" "clean tree: exit 0 without deps_ok=1"
	else
		problem "$label" "clean tree: expected exit 0: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	finish "$label"
	revert
}

# m7_probe LABEL FILE IMPORT WANT RULE [PKG [TAG]]: like deps_probe over the m7
# script, and every deps_violation line must carry "[rule RULE]": a probe
# trips exactly one rule (m7_probe_rules is for the internal/atomicfile probe,
# which trips three by design). PKG is the package clause (default: the directory's
# name); a _test.go file is compiled by go list as a test file. TAG puts a
# "//go:build TAG" line first, so only the scan with that build tag sees it.
m7_probe() {
	local label="$1" file="$2" import="$3" want="$4" rule="$5" pkgname="${6:-}" tag="${7:-}" log="$tmp/b22.log" rc=0 other
	if anchors_only; then return 0; fi
	[ -n "$pkgname" ] || pkgname="$(basename "$(dirname "$file")")"
	{
		[ -z "$tag" ] || printf '//go:build %s\n\n' "$tag"
		printf 'package %s\n\nimport _ "%s"\n' "$pkgname" "$import"
	} >"$wt/$file"
	bash "$wt/scripts/m7-exit-checks.sh" --deps-only >"$log" 2>&1 || rc=$?
	if [ "$rc" -ne 1 ]; then
		problem "$label" "$file importing $import: exit $rc, expected 1: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	grep -qF -- "$want" "$log" || problem "$label" "$file importing $import: log lacks '$want': $(tail -n 3 "$log" | tr '\n' ' ')"
	grep -qF -- "[rule $rule]" "$log" || problem "$label" "$file importing $import: log lacks '[rule $rule]'"
	other="$(grep '^deps_violation=' "$log" | grep -vF -- "[rule $rule]" | head -n 2 | tr '\n' ' ' || true)"
	[ -z "$other" ] || problem "$label" "$file importing $import: another rule fired too: $other"
	rm -f "$wt/$file"
}

# m7_probe_rules LABEL FILE IMPORT RULE...: like m7_probe, for a probe that trips
# several rules by design: the m7 script must exit 1 and the sorted, distinct
# [rule NAME] tags of its deps_violation lines must equal the sorted RULE list.
m7_probe_rules() {
	local label="$1" file="$2" import="$3" log="$tmp/b22r.log" rc=0 got want pkgname
	shift 3
	if anchors_only; then return 0; fi
	pkgname="$(basename "$(dirname "$file")")"
	printf 'package %s\n\nimport _ "%s"\n' "$pkgname" "$import" >"$wt/$file"
	bash "$wt/scripts/m7-exit-checks.sh" --deps-only >"$log" 2>&1 || rc=$?
	if [ "$rc" -ne 1 ]; then
		problem "$label" "$file importing $import: exit $rc, expected 1: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	got="$(grep '^deps_violation=' "$log" | grep -oE '\[rule [a-z0-9-]+\]' | sort -u | tr '\n' ' ' || true)"
	want="$(printf '[rule %s]\n' "$@" | sort -u | tr '\n' ' ')"
	[ "$got" = "$want" ] || problem "$label" "$file importing $import: rules '$got', expected '$want'"
	rm -f "$wt/$file"
}

# m7_stub_pkg BACKEND create|remove: a stub file that makes the package
# internal/keyprovider/BACKEND exist (a no-op beside the real package).
m7_stub_pkg() {
	local dir="$wt/internal/keyprovider/$1"
	if anchors_only; then return 0; fi
	if [ "$2" = create ]; then
		mkdir -p "$dir"
		printf 'package %s\n' "$1" >"$dir/probe_m7_pkg.go"
	else
		rm -f "$dir/probe_m7_pkg.go"
		rmdir "$dir" 2>/dev/null || true
	fi
}

# --- 22. m7-deps-rule-fires ------------------------------------------------------------
# Docker-free. The Milestone 7 import rule: store never imports core, notify
# stays a leaf (pgx/v5 is caught only by the prefix match), pgnotify never
# imports the server (a subpackage, likewise). The Slack bridge rules: slackapi
# imports no core, store, server or bus; slackfake may import only the standard
# library and slackapi (the allowlist); slack-go is imported only by
# slackapi/slackgo (the importer scan); core and the clients never import
# slackapi or slack-go. The signing key provider rules: keyprovider and kmsfake
# are allowlisted leaves, the consumers never import a backend package, and a
# tagged file cannot hide an import (the tagged pass). An import go list
# cannot resolve must exit 2, never pass as a package with no imports. A rule
# pattern that matches no package, and a tag set the script does not know,
# must exit 2 as well.
block_m7_deps_rule_fires() {
	local label=m7-deps-rule-fires m=github.com/ericfitz/agentmesh log="$tmp/b22z.log" rc=0
	begin
	# Each probe must trip exactly one rule (the [rule NAME] tag on every
	# violation line). A probe host must be a package no other probe's rule
	# reaches transitively: internal/oidctest is imported by no production
	# code, so a slack-go import there trips the importer rule alone.
	# Probes that trip two rules by design (a slackapi file importing slack-go
	# is both an allowlist and an importer violation) are not used.
	m7_probe "$label" internal/store/sqlstore/probe_m7.go "$m/internal/core/notify" "deps_violation=$m/internal/store/sqlstore imports $m/internal/core" store-no-core
	m7_probe "$label" internal/core/notify/probe_m7.go github.com/jackc/pgx/v5 "deps_violation=$m/internal/core/notify imports github.com/jackc/pgx" notify-leaf
	m7_probe "$label" internal/core/notify/pgnotify/probe_m7.go "$m/internal/server/config" "deps_violation=$m/internal/core/notify/pgnotify imports $m/internal/server" pgnotify-no-server
	m7_probe "$label" internal/slackapi/probe_m7.go "$m/internal/store" "deps_violation=$m/internal/slackapi imports $m/internal/store" slackapi-allowlist
	m7_probe "$label" internal/slackapi/slackfake/probe_m7.go github.com/jmoiron/sqlx "deps_violation=$m/internal/slackapi/slackfake imports github.com/jmoiron/sqlx" slackapi-allowlist
	m7_probe "$label" internal/names/probe_m7.go "$m/internal/oidctest" "deps_violation=$m/internal/names imports $m/internal/oidctest" names-leaf
	m7_probe "$label" internal/slackbridge/probe_m7.go "$m/internal/slackapi/slackgo" "deps_violation=$m/internal/slackbridge imports $m/internal/slackapi/slackgo" slackbridge-isolation
	m7_probe "$label" internal/slackbridge/probe_m7.go "$m/internal/server/config" "deps_violation=$m/internal/slackbridge imports $m/internal/server" slackbridge-isolation
	m7_probe "$label" internal/cli/probe_m7.go "$m/internal/slackapi" "deps_violation=$m/internal/cli imports $m/internal/slackapi" slack-consumers
	m7_probe "$label" internal/cli/probe_m7.go "$m/internal/slackapi/slackgo" "deps_violation=$m/internal/cli imports $m/internal/slackapi/slackgo" slack-consumers
	m7_probe "$label" internal/oidctest/probe_m7.go github.com/slack-go/slack "deps_violation=$m/internal/oidctest imports github.com/slack-go/slack" slack-go-importers
	m7_probe "$label" internal/oidctest/probe_m7.go go.opentelemetry.io/otel "deps_violation=$m/internal/oidctest imports go.opentelemetry.io/otel" otel-confined
	m7_probe "$label" internal/oidctest/probe_m7.go go.opentelemetry.io/otel/sdk/trace "deps_violation=$m/internal/oidctest imports go.opentelemetry.io/otel" otel-confined
	m7_probe "$label" internal/oidctest/probe_m7.go go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp "deps_violation=$m/internal/oidctest imports go.opentelemetry.io/contrib" otel-confined
	m7_probe "$label" internal/server/cmd/probe_m7.go go.opentelemetry.io/otel "deps_violation=$m/internal/server/cmd imports go.opentelemetry.io/otel" otel-confined
	m7_probe "$label" internal/oidctest/probe_m7_x_test.go go.opentelemetry.io/otel "deps_violation=$m/internal/oidctest imports go.opentelemetry.io/otel" otel-confined oidctest_test
	m7_probe "$label" internal/oidctest/probe_m7.go github.com/slack-go/slack/socketmode "deps_violation=$m/internal/oidctest imports github.com/slack-go/slack" slack-go-importers
	# A test file (internal and external) and a GOOS-suffixed file of any
	# package other than slackgo count too.
	m7_probe "$label" internal/oidctest/probe_m7_test.go github.com/slack-go/slack "deps_violation=$m/internal/oidctest imports github.com/slack-go/slack" slack-go-importers
	m7_probe "$label" internal/oidctest/probe_m7_x_test.go github.com/slack-go/slack "deps_violation=$m/internal/oidctest imports github.com/slack-go/slack" slack-go-importers oidctest_test
	m7_probe "$label" internal/oidctest/probe_m7_windows.go github.com/slack-go/slack "deps_violation=$m/internal/oidctest imports github.com/slack-go/slack" slack-go-importers
	m7_probe "$label" internal/oidctest/probe_m7_darwin.go github.com/slack-go/slack "deps_violation=$m/internal/oidctest imports github.com/slack-go/slack" slack-go-importers
	# The signing key provider rules. The leaf probes import internal/oidctest
	# (it imports nothing of this module, so no cycle). A backend package does
	# not exist until its task, so a stub file creates it for the probe.
	m7_probe "$label" internal/keyprovider/probe_m7.go "$m/internal/oidctest" "deps_violation=$m/internal/keyprovider imports $m/internal/oidctest" keyprovider-leaf
	m7_probe "$label" internal/keyprovider/kmsfake/probe_m7.go "$m/internal/oidctest" "deps_violation=$m/internal/keyprovider/kmsfake imports $m/internal/oidctest" keyprovider-leaf
	local b
	for b in awskms gcpkms azurekms hashivault; do
		m7_stub_pkg "$b" create
		m7_probe "$label" internal/cli/probe_m7.go "$m/internal/keyprovider/$b" "deps_violation=$m/internal/cli imports $m/internal/keyprovider/$b" keyprovider-consumers
		m7_stub_pkg "$b" remove
	done
	# A tagged file is invisible to the default scan: the tagged pass finds it,
	# for the consumers rule and for the importer scan alike.
	m7_stub_pkg awskms create
	m7_probe "$label" internal/server/probe_m7_tagged.go "$m/internal/keyprovider/awskms" "deps_violation=$m/internal/server imports $m/internal/keyprovider/awskms" keyprovider-consumers "" awskms
	m7_stub_pkg awskms remove
	m7_probe "$label" internal/oidctest/probe_m7_tagged.go github.com/slack-go/slack "deps_violation=$m/internal/oidctest imports github.com/slack-go/slack" slack-go-importers "" gcpkms
	# The awskms backend's SDK imports: the sigstore module, an AWS SDK package
	# and smithy-go (the last behind the build tag) are the adapter's alone.
	m7_probe "$label" internal/oidctest/probe_m7_aws.go github.com/sigstore/sigstore/pkg/signature/kms/aws "deps_violation=$m/internal/oidctest imports github.com/sigstore/sigstore/pkg/signature/kms/aws" awskms-importers
	m7_probe "$label" internal/oidctest/probe_m7_aws.go github.com/aws/aws-sdk-go-v2/aws "deps_violation=$m/internal/oidctest imports github.com/aws/aws-sdk-go-v2" awskms-importers
	m7_probe "$label" internal/oidctest/probe_m7_aws_tagged.go github.com/aws/smithy-go "deps_violation=$m/internal/oidctest imports github.com/aws/smithy-go" awskms-importers "" awskms
	# The hashivault backend's imports: sigstore's module and the Vault API
	# client (a subpackage of it counts) are the adapter's alone.
	m7_probe "$label" internal/oidctest/probe_m7_hv.go github.com/sigstore/sigstore/pkg/signature/kms/hashivault "deps_violation=$m/internal/oidctest imports github.com/sigstore/sigstore/pkg/signature/kms/hashivault" hashivault-importers
	m7_probe "$label" internal/oidctest/probe_m7_hv.go github.com/hashicorp/vault/api "deps_violation=$m/internal/oidctest imports github.com/hashicorp/vault/api" hashivault-importers
	m7_probe "$label" internal/oidctest/probe_m7_hv_tagged.go github.com/hashicorp/vault/api/cliconfig "deps_violation=$m/internal/oidctest imports github.com/hashicorp/vault/api" hashivault-importers "" hashivault
	# The gcpkms backend's imports (sigstore's module, the Cloud KMS client, the
	# auth library, gRPC), the adapter's alone; subpackages count, tagged files too.
	m7_probe "$label" internal/oidctest/probe_m7_gcp.go github.com/sigstore/sigstore/pkg/signature/kms/gcp "deps_violation=$m/internal/oidctest imports github.com/sigstore/sigstore/pkg/signature/kms/gcp" gcpkms-importers
	m7_probe "$label" internal/oidctest/probe_m7_gcp.go cloud.google.com/go/kms/apiv1/kmspb "deps_violation=$m/internal/oidctest imports cloud.google.com/go/kms" gcpkms-importers
	m7_probe "$label" internal/oidctest/probe_m7_gcp.go cloud.google.com/go/auth/credentials "deps_violation=$m/internal/oidctest imports cloud.google.com/go/auth" gcpkms-importers
	m7_probe "$label" internal/oidctest/probe_m7_gcp_tagged.go google.golang.org/grpc/status "deps_violation=$m/internal/oidctest imports google.golang.org/grpc" gcpkms-importers "" gcpkms
	m7_probe "$label" internal/oidctest/probe_m7_gcp.go cloud.google.com/go/compute/metadata "deps_violation=$m/internal/oidctest imports cloud.google.com/go/compute/metadata" gcpkms-importers
	m7_probe "$label" internal/oidctest/probe_m7_gcp.go google.golang.org/api/option "deps_violation=$m/internal/oidctest imports google.golang.org/api" gcpkms-importers
	m7_probe "$label" internal/oidctest/probe_m7_gcp.go google.golang.org/protobuf/types/known/wrapperspb "deps_violation=$m/internal/oidctest imports google.golang.org/protobuf" gcpkms-importers
	# The azurekms backend's imports (sigstore's module, azkeys, azidentity,
	# azcore), the adapter's alone; subpackages count, tagged files too.
	m7_probe "$label" internal/oidctest/probe_m7_az.go github.com/sigstore/sigstore/pkg/signature/kms/azure "deps_violation=$m/internal/oidctest imports github.com/sigstore/sigstore/pkg/signature/kms/azure" azurekms-importers
	m7_probe "$label" internal/oidctest/probe_m7_az.go github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys "deps_violation=$m/internal/oidctest imports github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys" azurekms-importers
	m7_probe "$label" internal/oidctest/probe_m7_az.go github.com/Azure/azure-sdk-for-go/sdk/azidentity "deps_violation=$m/internal/oidctest imports github.com/Azure/azure-sdk-for-go/sdk/azidentity" azurekms-importers
	m7_probe "$label" internal/oidctest/probe_m7_az.go github.com/Azure/azure-sdk-for-go/sdk/azcore/policy "deps_violation=$m/internal/oidctest imports github.com/Azure/azure-sdk-for-go/sdk/azcore" azurekms-importers
	m7_probe "$label" internal/oidctest/probe_m7_az_tagged.go github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud "deps_violation=$m/internal/oidctest imports github.com/Azure/azure-sdk-for-go/sdk/azcore" azurekms-importers "" azurekms
	if ! anchors_only; then
		printf 'package notify\n\nimport _ "%s"\n' "$m/internal/no/such/package" >"$wt/internal/core/notify/probe_m7.go"
		bash "$wt/scripts/m7-exit-checks.sh" --deps-only >"$log" 2>&1 || rc=$?
		if [ "$rc" -ne 2 ]; then
			problem "$label" "an unresolvable import: exit $rc, expected 2: $(tail -n 3 "$log" | tr '\n' ' ')"
		fi
		rm -f "$wt/internal/core/notify/probe_m7.go"
	fi
	# A wildcard pattern that matches no package (a typo) must not pass.
	if mutate_file "$label" scripts/m7-exit-checks.sh "check_deps store-no-core './internal/store/...' internal/core" "check_deps store-no-core './internal/stor/...' internal/core"; then
		rc=0
		bash "$wt/scripts/m7-exit-checks.sh" --deps-only >"$log" 2>&1 || rc=$?
		[ "$rc" -eq 2 ] || problem "$label" "a wildcard pattern matching no package: exit $rc, expected 2: $(tail -n 3 "$log" | tr '\n' ' ')"
		grep -qF -- 'pattern ./internal/stor/... matched no package' "$log" || problem "$label" "a wildcard pattern matching no package: log lacks the pattern: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	revert
	# A tag set that is neither the default nor M7_TAGS must not pass.
	# shellcheck disable=SC2016  # the anchor is literal text
	if mutate_file "$label" scripts/m7-exit-checks.sh 'TAGS="$tags"' 'TAGS="bogus"'; then
		rc=0
		bash "$wt/scripts/m7-exit-checks.sh" --deps-only >"$log" 2>&1 || rc=$?
		[ "$rc" -eq 2 ] || problem "$label" "an unknown tag set: exit $rc, expected 2: $(tail -n 3 "$log" | tr '\n' ' ')"
		if grep -qF -- 'matched no package' "$log"; then problem "$label" "an unknown tag set: log has the no-match message too"; fi
		grep -qF -- "TAGS 'bogus' is neither" "$log" || problem "$label" "an unknown tag set: log lacks the message: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	revert
	rc=0
	if ! anchors_only; then
		if bash "$wt/scripts/m7-exit-checks.sh" --deps-only >"$log" 2>&1; then
			grep -qF 'deps_ok=1' "$log" || problem "$label" "clean tree: exit 0 without deps_ok=1"
		else
			problem "$label" "clean tree: expected exit 0: $(tail -n 3 "$log" | tr '\n' ' ')"
		fi
	fi
	finish "$label"
	revert
}

# --- 13. transport-check-fires -----------------------------------------------------------
# Without the os.Exit(2) of the transport selection an unknown
# AGENTMESH_BUS_TRANSPORT falls through to the suite; check 6 must FAIL.
block_transport_check_fires() {
	local label=transport-check-fires log="$tmp/b13.log" f="$wt/internal/conformance/bus/main_test.go"
	begin
	sed '/os.Exit(2)/d' "$f" >"$tmp/x" && cp "$tmp/x" "$f"
	if [ "$(grep -c 'os.Exit(2)' "$f")" -ne 0 ]; then
		problem "$label" "mutation changed nothing (os.Exit(2) still present)"
	else
		run_gates "$log"
		expect_checks "$label" "$log" transport-env-rejects-unknown
	fi
	finish "$label"
	revert
}

# --- 14 and 15. the Milestone 5 exit's negative halves -----------------------------------
# Docker-free: both run only the SQLite half of the exit test. The anchor text
# must occur exactly once in its file (whole-string count, see anchor_once). A break must fail the
# named subtest.
mutate_auth_block() {
	local label="$1" file="$2" from="$3" to="$4" want="$5"
	local log="$tmp/$label.log" f="$wt/$file" content
	begin
	if ! anchor_once "$label" "$file" "$from"; then
		: # the problem is recorded
	elif anchors_only; then
		: # the anchor is the whole check in this mode
	else
		content="$(cat "$f")"
		printf '%s\n' "${content//"$from"/"$to"}" >"$tmp/x" && cp "$tmp/x" "$f"
		if ! grep -qF -- "$to" "$f"; then
			problem "$label" "mutation changed nothing ($to absent from $file)"
		else
			(cd "$wt" && go test -count=1 -p 1 -v -run '^TestAuthEndToEnd$/sqlite' ./internal/conformance/bus/ >"$log" 2>&1) || true
			grep -qF -- "--- FAIL: $want" "$log" || problem "$label" "log lacks '--- FAIL: $want': $(tail -n 3 "$log" | tr '\n' ' ')"
		fi
	fi
	finish "$label"
	revert
}

# 14. A bearer whose signature is not checked: only the forged-bearer subtest
# sends something whose signature matters (the no-token subtest sends nothing).
block_bearer_signature_ignored() {
	mutate_auth_block bearer-signature-ignored internal/auth/token/issuer.go \
		'if err := tok.Claims(key.Public, &c, &pc); err != nil {' \
		'if err := tok.UnsafeClaimsWithoutVerification(&c, &pc); err != nil || key.KID == "" {' \
		TestAuthEndToEnd/sqlite/forged-bearer-refused
}

# 15. An administrator check that lets everyone through. The one rule table
# lives in internal/core/access/decide.go (accesscheck plan Task 5 moved the
# anchor from the deleted internal/core/authz.go): the Administer clause of
# decideServer is the only place the administrator flag is read for the server.
block_admin_flag_ignored() {
	mutate_auth_block admin-flag-ignored internal/core/access/decide.go \
		'if !p.Admin {' 'if false {' \
		TestAuthEndToEnd/sqlite/admin-refused-as-non-admin
}

# --- 18 to 21. the Milestone 7 exit's negative halves ----------------------------------
# The anchor text must occur exactly once in its file (whole-string count, see anchor_once). Each
# mutation must fail the named subtest of the replicas exit test; a block may
# also fail other leaves of the same run (NotifyControl shares notifySQL).
# Blocks 18 and 19 run the Postgres half under testcontainers (Docker, which
# the self-test job has); blocks 20 and 21 run the SQLite half only.
mutate_replicas_block() {
	local label="$1" file="$2" from="$3" to="$4" runre="$5" want="$6"
	local log="$tmp/$label.log" f="$wt/$file" content
	begin
	if ! anchor_once "$label" "$file" "$from"; then
		: # the problem is recorded
	elif anchors_only; then
		: # the anchor is the whole check in this mode
	else
		content="$(cat "$f")"
		printf '%s\n' "${content//"$from"/"$to"}" >"$tmp/x" && cp "$tmp/x" "$f"
		if ! grep -qF -- "$to" "$f"; then
			problem "$label" "mutation changed nothing ($to absent from $file)"
		else
			(cd "$wt" && go test -count=1 -p 1 -v -run "$runre" ./internal/conformance/bus/ >"$log" 2>&1) || true
			grep -qF -- "--- FAIL: $want" "$log" || problem "$label" "log lacks '--- FAIL: $want': $(tail -n 3 "$log" | tr '\n' ' ')"
		fi
	fi
	finish "$label"
	revert
}

# 18. An append whose NOTIFY carries nothing: the watch on the other replica
# times out at 3 s instead of waking inside the merge window plus 1 s.
block_notify_append_removed() {
	# shellcheck disable=SC2016 # the single-quoted arguments are literal Go source
	mutate_replicas_block notify-append-removed internal/store/postgres/notify.go \
		'const notifySQL = "SELECT pg_notify(" + channelExpr + ", $1)"' \
		'const notifySQL = "SELECT $1::text"' \
		'^TestReplicasWake$/postgres' TestReplicasWake/postgres/wake-crosses-servers
}

# 19. A Postgres advisory lock that is always granted: both replicas run the jobs.
block_advisory_lock_ignored() {
	# shellcheck disable=SC2016 # the single-quoted arguments are literal Go source
	mutate_replicas_block advisory-lock-ignored internal/store/postgres/lock.go \
		'const tryLockSQL = "SELECT pg_try_advisory_lock(hashtext(current_schema()), hashtext($1))"' \
		'const tryLockSQL = "SELECT true OR $1::text IS NULL"' \
		'^TestReplicasMaintenanceExclusive$/postgres' TestReplicasMaintenanceExclusive/postgres/one-holder
}

# 20. A SQLite lease that is always granted.
block_sqlite_lease_ignored() {
	mutate_replicas_block sqlite-lease-ignored internal/store/sqlstore/lock.go \
		'held, err = t.TryLease(ctx, name, owner, now, until)' \
		'held, err = true, error(nil)' \
		'^TestReplicasMaintenanceExclusive$/sqlite' TestReplicasMaintenanceExclusive/sqlite/one-holder
}

# 21. A token endpoint that discards the conflict on the shared assertion
# table: the second replica mints from the same assertion.
block_assertion_replay_ignored() {
	mutate_replicas_block assertion-replay-ignored internal/server/auth_handlers.go \
		'return tx.PutAssertionJTI(ctx, p.Identity, p.JTI, keepUntil)' \
		'_ = tx.PutAssertionJTI(ctx, p.Identity, p.JTI, keepUntil); return nil' \
		'^TestReplicasWake$/sqlite' TestReplicasWake/sqlite/assertion-single-use-across-replicas
}

# --- 27 and 28. the Slack bridge's duplicate guards (issue 16 item 86) -----------------
# Docker-free: the SQLite half of TestSlackBridgeState. Each mutation must fail
# the named subtest.
# 27. A record that writes the map row without asking whether an overlapping
# runner already did: the subtest's hook plants the other runner's row between
# the Slack post and the record, so the overwrite is what it sees.
block_slackbridge_overlap_row() {
	mutate_replicas_block slackbridge-overlap-row internal/slackbridge/outbound.go \
		'_, err := tx.BridgeMessageBySeq(ctx, b.ID, seq)' \
		'_, err := tx.BridgeMessageBySeq(ctx, b.ID, seq); err = store.ErrNotFound' \
		'^TestSlackBridgeState$/sqlite/overlap-row-already-written' TestSlackBridgeState/sqlite/overlap-row-already-written
}

# 28. A runner that drains before it catches up: the catch-up that follows
# the first drain would repair the row too late, after the second post. The
# subtest delays the socket's connect so the worker's catch-up cannot do the
# repair. The line is replaced by an awk pass because the same call also
# appears in the worker.
block_slackbridge_catchup_before_drain() {
	local label=slackbridge-catchup-before-drain log="$tmp/b28.log" f="$wt/internal/slackbridge/runner.go"
	local want=TestSlackBridgeState/sqlite/crash-repair-before-drain
	begin
	awk '/Catch-up first: it repairs/ { armed = 1 } armed && /s\.CatchUp\(ctx\)/ { sub(/s\.CatchUp\(ctx\)/, "error(nil)"); armed = 0 } { print }' "$f" >"$tmp/x" && cp "$tmp/x" "$f"
	if [ "$(grep -c 's\.CatchUp(ctx)' "$f" || true)" -ne 1 ] || [ "$(grep -c 'err := error(nil); err != nil' "$f" || true)" -ne 1 ]; then
		problem "$label" "mutation changed nothing (the runner's first CatchUp is still there)"
	else
		(cd "$wt" && go test -count=1 -p 1 -v -run '^TestSlackBridgeState$/sqlite/crash-repair-before-drain' ./internal/conformance/bus/ >"$log" 2>&1) || true
		grep -qF -- "--- FAIL: $want" "$log" || problem "$label" "log lacks '--- FAIL: $want': $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	finish "$label"
	revert
}

# --- 23. m6-exit-script-fires ----------------------------------------------------------
# Docker-free and without running the e2e test. The Milestone 6 exit script:
# the import rule per group (the leaf group's internal/core row, the consumer
# group's rows for internal/bus/local, internal/core, internal/server,
# internal/gen and internal/store on mcpserver, mcpcli, cli and tui, the client
# group's internal/core/channels and internal/store/sqlite rows), the log form's refusal of a
# missing or empty log, its counts on a synthetic log (and a deleted or failed
# line), and the word check.
M6_SEQUENCE_STEPS=(0-server 1-register 2-token 3-open-session 4-watch 5-send-from-another-identity 6-wake 7-receive 8-ack 9-stale-bearer-refreshes 10-mcp-over-stdio 11-stop-hook 12-watch-ends-only-by-signal 13-human-message-verified 14-tampered-human-row-dropped 15-rewound-human-message-silent)
M6_CELLS=(wait-0-woke wait-1-timeout wait-2-error wait-3-replaced wait-3-signal wait-4-harness-gone watch-2-error watch-3-replaced watch-3-signal watch-4-harness-gone watch-never-0-or-1)

# m6_log FILE: a synthetic e2e log with sixteen sequence and eleven cell leaf lines.
m6_log() {
	local f="$1" n
	: >"$f"
	printf '=== RUN   TestSection24Sequence\n--- PASS: TestSection24Sequence (3.00s)\n' >>"$f"
	for n in "${M6_SEQUENCE_STEPS[@]}"; do printf '    --- PASS: TestSection24Sequence/%s (0.00s)\n' "$n" >>"$f"; done
	printf -- '--- PASS: TestExitCodeTable (20.00s)\n' >>"$f"
	for n in "${M6_CELLS[@]}"; do printf '    --- PASS: TestExitCodeTable/%s (0.00s)\n' "$n" >>"$f"; done
	printf 'PASS\nok  \tgithub.com/ericfitz/agentmesh/internal/e2e\t25.000s\n' >>"$f"
}

# m6_expect LABEL WHAT WANT_RC PRESENT [ABSENT]: runs the log form of the script
# on $tmp/m6.log, matching its output with grep -qF.
m6_expect() {
	local label="$1" what="$2" want_rc="$3" present="$4" absent="${5:-}" log="$tmp/b23.log" rc=0
	bash "$wt/scripts/m6-exit-checks.sh" "$tmp/m6.log" >"$log" 2>&1 || rc=$?
	if [ "$rc" -ne "$want_rc" ]; then problem "$label" "$what: exit $rc, expected $want_rc: $(tail -n 3 "$log" | tr '\n' ' ')"; fi
	grep -qF -- "$present" "$log" || problem "$label" "$what: output lacks '$present': $(tail -n 4 "$log" | tr '\n' ' ')"
	if [ -n "$absent" ] && grep -qF -- "$absent" "$log"; then problem "$label" "$what: output has '$absent'"; fi
}

block_m6_exit_script_fires() {
	local label=m6-exit-script-fires m=github.com/ericfitz/agentmesh log="$tmp/b23z.log" rc
	begin
	if bash "$wt/scripts/m6-exit-checks.sh" --deps-only >"$log" 2>&1; then
		grep -qF 'deps_ok=1' "$log" || problem "$label" "clean tree: exit 0 without deps_ok=1"
	else
		problem "$label" "clean tree: expected exit 0: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	deps_probe "$label" internal/profile/probe_m6.go "$m/internal/core" "deps_violation=$m/internal/profile imports $m/internal/core" m6-exit-checks.sh
	deps_probe "$label" internal/mcpserver/probe_m6.go "$m/internal/gen" "deps_violation=$m/internal/mcpserver imports $m/internal/gen" m6-exit-checks.sh
	deps_probe "$label" internal/cli/probe_m6.go "$m/internal/store/sqlite" "deps_violation=$m/internal/cli imports $m/internal/store/sqlite" m6-exit-checks.sh
	deps_probe "$label" internal/client/probe_m6.go "$m/internal/core/channels" "deps_violation=$m/internal/client imports $m/internal/core/channels" m6-exit-checks.sh
	deps_probe "$label" internal/client/probe_m6.go "$m/internal/store/sqlite" "deps_violation=$m/internal/client imports $m/internal/store/sqlite" m6-exit-checks.sh
	deps_probe "$label" internal/oidcclient/probe_m6.go "$m/internal/bus" "deps_violation=$m/internal/oidcclient imports $m/internal/bus" m6-exit-checks.sh
	deps_probe "$label" internal/oidctest/probe_m6.go "$m/internal/bus" "deps_violation=$m/internal/oidctest imports $m/internal/bus" m6-exit-checks.sh
	deps_probe "$label" internal/mcpserver/probe_m6.go "$m/internal/bus/local" "deps_violation=$m/internal/mcpserver imports $m/internal/bus/local" m6-exit-checks.sh
	deps_probe "$label" internal/mcpserver/probe_m6.go "$m/internal/core/channels" "deps_violation=$m/internal/mcpserver imports $m/internal/core/channels" m6-exit-checks.sh
	deps_probe "$label" internal/mcpserver/probe_m6.go "$m/internal/server" "deps_violation=$m/internal/mcpserver imports $m/internal/server" m6-exit-checks.sh
	deps_probe "$label" internal/mcpcli/probe_m6.go "$m/internal/core/notify" "deps_violation=$m/internal/mcpcli imports $m/internal/core/notify" m6-exit-checks.sh
	deps_probe "$label" internal/mcpcli/probe_m6.go "$m/internal/server/config" "deps_violation=$m/internal/mcpcli imports $m/internal/server/config" m6-exit-checks.sh
	deps_probe "$label" internal/cli/probe_m6.go "$m/internal/bus/local" "deps_violation=$m/internal/cli imports $m/internal/bus/local" m6-exit-checks.sh
	deps_probe "$label" internal/cli/probe_m6.go "$m/internal/core" "deps_violation=$m/internal/cli imports $m/internal/core" m6-exit-checks.sh
	deps_probe "$label" internal/cli/probe_m6.go "$m/internal/server" "deps_violation=$m/internal/cli imports $m/internal/server" m6-exit-checks.sh
	deps_probe "$label" internal/tui/probe_m6.go "$m/internal/gen" "deps_violation=$m/internal/tui imports $m/internal/gen" m6-exit-checks.sh
	deps_probe "$label" internal/tui/probe_m6.go "$m/internal/store/sqlite" "deps_violation=$m/internal/tui imports $m/internal/store/sqlite" m6-exit-checks.sh
	deps_probe "$label" internal/tui/probe_m6.go "$m/internal/bus/local" "deps_violation=$m/internal/tui imports $m/internal/bus/local" m6-exit-checks.sh
	deps_probe "$label" internal/mcpcli/probe_m6.go "$m/internal/store" "deps_violation=$m/internal/mcpcli imports $m/internal/store" m6-exit-checks.sh
	deps_probe "$label" cmd/agentmesh-mcponly/probe_m6.go "$m/internal/gen" "deps_violation=$m/cmd/agentmesh-mcponly imports $m/internal/gen" m6-exit-checks.sh
	rc=0
	bash "$wt/scripts/m6-exit-checks.sh" "$tmp/does-not-exist.log" >"$log" 2>&1 || rc=$?
	if [ "$rc" -ne 2 ]; then problem "$label" "missing log: exit $rc, expected 2"; fi
	: >"$tmp/empty.log"
	rc=0
	bash "$wt/scripts/m6-exit-checks.sh" "$tmp/empty.log" >"$log" 2>&1 || rc=$?
	if [ "$rc" -ne 2 ]; then problem "$label" "empty log: exit $rc, expected 2"; fi
	m6_log "$tmp/m6.log"
	m6_expect "$label" "good log" 0 'words_ok=1' 'words_hit'
	grep -qF 'sequence=16' "$tmp/b23.log" || problem "$label" "good log: no sequence=16"
	grep -qF 'exitcodes=11' "$tmp/b23.log" || problem "$label" "good log: no exitcodes=11"
	grep -qF 'fail=0' "$tmp/b23.log" || problem "$label" "good log: no fail=0"
	grep -vF 'TestExitCodeTable/wait-3-replaced' "$tmp/m6.log" >"$tmp/m6x.log" && cp "$tmp/m6x.log" "$tmp/m6.log"
	m6_expect "$label" "deleted cell line" 1 'exitcodes=10'
	m6_log "$tmp/m6.log"
	sed 's/--- PASS: TestExitCodeTable\/wait-3-signal/--- FAIL: TestExitCodeTable\/wait-3-signal/' "$tmp/m6.log" >"$tmp/m6x.log" && cp "$tmp/m6x.log" "$tmp/m6.log"
	m6_expect "$label" "failed cell line" 1 'fail=1'
	m6_log "$tmp/m6.log"
	sed 's/TestSection24Sequence\/7-receive /TestSection24Sequence\/6-wake /' "$tmp/m6.log" >"$tmp/m6x.log" && cp "$tmp/m6x.log" "$tmp/m6.log"
	m6_expect "$label" "a repeated step line in place of a missing one" 1 'sequence=15'
	m6_log "$tmp/m6.log"
	sed 's/^ok  .*internal\/e2e.*$/FAIL\tgithub.com\/ericfitz\/agentmesh\/internal\/e2e\t25.000s/' "$tmp/m6.log" >"$tmp/m6x.log" && cp "$tmp/m6x.log" "$tmp/m6.log"
	m6_expect "$label" "a package FAIL with every leaf passing (TestMain teardown)" 1 'pkg_ok=0'
	m6_log "$tmp/m6.log"
	grep -vE '^(PASS|ok )' "$tmp/m6.log" >"$tmp/m6x.log" && cp "$tmp/m6x.log" "$tmp/m6.log"
	m6_expect "$label" "no package ok line" 1 'pkg_ok=0'
	m6_log "$tmp/m6.log"
	printf '\ndm/ is gone in v2\n' >>"$wt/internal/cli/skills/using-agentmesh/SKILL.md"
	m6_expect "$label" "word check" 1 'words_hit' 'words_ok'
	finish "$label"
	revert
}

# --- 24. replaced-exit-code-ignored ----------------------------------------------------
# The Milestone 6 exit's negative halves, Docker-free. Each mutation must fail
# the named test; TestMain of internal/e2e rebuilds the binary from the worktree.
# mutate_file LABEL FILE FROM TO: FROM must occur exactly once in FILE (whole-string count, anchor_once).
mutate_file() {
	local label="$1" file="$2" from="$3" to="$4" f="$wt/$2" content
	anchor_once "$label" "$file" "$from" || return 1
	if anchors_only; then return 1; fi # the caller's then-branch (the test) never runs
	content="$(cat "$f")"
	printf '%s\n' "${content//"$from"/"$to"}" >"$tmp/x" && cp "$tmp/x" "$f"
	if ! grep -qF -- "$to" "$f"; then
		problem "$label" "mutation changed nothing ($to absent from $file)"
		return 1
	fi
}

block_replaced_exit_ignored() {
	local label=replaced-exit-code-ignored log="$tmp/b24.log" f="$wt/internal/cli/exit.go" before after
	begin
	# 1. The replaced exit: `return 3` on the line after the errReplaced case becomes `return 0`.
	if ! anchors_only; then
		before="$(grep -c 'return 0' "$f" || true)"
		awk '{ if (prev ~ /case errors.Is\(err, errReplaced\)/ && $0 ~ /return 3/) { sub(/return 3/, "return 0") } print; prev = $0 }' "$f" >"$tmp/x" && cp "$tmp/x" "$f"
		after="$(grep -c 'return 0' "$f" || true)"
		if [ "$after" -ne $((before + 1)) ]; then
			problem "$label" "exit.go mutation changed nothing (return 0 count $before -> $after)"
		else
			(cd "$wt" && go test -count=1 -v -run '^TestExitCodeTable$/(wait|watch)-3-replaced$' ./internal/e2e/ >"$log" 2>&1) || true
			grep -qF -- '--- FAIL: TestExitCodeTable/wait-3-replaced' "$log" || problem "$label" "log lacks '--- FAIL: TestExitCodeTable/wait-3-replaced': $(tail -n 3 "$log" | tr '\n' ' ')"
			grep -qF -- '--- FAIL: TestExitCodeTable/watch-3-replaced' "$log" || problem "$label" "log lacks '--- FAIL: TestExitCodeTable/watch-3-replaced'"
		fi
	fi
	revert
	# 2. A local Watch that cannot see another connection's send: the in-process
	# notifier replaces the polling one.
	if mutate_file "$label" internal/client/localmode/localmode.go 'n = notify.NewPolling(poll)' 'n, _ = notify.NewMemory(), poll'; then
		if [ "$(grep -c 'notify.NewMemory()' "$wt/internal/client/localmode/localmode.go")" -ne 1 ]; then
			problem "$label" "localmode.go: notify.NewMemory() count is not 1"
		else
			log="$tmp/b24b.log"
			(cd "$wt" && go test -count=1 -run '^TestLocalWatchWakesAcrossConns$' ./internal/client/localmode/ >"$log" 2>&1) || true
			grep -qF -- '--- FAIL' "$log" || problem "$label" "polling mutation: log lacks '--- FAIL': $(tail -n 3 "$log" | tr '\n' ' ')"
		fi
	fi
	revert
	# 3. The harness-gone cause: cancel(nil) maps through cancelCause to
	# errReplaced, so both 4 cells read 3.
	if mutate_file "$label" internal/procs/harness.go 'cancel(ErrHarnessGone)' 'cancel(nil)'; then
		if [ "$(grep -c 'cancel(nil)' "$wt/internal/procs/harness.go")" -ne 1 ] || [ "$(grep -c 'cancel(ErrHarnessGone)' "$wt/internal/procs/harness.go" || true)" -ne 0 ]; then
			problem "$label" "harness.go mutation is not exactly cancel(nil)"
		else
			log="$tmp/b24c.log"
			(cd "$wt" && go test -count=1 -v -run '^TestExitCodeTable$/(wait|watch)-4-harness-gone$' ./internal/e2e/ >"$log" 2>&1) || true
			grep -qF -- '--- FAIL: TestExitCodeTable/wait-4-harness-gone' "$log" || problem "$label" "log lacks '--- FAIL: TestExitCodeTable/wait-4-harness-gone': $(tail -n 3 "$log" | tr '\n' ' ')"
			grep -qF -- '--- FAIL: TestExitCodeTable/watch-4-harness-gone' "$log" || problem "$label" "log lacks '--- FAIL: TestExitCodeTable/watch-4-harness-gone'"
		fi
	fi
	finish "$label"
	revert
}

# --- 25. m8-exit-script-fires ----------------------------------------------------------
# Docker-free. The Milestone 8 exit script on the committed tree: the import
# allowlist, the log counts (derived from a real log, never a literal), the
# word check and its test-file exemption.
# m8_deps_probe LABEL FILE IMPORT WANT: deps_probe over the m8 script.
m8_deps_probe() {
	deps_probe "$1" "$2" "$3" "$4" m8-exit-checks.sh
}

# m8_expect LABEL WANT_RC LOG [WANT...]: run the m8 script on LOG in the
# worktree; the exit status must equal WANT_RC and every WANT line be present.
m8_expect() {
	local label="$1" want_rc="$2" in="$3" rc=0 want out="$tmp/b25.out"
	shift 3
	bash "$wt/scripts/m8-exit-checks.sh" "$in" >"$out" 2>&1 || rc=$?
	if [ "$rc" -ne "$want_rc" ]; then
		problem "$label" "$in: exit $rc, expected $want_rc: $(tail -n 4 "$out" | tr '\n' ' ')"
	fi
	for want in "$@"; do
		grep -qF -- "$want" "$out" || problem "$label" "$in: output lacks '$want': $(tail -n 4 "$out" | tr '\n' ' ')"
	done
}

block_m8_exit_script_fires() {
	local label=m8-exit-script-fires m=github.com/ericfitz/agentmesh log="$tmp/b25z.log" rc=0 real="$tmp/b25-m8.log"
	begin
	if bash "$wt/scripts/m8-exit-checks.sh" --deps-only >"$log" 2>&1; then
		grep -qF 'deps_ok=1' "$log" || problem "$label" "clean tree: exit 0 without deps_ok=1"
	else
		problem "$label" "clean tree: expected exit 0: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	m8_deps_probe "$label" internal/tui/probe_m8.go "$m/internal/bus/local" "deps_violation=$m/internal/tui imports $m/internal/bus/local"
	m8_deps_probe "$label" internal/tui/probe_m8.go "$m/internal/gen" "deps_violation=$m/internal/tui imports $m/internal/gen"
	# internal/filelock is named in no forbidden list anywhere: only an
	# allowlist catches it.
	m8_deps_probe "$label" internal/tui/probe_m8.go "$m/internal/filelock" "deps_violation=$m/internal/tui imports $m/internal/filelock"
	# internal/client is the package cli/tui.go uses and tui itself must not.
	m8_deps_probe "$label" internal/tui/probe_m8.go "$m/internal/client" "deps_violation=$m/internal/tui imports $m/internal/client"
	: >"$tmp/empty.log"
	m8_expect "$label" 2 "$tmp/missing.log"
	m8_expect "$label" 2 "$tmp/empty.log"
	bash "$wt/scripts/m8-exit-checks.sh" >"$log" 2>&1 || rc=$?
	[ "$rc" -eq 2 ] || problem "$label" "no argument: exit $rc, expected 2"
	# TestRunTUIServerProfile is Linux-only, so a host that is not Linux takes the log from the container.
	go_test_linux "$real" -count=1 -v -run '^(TestBothModes|TestNoInboxView|TestRunTUI.*)$' ./internal/tui/ ./internal/cli/ || true
	m8_expect "$label" 0 "$real" modes=2 noinbox=1 cli=2 fail=0 words_ok=1 deps_ok=1
	sed '/TestRunTUIServerProfile/d' "$real" >"$tmp/b25-m8-cli.log"
	m8_expect "$label" 1 "$tmp/b25-m8-cli.log" cli=1
	sed '/TestBothModes\/server/d' "$real" >"$tmp/b25-m8-one.log"
	m8_expect "$label" 1 "$tmp/b25-m8-one.log" modes=1
	sed 's/^\(    --- \)PASS\(: TestBothModes\/local\)/\1FAIL\2/' "$real" >"$tmp/b25-m8-fail.log"
	m8_expect "$label" 1 "$tmp/b25-m8-fail.log" fail=1
	sed '/--- PASS: TestNoInboxView/d' "$real" >"$tmp/b25-m8-noinbox.log"
	m8_expect "$label" 1 "$tmp/b25-m8-noinbox.log" noinbox=0
	# The word check covers production files, comments included.
	printf '// Inbox\n' >>"$wt/internal/tui/doc.go"
	bash "$wt/scripts/m8-exit-checks.sh" "$real" >"$log" 2>&1 && rc=0 || rc=$?
	[ "$rc" -eq 1 ] || problem "$label" "word in doc.go: exit $rc, expected 1"
	if grep -qF 'words_ok=1' "$log"; then problem "$label" "word in doc.go: words_ok=1 printed"; fi
	grep -qF 'doc.go' "$log" || problem "$label" "word in doc.go: match not printed"
	# The word check needs no tool beyond grep: with an rg on PATH that
	# fails, the planted word must still fail the check, never pass it.
	mkdir -p "$tmp/norg"
	printf '#!/bin/sh\necho "rg: not installed" >&2\nexit 127\n' >"$tmp/norg/rg"
	chmod +x "$tmp/norg/rg"
	PATH="$tmp/norg:$PATH" bash "$wt/scripts/m8-exit-checks.sh" "$real" >"$log" 2>&1 && rc=0 || rc=$?
	[ "$rc" -eq 1 ] || problem "$label" "word in doc.go, rg failing: exit $rc, expected 1"
	if grep -qF 'words_ok=1' "$log"; then problem "$label" "word in doc.go, rg failing: words_ok=1 printed"; fi
	grep -qF 'doc.go' "$log" || problem "$label" "word in doc.go, rg failing: match not printed"
	revert
	# internal/cli/tui.go is the word check's second path.
	printf '// tui_name\n' >>"$wt/internal/cli/tui.go"
	bash "$wt/scripts/m8-exit-checks.sh" "$real" >"$log" 2>&1 && rc=0 || rc=$?
	[ "$rc" -eq 1 ] || problem "$label" "word in cli/tui.go: exit $rc, expected 1"
	grep -qF 'cli/tui.go' "$log" || problem "$label" "word in cli/tui.go: match not printed"
	revert
	# A word check that cannot run is exit 2, never a pass.
	mv "$wt/internal/tui" "$tmp/tui-moved"
	bash "$wt/scripts/m8-exit-checks.sh" "$real" >"$log" 2>&1 && rc=0 || rc=$?
	mv "$tmp/tui-moved" "$wt/internal/tui"
	[ "$rc" -eq 2 ] || problem "$label" "word check without internal/tui: exit $rc, expected 2"
	if grep -qF 'words_ok=1' "$log"; then problem "$label" "word check without internal/tui: words_ok=1 printed"; fi
	# Test files are out of scope.
	printf '// inbox\n' >>"$wt/internal/tui/run_test.go"
	m8_expect "$label" 0 "$real" words_ok=1
	finish "$label"
	revert
}

# --- 26. tui-hint-mutation ---------------------------------------------------------------
# Three mutations of the TUI's client, each of which a test must catch.
# Each mutation goes through a temp file and cp; the test runs under a 300 s alarm.
block_tui_hint_mutation() {
	local label=tui-hint-mutation log="$tmp/b26.log" f rc=0 before after
	begin
	# (1) the receive path
	f="$wt/internal/tui/run.go"
	before="$(grep -c 'go c\.receiveLoop(' "$f" || true)"
	sed '/go c\.receiveLoop(/d' "$f" >"$tmp/x" && cp "$tmp/x" "$f"
	if [ "$before" -ne 1 ] || [ "$(grep -c 'receiveLoop(' "$f" || true)" -ne 0 ]; then
		problem "$label" "mutation 1 changed nothing"
	else
		(cd "$wt" && perl -e 'alarm 300; exec @ARGV' go test -count=1 -v -run '^TestBothModes$' ./internal/tui/ >"$log" 2>&1) && rc=0 || rc=$?
		if [ "$rc" -eq 142 ] || [ "$rc" -eq 124 ]; then problem "$label" "mutation 1: test timed out"; fi
		grep -qF -- '--- FAIL: TestBothModes/local' "$log" || problem "$label" "mutation 1: lacks FAIL local: $(tail -n 3 "$log" | tr '\n' ' ')"
		grep -qF -- '--- FAIL: TestBothModes/server' "$log" || problem "$label" "mutation 1: lacks FAIL server: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	revert
	# (2) the session hint on the wire
	f="$wt/internal/tui/client.go"
	sed 's/^const sessionHint = "tui"$/const sessionHint = ""/' "$f" >"$tmp/x" && cp "$tmp/x" "$f"
	if [ "$(grep -c 'sessionHint = ""' "$f" || true)" -ne 1 ]; then
		problem "$label" "mutation 2 changed nothing"
	else
		(cd "$wt" && perl -e 'alarm 300; exec @ARGV' go test -count=1 -v -run '^TestBothModes$' ./internal/tui/ >"$log" 2>&1) && rc=0 || rc=$?
		if [ "$rc" -eq 142 ] || [ "$rc" -eq 124 ]; then problem "$label" "mutation 2: test timed out"; fi
		grep -qF -- '--- FAIL: TestBothModes/local' "$log" || problem "$label" "mutation 2: lacks FAIL local: $(tail -n 3 "$log" | tr '\n' ' ')"
		grep -qF -- '--- FAIL: TestBothModes/server' "$log" || problem "$label" "mutation 2: lacks FAIL server: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	revert
	# (3) own echo on Receive
	before="$(grep -c 'IncludeOwn: true' "$f" || true)"
	sed 's|IncludeOwn: true, // receive-own|IncludeOwn: false, // receive-own|' "$f" >"$tmp/x" && cp "$tmp/x" "$f"
	after="$(grep -c 'IncludeOwn: true' "$f" || true)"
	if [ "$((before - after))" -ne 1 ] || [ "$(grep -c 'IncludeOwn: false, // receive-own' "$f" || true)" -ne 1 ]; then
		problem "$label" "mutation 3 changed nothing"
	else
		(cd "$wt" && perl -e 'alarm 300; exec @ARGV' go test -count=1 -run '^TestReceiveLoopIncludesOwnSends$' ./internal/tui/ >"$log" 2>&1) && rc=0 || rc=$?
		grep -qF -- '--- FAIL' "$log" || problem "$label" "mutation 3: lacks '--- FAIL': $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	finish "$label"
	revert
}

# --- 29. access-rule-sites-fires ---------------------------------------------------------
# Docker-free. TestAccessRuleSites (internal/core/access/sites_test.go) must
# pass on the clean tree and fail, naming the site, for one mutation per
# clause (issue #19): a condition in an unlisted function (the accesscheck plan's
# channels.go Delete and stophook.go checks), one more and one fewer occurrence
# in a listed function, a flag read outside a condition, ACL( on a receiver not
# named tx, a three-argument ACL( call, a package-level initializer, and a flag
# filter in the sqlstore SQL.
# sites_probe LABEL N FILE FROM TO WANT: replace the exact text FROM (exactly
# once in FILE) with TO, or append TO when FROM is empty, then require FAIL and
# WANT in the gate's log.
sites_probe() {
	local label="$1" n="$2" file="$3" from="$4" to="$5" want="$6" log="$tmp/b29.log" f="$wt/$3" content
	if anchors_only; then
		if [ -n "$from" ]; then anchor_once "$label" "$file" "$from" || true; fi
		return 0
	fi
	if [ -z "$from" ]; then
		printf '\n%s\n' "$to" >>"$f"
	elif ! anchor_once "$label" "$file" "$from"; then
		return 0
	else
		content="$(cat "$f")"
		printf '%s\n' "${content//"$from"/"$to"}" >"$tmp/x" && cp "$tmp/x" "$f"
	fi
	if ! grep -qF -- "${to%%$'\n'*}" "$f"; then
		problem "$label" "mutation $n changed nothing in $file"
	else
		(cd "$wt" && go test -count=1 -run '^TestAccessRuleSites$' ./internal/core/access/ >"$log" 2>&1) || true
		grep -qF -- '--- FAIL: TestAccessRuleSites' "$log" || problem "$label" "mutation $n: lacks '--- FAIL: TestAccessRuleSites': $(tail -n 3 "$log" | tr '\n' ' ')"
		grep -qF -- "$want" "$log" || problem "$label" "mutation $n: log lacks '$want': $(grep -F "$file" "$log" | head -n 3 | tr '\n' ' ')"
	fi
	revert
}

block_access_rule_sites_fires() {
	local label=access-rule-sites-fires log="$tmp/b29z.log" c=internal/core/channels/channels.go
	begin
	if ! anchors_only && ! (cd "$wt" && go test -count=1 -run '^TestAccessRuleSites$' ./internal/core/access/ >"$log" 2>&1); then
		problem "$label" "clean tree: expected PASS: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	sites_probe "$label" 1 "$c" 'if err := protected(ch, "deleted"); err != nil {' \
		'if p.Admin { return nil }
		if err := protected(ch, "deleted"); err != nil {' \
		"$c Delete: mentions Admin (1, none allowed)"
	sites_probe "$label" 2 internal/cli/stophook.go 'names = append(names, c.Channel)' \
		'if c.Kind == bus.KindMemory { continue }
		names = append(names, c.Channel)' \
		'internal/cli/stophook.go stopHookWork: mentions MemoryKind (1, none allowed)'
	sites_probe "$label" 3 "$c" 'scope := p.Scope' \
		'scope := p.Scope
		if p.Scope == "probe" { return nil }' \
		"$c Create: mentions Scope 5 times, 4 allowed"
	sites_probe "$label" 4 "$c" '}{"create_channel", in.Name, kind, acl, in.Scope}' \
		'}{"create_channel", in.Name, kind, acl, ""}' \
		"$c Create: mentions Scope 3 times, the allowlist holds 4"
	sites_probe "$label" 5 "$c" '' \
		'func probeAdmin(p access.Principal) bool { ok := p.Admin; return ok }' \
		"$c probeAdmin: mentions Admin (1, none allowed)"
	sites_probe "$label" 6 "$c" '' \
		'func probeACL(ctx context.Context, t store.Tx) error { _, err := t.ACL(ctx, 1); return err }' \
		"$c probeACL: calls ACL( (1, none allowed)"
	sites_probe "$label" 10 "$c" '' \
		'func (s Service) probeServiceACL(ctx context.Context) error { _, err := s.ACL(ctx, "pat", "general"); return err }' \
		"$c probeServiceACL: calls ACL( (1, none allowed)"
	sites_probe "$label" 7 "$c" '' \
		'var probeInit = func(p access.Principal) bool { return p.Admin }' \
		"$c <init:probeInit>: mentions Admin (1, none allowed)"
	sites_probe "$label" 8 internal/store/sqlstore/acl.go \
		'FROM channel_acl WHERE channel_id = ? ORDER BY id' \
		'FROM channel_acl WHERE channel_id = ? AND can_read = TRUE ORDER BY id' \
		'internal/store/sqlstore/acl.go ACL: SQL filters on can_* (1, none allowed)'
	sites_probe "$label" 9 internal/store/sqlstore/identities.go '' \
		'const probeAdmins = "SELECT name FROM identities" +
	" WHERE is_admin"' \
		'internal/store/sqlstore/identities.go <init:probeAdmins>: SQL filters on is_admin (1, none allowed)'
	finish "$label"
	revert
}

# --- 30. postgres-budget-physical-measure ---------------------------------------------
# The Postgres budget is the logical sum, not the disk size. A physical measure
# under bloat (autovacuum off, rows deleted but not vacuumed) never falls below
# the budget, so the sweep would empty the bus. The regression test must fail.
block_postgres_budget_physical_measure() {
	# `_ = logical;` keeps the mutated file compiling (logical would be unused).
	mutate_block postgres-budget-physical-measure internal/store/postgres/space.go \
		'return store.Usage{Bytes: logical, DiskBytes: disk, Logical: true}, nil' \
		'_ = logical; return store.Usage{Bytes: disk, DiskBytes: disk, Logical: true}, nil' \
		TestMaintenanceBudgetEvictionUnderBloat \
		'--- FAIL: TestMaintenanceBudgetEvictionUnderBloat/postgres'
}

# --- 31. eviction-message-floor-removed ------------------------------------------------
# The floors hold under any pressure: without the one-hour message floor the
# budget sweep deletes a burst younger than an hour, on both engines.
block_eviction_message_floor_removed() {
	# `now + 1` because the cutoff compare is strict: the cutoff must exceed now for a message created at now to be deleted.
	mutate_block eviction-message-floor-removed internal/core/budget.go \
		'		MessageBefore:      now - MessageFloorHours*msPerHour,' \
		'		MessageBefore:      now + 1,' \
		TestMaintenanceEvictionFloors \
		'--- FAIL: TestMaintenanceEvictionFloors/sqlite' \
		'--- FAIL: TestMaintenanceEvictionFloors/postgres'
}

# --- 32. agent-status-rules ------------------------------------------------------------
# agent status: the SetStatus clauses of decide (Task 2) and the core's call of it (Task 5)
# Docker-free. Each clause of the Identity/SetStatus rule in
# internal/core/access/decide.go must be pinned by TestDecideSetStatus.
# mutate_unit_block LABEL FILE FROM TO PKG RUN WANT: replace the anchor FROM
# (exactly once in FILE) with TO in the worktree, require the change, run the
# named unit test in PKG and require '--- FAIL: WANT' (and, when given, the
# text EXTRA) in its log.
mutate_unit_block() {
	local label="$1" file="$2" from="$3" to="$4" pkg="$5" run="$6" want="$7" extra="${8:-}"
	local log="$tmp/$label.log" f="$wt/$file" content
	begin
	if ! anchor_once "$label" "$file" "$from"; then
		: # the problem is recorded
	elif anchors_only; then
		: # the anchor is the whole check in this mode
	else
		content="$(cat "$f")"
		printf '%s\n' "${content//"$from"/"$to"}" >"$tmp/x" && cp "$tmp/x" "$f"
		if ! grep -qF -- "$to" "$f"; then
			problem "$label" "mutation changed nothing ($to absent from $file)"
		else
			(cd "$wt" && go test -count=1 -p 1 -v -run "$run" "$pkg" >"$log" 2>&1) || true
			grep -qF -- "--- FAIL: $want" "$log" || problem "$label" "log lacks '--- FAIL: $want': $(tail -n 3 "$log" | tr '\n' ' ')"
			if [ -n "$extra" ]; then grep -qF -- "$extra" "$log" || problem "$label" "log lacks '$extra'"; fi
		fi
	fi
	finish "$label"
	revert
}

block_agent_status_rules_fire() {
	mutate_unit_block status-agent-clause-ignored internal/core/access/decide.go \
		'if p.Kind != store.IdentityAgent {' 'if false {' \
		./internal/core/access/ '^TestDecideSetStatus$' TestDecideSetStatus/human_refused
	mutate_unit_block status-owner-clause-ignored internal/core/access/decide.go \
		'if f.Name != p.Name {' 'if false {' \
		./internal/core/access/ '^TestDecideSetStatus$' TestDecideSetStatus/another_identity_refused
	mutate_unit_block status-core-check-skipped internal/core/statuses/statuses.go \
		'if err := s.Access.Require(ctx, tx, p, access.Identity{Name: p.Name}, access.SetStatus); err != nil {' \
		'if err := error(nil); err != nil {' \
		./internal/conformance/bus/ '^TestAgentStatusAccess$/sqlite' TestAgentStatusAccess/sqlite/human_set_refused
}

# --- 33. m10-deps-rule-fires ----------------------------------------------------------
# Docker-free. scripts/m10-exit-checks.sh --deps-only guards the MCP-only binary:
# the clean tree passes with 14 modules, a probe that pulls local mode, a Store
# engine or an unlisted module into the binary fails naming it, a direct
# internal/cli import by internal/mcpcli fails (the other direct bans are m6's
# consumer group), and the one allowed core edge (internal/core/notify) stays
# allowed under m10. The log form refuses a
# missing log, and its counts on a synthetic log (a deleted, failed or repeated
# leaf line and a package FAIL) are checked.
# open note: mcp-only-client 9
M10_LEAVES=(1-check-reach 2-register-from-token-file 3-register-again 4-check-identity 5-config 6-serve-stdio 7-register-without-token 8-check-unregistered-key 9-no-local-mode)

M10_HELP_LEAVES=(overview connect register configure verify troubleshoot)

# m10_log FILE: a synthetic e2e log with the nine TestMCPOnly and the six
# TestHelpExamples leaf lines.
m10_log() {
	local f="$1" n
	: >"$f"
	printf '=== RUN   TestMCPOnly\n--- PASS: TestMCPOnly (2.00s)\n' >>"$f"
	for n in "${M10_LEAVES[@]}"; do printf '    --- PASS: TestMCPOnly/%s (0.00s)\n' "$n" >>"$f"; done
	printf '=== RUN   TestHelpExamples\n--- PASS: TestHelpExamples (1.00s)\n' >>"$f"
	for n in "${M10_HELP_LEAVES[@]}"; do printf '    --- PASS: TestHelpExamples/%s (0.00s)\n' "$n" >>"$f"; done
	printf 'PASS\nok  \tgithub.com/ericfitz/agentmesh/internal/e2e\t25.000s\n' >>"$f"
}

# m10_expect LABEL WHAT WANT_RC PRESENT: runs the log form of the script on
# $tmp/m10.log, matching its output with grep -qF.
m10_expect() {
	local label="$1" what="$2" want_rc="$3" present="$4" log="$tmp/b33l.log" rc=0
	bash "$wt/scripts/m10-exit-checks.sh" "$tmp/m10.log" >"$log" 2>&1 || rc=$?
	if [ "$rc" -ne "$want_rc" ]; then problem "$label" "$what: exit $rc, expected $want_rc: $(tail -n 3 "$log" | tr '\n' ' ')"; fi
	grep -qF -- "$present" "$log" || problem "$label" "$what: output lacks '$present': $(tail -n 4 "$log" | tr '\n' ' ')"
}

block_m10_deps_rule_fires() {
	local label=m10-deps-rule-fires m=github.com/ericfitz/agentmesh log="$tmp/b33z.log" rc
	begin
	if bash "$wt/scripts/m10-exit-checks.sh" --deps-only >"$log" 2>&1; then
		grep -qF 'deps_ok=1' "$log" || problem "$label" "clean tree: exit 0 without deps_ok=1"
		grep -qF 'modules=14' "$log" || problem "$label" "clean tree: output lacks modules=14: $(tail -n 3 "$log" | tr '\n' ' ')"
	else
		problem "$label" "clean tree: expected exit 0: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	deps_probe "$label" internal/mcpcli/probe_m10.go "$m/internal/client/localmode" "deps_violation=$m/internal/client/localmode [rule transitive]" m10-exit-checks.sh
	deps_probe "$label" internal/client/probe_m10.go "$m/internal/store/sqlite" "deps_violation=$m/internal/store/sqlite [rule transitive]" m10-exit-checks.sh
	deps_probe "$label" internal/mcpcli/probe_m10.go github.com/jmoiron/sqlx "module_violation=github.com/jmoiron/sqlx" m10-exit-checks.sh
	printf 'package mcpcli\n\nimport _ "%s"\n' "$m/internal/core/notify" >"$wt/internal/mcpcli/probe_m10.go"
	rc=0
	bash "$wt/scripts/m10-exit-checks.sh" --deps-only >"$log" 2>&1 || rc=$?
	if [ "$rc" -ne 0 ]; then problem "$label" "internal/core/notify probe: exit $rc, expected 0: $(tail -n 3 "$log" | tr '\n' ' ')"; fi
	rm -f "$wt/internal/mcpcli/probe_m10.go"
	deps_probe "$label" internal/mcpcli/probe_m10.go "$m/internal/cli" "deps_violation=$m/internal/mcpcli imports $m/internal/cli [rule direct]" m10-exit-checks.sh
	for args in "" "a.log b.log" "--deps-only extra"; do
		rc=0
		# shellcheck disable=SC2086 # the cases are word lists
		bash "$wt/scripts/m10-exit-checks.sh" $args >"$log" 2>&1 || rc=$?
		if [ "$rc" -ne 2 ]; then problem "$label" "arguments '$args': exit $rc, expected 2 (usage)"; fi
		grep -qF 'usage:' "$log" || problem "$label" "arguments '$args': no usage line: $(tail -n 2 "$log" | tr '\n' ' ')"
	done
	rc=0
	bash "$wt/scripts/m10-exit-checks.sh" "$tmp/does-not-exist.log" >"$log" 2>&1 || rc=$?
	if [ "$rc" -ne 2 ]; then problem "$label" "missing log: exit $rc, expected 2"; fi
	grep -qF "$tmp/does-not-exist.log" "$log" || problem "$label" "missing log: message does not name the path: $(tail -n 2 "$log" | tr '\n' ' ')"
	: >"$tmp/empty10.log"
	rc=0
	bash "$wt/scripts/m10-exit-checks.sh" "$tmp/empty10.log" >"$log" 2>&1 || rc=$?
	if [ "$rc" -ne 2 ]; then problem "$label" "empty log: exit $rc, expected 2"; fi
	m10_log "$tmp/m10.log"
	m10_expect "$label" "good log" 0 'mcponly=9'
	grep -qF 'help=6' "$tmp/b33l.log" || problem "$label" "good log: no help=6"
	grep -qF 'deps_ok=1' "$tmp/b33l.log" || problem "$label" "good log: no deps_ok=1"
	grep -vF 'TestMCPOnly/5-config' "$tmp/m10.log" >"$tmp/m10x.log" && cp "$tmp/m10x.log" "$tmp/m10.log"
	m10_expect "$label" "deleted leaf line" 1 'mcponly=8'
	m10_log "$tmp/m10.log"
	sed 's/--- PASS: TestMCPOnly\/6-serve-stdio/--- FAIL: TestMCPOnly\/6-serve-stdio/' "$tmp/m10.log" >"$tmp/m10x.log" && cp "$tmp/m10x.log" "$tmp/m10.log"
	m10_expect "$label" "failed leaf line" 1 'fail=1'
	m10_log "$tmp/m10.log"
	sed 's/TestMCPOnly\/7-register-without-token /TestMCPOnly\/6-serve-stdio /' "$tmp/m10.log" >"$tmp/m10x.log" && cp "$tmp/m10x.log" "$tmp/m10.log"
	m10_expect "$label" "a repeated leaf line in place of a missing one" 1 'mcponly=8'
	m10_log "$tmp/m10.log"
	grep -vF 'TestHelpExamples/verify' "$tmp/m10.log" >"$tmp/m10x.log" && cp "$tmp/m10x.log" "$tmp/m10.log"
	m10_expect "$label" "deleted help leaf line" 1 'help=5'
	m10_log "$tmp/m10.log"
	sed 's/--- PASS: TestHelpExamples\/register/--- FAIL: TestHelpExamples\/register/' "$tmp/m10.log" >"$tmp/m10x.log" && cp "$tmp/m10x.log" "$tmp/m10.log"
	m10_expect "$label" "failed help leaf line" 1 'fail=1'
	m10_log "$tmp/m10.log"
	sed 's/TestHelpExamples\/connect /TestHelpExamples\/overview /' "$tmp/m10.log" >"$tmp/m10x.log" && cp "$tmp/m10x.log" "$tmp/m10.log"
	m10_expect "$label" "a repeated help leaf line in place of a missing one" 1 'help=5'
	m10_log "$tmp/m10.log"
	sed 's/^ok  .*internal\/e2e.*$/FAIL\tgithub.com\/ericfitz\/agentmesh\/internal\/e2e\t25.000s/' "$tmp/m10.log" >"$tmp/m10x.log" && cp "$tmp/m10x.log" "$tmp/m10.log"
	m10_expect "$label" "a package FAIL with every leaf passing" 1 'pkg_ok=0'
	m10_log "$tmp/m10.log"
	printf 'FAIL\tgithub.com/ericfitz/agentmesh/internal/e2e\t25.000s\n' >>"$tmp/m10.log"
	m10_expect "$label" "the ok line kept and a package FAIL line added" 1 'pkg_ok=0'
	finish "$label"
	revert
}

# --- 34. wire-roundtrip-fires ---------------------------------------------------------
# issue #29: TestWireRoundTrip (internal/server/wire_roundtrip_test.go) pairs every
# generated wire type with its two converters. Docker-free; mutating
# internal/gen/gen.go in the worktree is the same move as block 3. Each mutation
# must turn the named subtest red: an unmapped generated member, a converter line
# dropped, a generated type nobody pairs or excepts, and a stale exception.
block_wire_roundtrip_fires() {
	mutate_unit_block wire-gen-field-unmapped internal/gen/gen.go \
		'type Session struct {' \
		$'type Session struct {\n\tExtra *string `json:"extra,omitempty"`' \
		./internal/server/ '^TestWireRoundTrip$' TestWireRoundTrip/Session
	mutate_unit_block wire-converter-line-dropped internal/server/convert.go \
		'ReplyTo: m.ReplyTo, MemoryId: m.MemoryID, Revision: m.Revision,' \
		'ReplyTo: m.ReplyTo, Revision: m.Revision,' \
		./internal/server/ '^TestWireRoundTrip$' TestWireRoundTrip/Message
	mutate_unit_block wire-gen-type-unpaired internal/gen/gen.go \
		'type BridgeState string' \
		$'type Extra struct {\n\tA string\n}\n\ntype BridgeState string' \
		./internal/server/ '^TestWireRoundTrip$' TestWireRoundTrip/coverage \
		'generated type Extra is neither paired nor excepted'
	mutate_unit_block wire-exception-stale internal/server/wire_roundtrip_test.go \
		'var exceptions = map[string]exception{' \
		$'var exceptions = map[string]exception{\n\t"gen:Session.Nope": {Reason: "stale"},' \
		./internal/server/ '^TestWireRoundTrip$' TestWireRoundTrip/exceptions
	mutate_unit_block wire-bus-field-unmapped internal/bus/sessions.go \
		'type ReceiveInput struct {' \
		$'type ReceiveInput struct {\n\tExtra string' \
		./internal/server/ '^TestWireRoundTrip$' TestWireRoundTrip/ReceiveRequestObject
}

# --- 35. tool-coverage-fires ----------------------------------------------------------
# issue #29: TestToolCoverage (internal/mcpserver/coverage_test.go) walks every MCP
# tool handler to the Bus methods it calls and checks every bus struct member those
# methods reach against busMembers. Docker-free. A bus member nobody classified, a
# Bus call the table does not list, and a stale table entry must each turn the named
# subtest red. (ReceiveInput, not PeekInput: no tool calls Peek, so PeekInput is
# never collected.)
block_tool_coverage_fires() {
	mutate_unit_block tool-bus-member-unlisted internal/bus/sessions.go \
		'type ReceiveInput struct {' \
		$'type ReceiveInput struct {\n\tExtra string' \
		./internal/mcpserver/ '^TestToolCoverage$' TestToolCoverage/members
	mutate_unit_block tool-call-unlisted internal/mcpserver/server.go \
		'h, err := b.Health(ctx)' \
		$'h, err := b.Health(ctx)\n\t\t\t\t_, _ = b.Status(ctx)' \
		./internal/mcpserver/ '^TestToolCoverage$' TestToolCoverage/calls
	mutate_unit_block tool-member-entry-stale internal/mcpserver/coverage_test.go \
		'"ReceiveInput": {' \
		'"ReceiveInput": {"Nope": "used",' \
		./internal/mcpserver/ '^TestToolCoverage$' TestToolCoverage/members
	mutate_unit_block tool-bus-passed-as-argument internal/mcpserver/server.go \
		'h, err := b.Health(ctx)' \
		$'h, err := b.Health(ctx)\n\t\t\t\t_ = fmt.Sprint(b)' \
		./internal/mcpserver/ '^TestToolCoverage$' TestToolCoverage/aliases
	mutate_unit_block tool-bus-method-as-value internal/mcpserver/server.go \
		'h, err := b.Health(ctx)' \
		$'h, err := b.Health(ctx)\n\t\t\t\t_ = b.Status' \
		./internal/mcpserver/ '^TestToolCoverage$' TestToolCoverage/aliases
	mutate_unit_block tool-bus-aliased internal/mcpserver/server.go \
		'h, err := b.Health(ctx)' \
		$'h, err := b.Health(ctx)\n\t\t\t\tbb := b\n\t\t\t\t_ = bb' \
		./internal/mcpserver/ '^TestToolCoverage$' TestToolCoverage/aliases
	mutate_unit_block tool-bus-returned internal/mcpserver/server.go \
		'h, err := b.Health(ctx)' \
		$'h, err := b.Health(ctx)\n\t\t\t\t_ = func() bus.Bus { return b }' \
		./internal/mcpserver/ '^TestToolCoverage$' TestToolCoverage/aliases
	mutate_unit_block tool-bus-param-renamed internal/mcpserver/sessions.go \
		'f func(b bus.Bus, id string) (T, error)) (T, error) {' \
		'f func(bb bus.Bus, id string) (T, error)) (T, error) {' \
		./internal/mcpserver/ '^TestToolCoverage$' TestToolCoverage/aliases
}

# --- 36. error-responses-fire ---------------------------------------------------------
# issue #33: the code-to-status table (TestStatusTable), the per-operation table
# (TestOperationErrorTable), the Retry-After header, the rate_limited constructor rule,
# the strict unrouted-request assertion and the response validation wiring must each
# turn red under one mutation. Spec mutations regenerate internal/gen in the worktree
# first (mutate_spec_block), because the tests read the embedded document, not the YAML.
# Docker-free except the two inproc conformance runs, which use the ambient Postgres
# like block 7 (or testcontainers).

# mutate_spec_block LABEL SCOPE FROM TO PKG RUN WANT [EXTRA]: mutate api/openapi.yaml inside one
# scope and regenerate internal/gen (both oapi-codegen configs) in $wt before the test.
# SCOPE is a line of the file ("operationId: <id>" matches as a substring, a component key
# such as "    TooManyRequests:" too) and must occur once; the span runs from that line to
# the next line that is an operation method key (4 spaces), a path or top-level section
# (2 spaces), or a top-level key, or to the end of the file. FROM must occur exactly once
# in the span (whole-string count by length arithmetic, so a multi-line FROM works) and is
# replaced by TO in that span only. A regeneration failure is a problem, not a skip.
mutate_spec_block() {
	local label="$1" scope="$2" from="$3" to="$4" pkg="$5" run="$6" want="$7" extra="${8:-}"
	local log="$tmp/$label.log" f="$wt/api/openapi.yaml" start end total span rest n
	begin
	anchor_count=$((anchor_count + 1))
	file_present "$label" api/openapi.yaml || { finish "$label"; return 0; }
	start="$(awk -v s="$scope" 'index($0, s) { print NR }' "$f")"
	if [ -z "$start" ] || [ "$(printf '%s\n' "$start" | wc -l | tr -d ' ')" -ne 1 ]; then
		problem "$label" "scope not exactly once in api/openapi.yaml: $scope"
		finish "$label"
		revert
		return
	fi
	total="$(wc -l <"$f" | tr -d ' ')"
	end="$(awk -v st="$start" 'NR > st && ($0 ~ /^    [A-Za-z]+:$/ || $0 ~ /^  [^ ].*:$/ || $0 ~ /^[a-z]+:/) { print NR; exit }' "$f")"
	[ -n "$end" ] || end=$((total + 1))
	span="$(sed -n "${start},$((end - 1))p" "$f"; printf x)"
	span="${span%x}"
	rest="${span//"$from"/}"
	n=$(((${#span} - ${#rest}) / ${#from}))
	if [ "$n" -ne 1 ]; then
		problem "$label" "anchor occurs $n times (want 1) in the span of '$scope': $from"
	elif anchors_only; then
		: # the scope and the anchor are the whole check in this mode
	else
		{
			sed -n "1,$((start - 1))p" "$f"
			printf '%s' "${span/"$from"/"$to"}"
			sed -n "${end},\$p" "$f"
		} >"$tmp/x" && cp "$tmp/x" "$f"
		if cmp -s "$f" <(git -C "$wt" show HEAD:api/openapi.yaml); then
			problem "$label" "mutation changed nothing in api/openapi.yaml"
		elif ! (cd "$wt" && go tool oapi-codegen -config api/oapi-codegen.yaml api/openapi.yaml && go tool oapi-codegen -config api/oapi-codegen-spec.yaml api/openapi.yaml) >"$log" 2>&1; then
			problem "$label" "regenerate: $(tail -n 3 "$log" | tr '\n' ' ')"
		else
			(cd "$wt" && go test -count=1 -p 1 -v -run "$run" "$pkg" >"$log" 2>&1) || true
			grep -qF -- "--- FAIL: $want" "$log" || problem "$label" "log lacks '--- FAIL: $want': $(tail -n 3 "$log" | tr '\n' ' ')"
			if [ -n "$extra" ]; then grep -qF -- "$extra" "$log" || problem "$label" "log lacks '$extra'"; fi
		fi
	fi
	finish "$label"
	revert
}

# inproc_mutation_block LABEL FILE FROM TO TEST WANT...: mutate_block with the remote Bus
# over the in-process transport (the run of block 11).
inproc_mutation_block() {
	AGENTMESH_BUS_TRANSPORT=inproc mutate_block "$@"
}

block_error_responses_fire() {
	mutate_spec_block spec-status-undeclared 'operationId: sendMessage' \
		$'        "429":\n          $ref: "#/components/responses/TooManyRequests"\n' '' \
		./internal/server/ '^TestOperationErrorTable$' TestOperationErrorTable/sendMessage
	# shellcheck disable=SC2016 # the anchors are literal YAML and Go text
	mutate_spec_block spec-default-restored 'operationId: listChannels' \
		'          $ref: "#/components/responses/ServiceUnavailable"' \
		$'          $ref: "#/components/responses/ServiceUnavailable"\n        default:\n          $ref: "#/components/responses/BadRequest"' \
		./internal/server/ '^TestStatusTable$' TestStatusTable/references
	mutate_spec_block spec-code-narrowed-wrong '    TooManyRequests:' \
		'enum: [rate_limited]' 'enum: [conflict]' \
		./internal/server/ '^TestStatusTable$' TestStatusTable/shared_responses \
		'TooManyRequests (429): code enum [conflict], statusTable says [rate_limited]'
	mutate_spec_block spec-retry-after-optional '    TooManyRequests:' \
		'required: true' 'required: false' \
		./internal/server/ '^TestStatusTable$' TestStatusTable/shared_responses \
		'TooManyRequests: Retry-After is not required'
	mutate_unit_block status-for-wrong internal/server/problem.go \
		'return http.StatusTooManyRequests' 'return http.StatusConflict' \
		./internal/server/ '^TestStatusTable$' TestStatusTable/status_for
	mutate_unit_block table-entry-spec-lacks internal/server/status_table_test.go \
		'"listChannels": {},' '"listChannels": {bus.CodeRateLimited},' \
		./internal/server/ '^TestOperationErrorTable$' TestOperationErrorTable/listChannels
	# responseError and the one-second floor in writeProblemBody both set the header, so the
	# mutation deletes it just before WriteHeader: every 429 answers header-less.
	mutate_unit_block retry-after-header-dropped internal/server/problem.go \
		'	w.WriteHeader(p.Status)' $'	w.Header().Del("Retry-After")\n	w.WriteHeader(p.Status)' \
		./internal/server/ '^TestRateLimitedRetryAfterHeader$' TestRateLimitedRetryAfterHeader
	mutate_unit_block problem-status-mismatch internal/server/problem.go \
		'w.WriteHeader(p.Status)' 'w.WriteHeader(p.Status + 1)' \
		./internal/server/ '^TestWriteProblemStatusMatches$' TestWriteProblemStatusMatches
	mutate_unit_block rate-limited-site-unwrapped internal/core/messaging/send.go \
		'		return core.AppendInput{}, 0, core.RateLimited(wait, "send_messages_per_second rate limit exceeded for %s", pl.p.Name)' \
		$'		_ = core.E(bus.CodeRateLimited, "x")\n		return core.AppendInput{}, 0, core.RateLimited(wait, "send_messages_per_second rate limit exceeded for %s", pl.p.Name)' \
		./internal/core/ '^TestRateLimitedSites$' TestRateLimitedSites
	# a strict env.raw request on a mistyped path is counted as unrouted and fails the test
	# shellcheck disable=SC2016
	mutate_unit_block strict-raw-unrouted-caught internal/server/channels_test.go \
		'jsonPost(t, "/v1/channels", `{"name":"dflt"}`)' 'jsonPost(t, "/v1/channelz", `{"name":"dflt"}`)' \
		./internal/server/ '^TestCreateChannelACLNilVersusEmpty$' TestCreateChannelACLNilVersusEmpty \
		'matched no operation of the document'
	# the header's absence reaches the inproc suite through respcheck (header required: true)
	inproc_mutation_block retry-after-unvalidated internal/server/problem.go \
		'	w.WriteHeader(p.Status)' $'	w.Header().Del("Retry-After")\n	w.WriteHeader(p.Status)' \
		TestSendRateLimited '--- FAIL: TestSendRateLimited' 'Retry-After'
	# the one helper every inproc client goes through hands back the unwrapped transport
	inproc_mutation_block respcheck-unwired internal/conformance/bus/main_test.go \
		'return check.Transport(countEmptySegment{server.InProcessTransport(handlerFor(h), identity)}, respcheck.Report(h.t))' \
		'return countEmptySegment{server.InProcessTransport(handlerFor(h), identity)}' \
		TestInprocResponseCheckWired '--- FAIL: TestInprocResponseCheckWired'
}

# --- 37. spec-bounds-fire --------------------------------------------------------------
# issue #34: every request field carries its bound (TestSpecBounds pins the spec to the Go
# constants, TestValidatorRefusesOverBound the validator's refusal, TestOverBoundRefused the
# core's). Mutations 1 to 8 and 11 to 13 are Docker-free; 9 and 10 run the conformance suite on
# the local transport (they set AGENTMESH_BUS_TRANSPORT=local: the validator would answer first
# on inproc) and need Docker or the ambient Postgres like blocks 9 to 11. The spec anchors are written
# against the committed text of api/openapi.yaml, scoped to SendRequest so each occurs once.
block_spec_bounds_fire() {
	local sub=TestSpecBounds/schemas/SendRequest.subject
	mutate_spec_block spec-bound-removed '    SendRequest:' \
		$'          maxLength: 200\n' '' \
		./internal/server/ '^TestSpecBounds$' "$sub" 'spec lacks or differs'
	mutate_spec_block spec-bound-changed '    SendRequest:' \
		'maxLength: 200' 'maxLength: 201' \
		./internal/server/ '^TestSpecBounds$' "$sub" 'spec lacks or differs'
	mutate_unit_block go-constant-changed internal/core/rules/status.go \
		'const MaxLineRunes = 200' 'const MaxLineRunes = 201' \
		./internal/server/ '^TestSpecBounds$' "$sub" 'want 201, spec has 200'
	mutate_spec_block spec-field-unlisted '    SendRequest:' \
		$'      properties:\n        subject:' \
		$'      properties:\n        extra:\n          type: string\n          maxLength: 5\n        subject:' \
		./internal/server/ '^TestSpecBounds$' TestSpecBounds/coverage \
		'has no row'
	mutate_unit_block table-row-stale internal/server/spec_bounds_test.go \
		'var bounds = map[string]bound{' \
		$'var bounds = map[string]bound{\n\t"schemas/SendRequest.nope": {MaxLength: n(1), Unit: bytesUnit},' \
		./internal/server/ '^TestSpecBounds$' TestSpecBounds/stale \
		'schemas/SendRequest.nope'
	mutate_spec_block spec-pattern-dropped '    SendRequest:' \
		$'            pattern: ^[A-Za-z0-9-]+(:[A-Za-z0-9-]+)?$\n' '' \
		./internal/server/ '^TestSpecBounds$' 'TestSpecBounds/schemas/SendRequest.tags[]'
	mutate_unit_block ceiling-constant-changed internal/core/config.go \
		'ReceiveCountCeiling = 10000' 'ReceiveCountCeiling = 10001' \
		./internal/server/ '^TestSpecBounds$' TestSpecBounds/schemas/ReceiveRequest.count
	mutate_spec_block description-unit-missing '    SendRequest:' \
		'At most 200 code points.' 'At most 200.' \
		./internal/server/ '^TestSpecBounds$' "$sub" 'description lacks the unit'
	AGENTMESH_BUS_TRANSPORT=local mutate_block core-check-removed internal/core/rules/status.go \
		'if utf8.RuneCountInString(s) > MaxLineRunes {' 'if utf8.RuneCountInString(s) > MaxLineRunes*4 {' \
		TestOverBoundRefused '--- FAIL: TestOverBoundRefused/sqlite/send_subject_runes' \
		'--- FAIL: TestOverBoundRefused/postgres/send_subject_runes'
	AGENTMESH_BUS_TRANSPORT=local mutate_block tags-dedupe-restored internal/core/rules/tags.go \
		$'	if len(tags) > MaxTags {\n		return nil, bus.Errorf(bus.CodeValidation, false, capFmt, MaxTags)\n	}\n' '' \
		TestOverBoundRefused '--- FAIL: TestOverBoundRefused/sqlite/send_tags_duplicates' \
		'--- FAIL: TestOverBoundRefused/postgres/send_tags_duplicates'
	mutate_spec_block validator-bound-loosened '    SendRequest:' \
		'maxLength: 200' 'maxLength: 100000' \
		./internal/server/ '^TestValidatorRefusesOverBound$' TestValidatorRefusesOverBound/schemas/SendRequest.subject \
		"detail lacks the validator's"
	# the probes are generated from the bounds table, so the row is the probe: commented out, the
	# coverage subtest reports a spec bound with no probe
	mutate_unit_block probe-missing internal/server/spec_bounds_test.go \
		'"schemas/SendRequest.subject":' '// "schemas/SendRequest.subject":' \
		./internal/server/ '^TestValidatorRefusesOverBound$' TestValidatorRefusesOverBound/coverage \
		'spec bound with no bounds row'
	# the core's probe list is a shared file: a row dropped from it has neither a probe nor an exception
	mutate_unit_block core-probe-row-dropped internal/conformance/bus/testdata/core_bound_rows.txt \
		'probe schemas/SendRequest.subject send_subject_runes' '# dropped' \
		./internal/server/ '^TestSpecBounds$' TestSpecBounds/core_probes \
		'row schemas/SendRequest.subject has no probe line'
}

# --- 38. spec-validation-fires ---------------------------------------------------------
# issue #32: make spec-lint (vacuum at fail-severity info) is a gate, every operation has a summary
# (TestOperationShape), no route exists outside the document (TestNoRoutesOutsideTheDocument), the
# m4 rule keeps internal/arazzotest out of both binaries and the runner's refusals each have a
# fixture. Docker-free. Mutations 1 to 3 need vacuum 0.36.2 or newer on the PATH (the same as
# make verify).
# mutate_lint_block LABEL FILE FROM TO WANT: replace FROM (exactly once in FILE, whole-string count) with TO,
# run make spec-lint in the worktree and require exit non-zero and the text WANT in its log.
mutate_lint_block() {
	local label="$1" file="$2" from="$3" to="$4" want="$5" log="$tmp/$1.log" rc=0
	begin
	if mutate_file "$label" "$file" "$from" "$to"; then
		lint_run "$label" "$want" "$log"
	fi
	finish "$label"
	revert
}

# mutate_lint_multi LABEL FILE FROM TO WANT: mutate_lint_block for a FROM of several lines (grep -c
# counts a line per alternative, so the count is by length arithmetic, as in mutate_spec_block).
mutate_lint_multi() {
	local label="$1" file="$2" from="$3" to="$4" want="$5" log="$tmp/$1.log" f="$wt/$2" content
	begin
	if ! anchor_once "$label" "$file" "$from"; then
		: # the problem is recorded
	elif anchors_only; then
		: # the anchor is the whole check in this mode
	else
		content="$(cat "$f"; printf x)"
		content="${content%x}"
		printf '%s' "${content/"$from"/"$to"}" >"$tmp/x" && cp "$tmp/x" "$f"
		lint_run "$label" "$want" "$log"
	fi
	finish "$label"
	revert
}

# lint_run LABEL WANT LOG: run make spec-lint in the worktree; require exit non-zero and WANT in LOG.
lint_run() {
	local label="$1" want="$2" log="$3" rc=0
	make -C "$wt" spec-lint >"$log" 2>&1 || rc=$?
	[ "$rc" -ne 0 ] || problem "$label" "spec-lint exited 0 on the mutated file"
	grep -qF -- "$want" "$log" || problem "$label" "log lacks '$want': $(tail -n 3 "$log" | tr '\n' ' ')"
}

# mutate_rm_block LABEL FILE PKG RUN WANT [EXTRA]: delete FILE in the worktree, run the named unit
# test in PKG and require '--- FAIL: WANT' (and, when given, EXTRA) in its log.
mutate_rm_block() {
	local label="$1" file="$2" pkg="$3" run="$4" want="$5" extra="${6:-}" log="$tmp/$1.log"
	begin
	if ! anchor_file "$label" "$file"; then
		: # the problem is recorded
	elif anchors_only; then
		: # the anchor is the file
	else
		rm -f "$wt/$file"
		(cd "$wt" && go test -count=1 -p 1 -v -run "$run" "$pkg" >"$log" 2>&1) || true
		grep -qF -- "--- FAIL: $want" "$log" || problem "$label" "log lacks '--- FAIL: $want': $(tail -n 3 "$log" | tr '\n' ' ')"
		if [ -n "$extra" ]; then grep -qF -- "$extra" "$log" || problem "$label" "log lacks '$extra'"; fi
	fi
	finish "$label"
	revert
}

block_spec_validation_fires() {
	local m=github.com/ericfitz/agentmesh log="$tmp/b38s.log" rc=0
	# a tag without a description is a vacuum error
	mutate_lint_block spec-lint-fires api/openapi.yaml \
		'    description: "GET /v1/health"' '' \
		tag-description
	# -n info is load-bearing: the tag order is not alphabetical, so the informs fire once the rule is on
	mutate_lint_block spec-lint-inform-fires api/vacuum-ruleset.yaml \
		'openapi-tags-alphabetical: off' 'openapi-tags-alphabetical: info' \
		openapi-tags-alphabetical
	begin
	if ! anchors_only; then
		make -C "$wt" spec-lint VACUUM=/nonexistent/vacuum >"$log" 2>&1 || rc=$?
		[ "$rc" -ne 0 ] || problem spec-lint-hint "spec-lint exited 0 with no vacuum"
		grep -qF -- 'vacuum is not installed; run: go install github.com/daveshanley/vacuum@v' "$log" || problem spec-lint-hint "log lacks the install hint: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	finish spec-lint-hint
	mutate_spec_block summary-missing 'operationId: listChannels' \
		'      summary: "List the channels the caller may see"' '' \
		./internal/gen/ '^TestOperationShape$' TestOperationShape/listChannels
	mutate_unit_block stray-route-site internal/server/server.go \
		'	validator := nethttpmiddleware.OapiRequestValidatorWithOptions(' \
		$'	_ = http.NewServeMux()\n	validator := nethttpmiddleware.OapiRequestValidatorWithOptions(' \
		./internal/server/ '^TestNoRoutesOutsideTheDocument$' TestNoRoutesOutsideTheDocument
	begin
	deps_probe m4-arazzotest-rule-fires probe_m4.go "$m/internal/arazzotest" "deps_violation=$m imports $m/internal/arazzotest"
	deps_probe m4-arazzotest-rule-fires cmd/agentmesh-mcponly/probe_m4.go "$m/internal/arazzotest" "deps_violation=$m/cmd/agentmesh-mcponly imports $m/internal/arazzotest"
	deps_probe m4-arazzotest-rule-fires cmd/agentmesh-server/probe_m4.go "$m/internal/arazzotest" "deps_violation=$m/cmd/agentmesh-server imports $m/internal/arazzotest"
	finish m4-arazzotest-rule-fires
	mutate_rm_block arazzo-refusal-fixture-missing internal/arazzotest/testdata/refuse-operation-path.arazzo.yaml \
		./internal/arazzotest/ '^TestRefusalCoverage$' TestRefusalCoverage 'refusals table names'
	# fixture 2 (issue #32, decision 4): the runner still starts, the handlers see no bridge
	mutate_unit_block slack-fixture-fires internal/server/cmd/serve.go \
		'		bridges = br' '		bridges = nil' \
		./internal/e2e/ '^TestSlackBridgeFixture$' TestSlackBridgeFixture 'the Slack bridge is not configured'
	# the document's criteria are live: a wrong literal in workflow 1 fails its subtest (CriteriaError: 'criterion ... failed')
	# shellcheck disable=SC2016 # the anchors are literal Arazzo text
	mutate_unit_block arazzo-criteria-fire api/arazzo.yaml \
		$'          - condition: $response.body#/token_type == "Bearer"\n        outputs:\n          access_token: $response.body#/access_token\n          expires_in: $response.body#/expires_in' \
		$'          - condition: $response.body#/token_type == "Basic"\n        outputs:\n          access_token: $response.body#/access_token\n          expires_in: $response.body#/expires_in' \
		./internal/e2e/ '^TestArazzoWorkflows$' TestArazzoWorkflows/register-and-login 'failed (status 200'
}

# --- 39. spec-examples-fire ------------------------------------------------------------
# issue #35: every operation, response, parameter, schema and property of api/openapi.yaml is
# described and cites its source (TestSpecDescriptions), every schema and response carries a valid
# example with no real host or token (TestSpecExamples, spec-lint's oas3-missing-example), and every
# request example is replayed against the e2e server and its answer checked against the documented
# response (TestRequestExamples). Docker-free; mutations 1 to 4, 6, 7, 8, 11 and 12 regenerate internal/gen, 5
# needs vacuum 0.36.2 or newer on the PATH (the same as make verify), 8 to 10 run the e2e package (about 40 s).
# Mutation 8 removes `parent: 41` from createTask's own 201 example (the operations carry inline
# examples, so the Task schema example is not what the replay compares): `parent` is optional in
# Task.required, so kin still accepts the example, and the live answer echoes the parent (row 38 sets it).
block_spec_examples_fire() {
	# 1. the operation's description is gone
	mutate_spec_block operation-description-removed 'operationId: listChannels' \
		$'      description: >-\n        Lists the channels the caller may list, by name in byte order, each with its\n        kind and its capabilities (bridged: a live Slack bridge). A channel is\n        listed when the caller holds a stored ACL entry on it, for its own name,\n        everyone, admins (an administrator) or humans (a human), whatever\n        permissions the entry grants; a server administrator lists every channel,\n        and a scoped agent lists only channels of its scope. The channel ACL\'s list\n        action. Writes nothing. No idempotency key: a read has nothing to repeat.\n        Source: ADR 0011.\n' '' \
		./internal/gen/ '^TestSpecDescriptions$' TestSpecDescriptions/operations/listChannels \
		'undocumented: operations/listChannels (description is empty)'
	# 2. the description's one citation is replaced
	mutate_spec_block citation-removed 'operationId: listChannels' \
		'        Source: ADR 0011.' '        Source: the design.' \
		./internal/gen/ '^TestSpecDescriptions$' TestSpecDescriptions/operations/listChannels/cites-source \
		'description cites no spec section, ADR or Decision'
	# 3. a property loses its description
	mutate_spec_block property-description-removed '    SendRequest:' \
		'          description: "A one-line subject; surrounding space is trimmed and a line break is 400 validation. At most 200 code points."' '' \
		./internal/gen/ '^TestSpecDescriptions$' TestSpecDescriptions/properties/SendRequest.subject \
		'undocumented: properties/SendRequest.subject'
	# 4. a schema loses its example (the block becomes an unknown extension; the YAML stays valid)
	mutate_spec_block schema-example-removed '    Session:' \
		'      example:' '      x-example-removed:' \
		./internal/gen/ '^TestSpecExamples$' TestSpecExamples/schemas/Session \
		'undocumented: schemas/Session'
	# 5. the same mutation is a vacuum finding
	mutate_lint_multi spec-lint-example-fires api/openapi.yaml \
		$'    Session:\n      example:' $'    Session:\n      x-example-removed:' \
		oas3-missing-example
	# 6. an example the schema refuses (kin validates examples in the document test)
	mutate_spec_block example-invalid '    Session:' \
		'        resumed: false' '        resumed: "no"' \
		./internal/gen/ '^TestDocumentIs31AndValidates$' TestDocumentIs31AndValidates \
		'schema "Session": invalid example'
	# 7. a real host in an example
	mutate_spec_block real-host-in-example '    AuthorizationServerMetadata:' \
		'        issuer: http://localhost:8420' '        issuer: https://mesh.corp.internal' \
		./internal/gen/ '^TestSpecExamples$' TestSpecExamples/no-real-values \
		'host "mesh.corp.internal" is neither localhost nor a reserved example domain'
	# 8. the live answer carries a member the example lacks
	mutate_spec_block replay-shape-fires 'operationId: createTask' \
		'                parent: 41' '' \
		./internal/e2e/ '^TestRequestExamples$' TestRequestExamples/createTask \
		'member parent of the live body is not in the example'
	# 9. an operation loses its replay row
	mutate_unit_block replay-row-missing internal/e2e/zz_examples_test.go \
		'		{op: "peek", status: 200, live: sessionPath},' '' \
		./internal/e2e/ '^TestRequestExamples$' TestRequestExamples/coverage \
		'no row for peek'
	# 10. an emptyOK entry that never fires fails its row, naming the pointer
	mutate_unit_block replay-emptyok-stale internal/e2e/zz_examples_test.go \
		'emptyOK: []string{"/capabilities"}' 'emptyOK: []string{"/capabilities", "/bogus"}' \
		./internal/e2e/ '^TestRequestExamples$' TestRequestExamples/createChannel \
		'emptyOK /bogus never fired'
	# 11. the Idempotency-Key clause of a keyed operation is gone
	mutate_spec_block idempotency-clause-removed 'operationId: setAgentStatus' \
		$'        Idempotency-Key: a repeat with the same key and body returns the first\n        answer and adds no revision. Source: ADR 0014, Decisions 2, 4, 8, 14.' \
		'        Source: ADR 0014, Decisions 2, 4, 8, 14.' \
		./internal/gen/ '^TestSpecDescriptions$' TestSpecDescriptions/operations/setAgentStatus/idempotency \
		'takes the Idempotency-Key header; description must say how it is used'
	# 12. a parameter example becomes a placeholder
	mutate_spec_block placeholder-in-example '    ChannelParam:' \
		'      example: release-train' '      example: <channel>' \
		./internal/gen/ '^TestSpecExamples$' TestSpecExamples/no-placeholders \
		'contains the placeholder "<channel>"'
}

# --- 40. cats-gates-fire ---------------------------------------------------------------
# issue #30 (ADR 0018): the CATS campaign's gates. tools/catscheck holds the normalizer (what a
# documentation-only diff is), the $ref widener (which paths a change reaches) and the rule
# classifier (which findings block a commit); scripts/cats-precommit.sh is the hook body and
# scripts/cats-harness.sh the harness. Docker-free and Java-free: the two selftests set CATS_BIN to
# the fake (scripts/testdata/cats-fake/cats) themselves. The baseline (ruling 28) runs both
# selftests once unmutated in the worktree, so the fake, the harness and the hook are exercised
# even when no mutation fires (about 1 min each: each builds the server). Mutations 1 to 5 run
# tools/catscheck's unit tests; 6 and 7 mutate the hook and run its selftest (the selftest copies
# $wt's mutated script into its own nested worktree, ruling 27, so the mutation is what runs); 8
# removes the no-500 guard of internal/respcheck (Eric 2026-11-08, ADR 0001), whose failure text
# is `respcheck: no-500 rule (Eric 2026-11-08, ADR 0001): ...`: TestNoFiveHundred asserts that text
# and fails with `lacks "no-500 rule"` without the guard.
# cats_selftest_run LABEL SCRIPT WANT: run scripts/SCRIPT of the worktree. WANT empty is the
# baseline (exit 0 and no FAIL line); otherwise the exit must be non-zero and the log must carry
# the line WANT.
cats_selftest_run() {
	local label="$1" script="$2" want="${3:-}" log="$tmp/$1.log" rc=0
	begin
	bash "$wt/scripts/$script" >"$log" 2>&1 || rc=$?
	if [ -z "$want" ]; then
		if [ "$rc" -ne 0 ]; then problem "$label" "$script exited $rc, expected 0: $(tail -n 3 "$log" | tr '\n' ' ')"; fi
		if grep -q -E 'selftest: FAIL ' "$log"; then problem "$label" "$script logged a FAIL line: $(grep -E 'selftest: FAIL ' "$log" | head -n 1 | cut -c 1-300)"; fi
	else
		if [ "$rc" -eq 0 ]; then problem "$label" "$script exited 0 under the mutation, expected non-zero"; fi
		grep -qF -- "$want" "$log" || problem "$label" "log lacks '$want': $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	finish "$label"
}

block_cats_gates_fire() {
	if ! anchors_only; then
		cats_selftest_run cats-harness-selftest-baseline cats-harness-selftest.sh
		cats_selftest_run cats-precommit-selftest-baseline cats-precommit-selftest.sh
	fi
	revert
	# 1. summary is no longer stripped: a documentation-only edit reads as a change
	mutate_unit_block catscheck-summary-not-stripped tools/catscheck/normalize.go \
		'"summary",' '"summaryX",' \
		./tools/catscheck/ '^TestChangedPaths$' TestChangedPaths/documentation_only \
		'got [/v1/things] docOnly=false, want [] docOnly=true'
	# 2. properties is no longer a name-map key: a property named description is stripped
	mutate_unit_block catscheck-property-named-description-stripped tools/catscheck/normalize.go \
		'"properties":' '"propertiesX":' \
		./tools/catscheck/ '^TestNormalize$' TestNormalize/property_named_description_kept
	# 3. a changed shared schema no longer reaches the paths that reference it
	mutate_unit_block catscheck-ref-widening-off tools/catscheck/paths.go \
		'var widen = true' 'var widen = false' \
		./tools/catscheck/ '^TestChangedPaths$' TestChangedPaths/schema_change_widens
	# 4. a rule may suppress a 5xx (`code < 0` keeps `code` used, so the file compiles)
	mutate_unit_block catscheck-5xx-rule-accepted tools/catscheck/rules.go \
		'if code >= 500 && code < 600 {' 'if code < 0 {' \
		./tools/catscheck/ '^TestClassify$' TestClassify/rule_never_suppresses_5xx \
		'code 500: fp true violation'
	# 5. a rule may name an unknown operator
	mutate_unit_block catscheck-unknown-operator-accepted tools/catscheck/rules.go \
		'if _, ok := operators[op]; !ok {' 'if false {' \
		./tools/catscheck/ '^TestLoadRules$' TestLoadRules/unknown_operator_rejected
	# 6. the documentation-only fast path of the hook is gone
	begin
	if mutate_file precommit-doc-only-fast-path-gone scripts/cats-precommit.sh \
		'exit 0 # documentation-only' ': # documentation-only'; then
		local log6="$tmp/precommit-doc-only.log" rc6=0
		bash "$wt/scripts/cats-precommit-selftest.sh" >"$log6" 2>&1 || rc6=$?
		if [ "$rc6" -eq 0 ]; then problem precommit-doc-only-fast-path-gone "selftest exited 0 under the mutation"; fi
		grep -qF -- 'cats-precommit-selftest: FAIL doc-only-skips' "$log6" ||
			problem precommit-doc-only-fast-path-gone "log lacks 'cats-precommit-selftest: FAIL doc-only-skips': $(tail -n 3 "$log6" | tr '\n' ' ')"
	fi
	finish precommit-doc-only-fast-path-gone
	revert
	# 7. a finding no longer blocks the commit
	begin
	if mutate_file precommit-findings-not-blocking scripts/cats-precommit.sh \
		'exit 1 # findings' 'exit 0 # findings'; then
		local log7="$tmp/precommit-findings.log" rc7=0
		bash "$wt/scripts/cats-precommit-selftest.sh" >"$log7" 2>&1 || rc7=$?
		if [ "$rc7" -eq 0 ]; then problem precommit-findings-not-blocking "selftest exited 0 under the mutation"; fi
		grep -qF -- 'cats-precommit-selftest: FAIL change-runs-widened-paths' "$log7" ||
			problem precommit-findings-not-blocking "log lacks 'cats-precommit-selftest: FAIL change-runs-widened-paths': $(tail -n 3 "$log7" | tr '\n' ' ')"
	fi
	finish precommit-findings-not-blocking
	revert
	# 8. the no-500 guard of respcheck is gone (Task 8.6; Eric 2026-11-08)
	mutate_unit_block respcheck-no-500-guard-removed internal/respcheck/respcheck.go \
		'if status == http.StatusInternalServerError {' 'if false {' \
		./internal/respcheck/ '^TestNoFiveHundred$' TestNoFiveHundred \
		'lacks "no-500 rule"'
}

# mutate_pen LABEL N: the enterprise number constant of internal/pki/eku.go set to N; the pen gate
# must exit 1 and TestExtKeyUsagePinned must fail (the constant line is the one anchor, once).
mutate_pen() {
	local label="$1" n="$2" f="$wt/internal/pki/eku.go" from='const PrivateEnterpriseNumber = 67669' content code=0
	local glog="$tmp/$label.gate.log" tlog="$tmp/$label.test.log"
	begin
	if ! anchor_once "$label" internal/pki/eku.go "$from"; then
		: # the problem is recorded
	elif anchors_only; then
		: # the anchor is the whole check in this mode
	else
		content="$(cat "$f")"
		printf '%s\n' "${content//"$from"/"const PrivateEnterpriseNumber = $n"}" >"$tmp/x" && cp "$tmp/x" "$f"
		if ! grep -qxF -- "const PrivateEnterpriseNumber = $n" "$f"; then
			problem "$label" "mutation changed nothing (the constant line is not $n)"
		else
			bash "$wt/scripts/pen-gate.sh" >"$glog" 2>&1 || code=$?
			[ "$code" -eq 1 ] || problem "$label" "pen-gate.sh exit $code, want 1: $(tail -n 2 "$glog" | tr '\n' ' ')"
			(cd "$wt" && go test -count=1 -p 1 -v -run '^TestExtKeyUsagePinned$' ./internal/pki/ >"$tlog" 2>&1) || true
			grep -qF -- '--- FAIL: TestExtKeyUsagePinned' "$tlog" || problem "$label" "log lacks '--- FAIL: TestExtKeyUsagePinned': $(tail -n 3 "$tlog" | tr '\n' ' ')"
		fi
	fi
	finish "$label"
	revert
}

# --- 41. trust-gates-fire --------------------------------------------------------------
# Docker-free (the Postgres halves are filtered out). One mutation per rule of
# the certificate hierarchy (ADR 0019 section 8): the import rules of pki,
# pki/rootca, trust and trusttest, the internal/atomicfile probe (it trips
# keyprovider-leaf, pki-leaf and trust-leaf together, ADR 0021), the chain check's clauses, key revocation,
# the bundle and trust-number rules, the CA's name check, the pin's installation
# check and the profile's loopback rule, the pen gate's own selftest, and the enterprise
# number set to 0 and to 32473 (the pen gate exits 1, TestExtKeyUsagePinned fails).
# Each anchor is exactly once in its file (mutate_unit_block checks).
block_trust_gates_fire() {
	local label=trust-gates-fire m=github.com/ericfitz/agentmesh log="$tmp/b41z.log"
	begin
	# internal/trust and internal/provenance import internal/pki, so a probe in pki must
	# import a package the trust rule allows (internal/filelock: any other import trips
	# trust-leaf too) and trips provenance-leaf as well (its allowlist is transitive and
	# lacks internal/filelock).
	m7_probe_rules "$label" internal/pki/probe_m7.go "$m/internal/filelock" pki-leaf provenance-leaf
	m7_probe "$label" internal/pki/rootca/probe_m7.go "$m/internal/oidctest" "deps_violation=$m/internal/pki/rootca imports $m/internal/oidctest" pki-leaf
	m7_probe "$label" internal/trust/probe_m7.go "$m/internal/oidctest" "deps_violation=$m/internal/trust imports $m/internal/oidctest" trust-leaf
	m7_probe "$label" internal/diaglog/probe_m7.go "$m/internal/oidctest" "deps_violation=$m/internal/diaglog imports $m/internal/oidctest" diaglog-leaf
	# internal/atomicfile is allowed by keyprovider-leaf (through auth/keys),
	# pki-leaf (rootca) and trust-leaf: a dependency it grows trips all three.
	m7_probe_rules "$label" internal/atomicfile/probe_m7.go "$m/internal/oidctest" keyprovider-leaf pki-leaf trust-leaf
	deps_probe "$label" probe_m4.go "$m/internal/trusttest" "deps_violation=$m imports $m/internal/trusttest"
	deps_probe "$label" cmd/agentmesh-mcponly/probe_m4.go "$m/internal/trusttest" "deps_violation=$m/cmd/agentmesh-mcponly imports $m/internal/trusttest"
	deps_probe "$label" cmd/agentmesh-server/probe_m4.go "$m/internal/trusttest" "deps_violation=$m/cmd/agentmesh-server imports $m/internal/trusttest"
	finish "$label"
	revert
	# the pen gate's selftest, unmutated: six cases, six passed
	begin
	if anchors_only; then
		: # runs the pen gate's selftest: not in this mode
	elif bash "$wt/scripts/pen-gate-selftest.sh" >"$log" 2>&1; then
		grep -qF '6 run, 6 passed' "$log" || problem pen-selftest "log lacks '6 run, 6 passed': $(tail -n 3 "$log" | tr '\n' ' ')"
	else
		problem pen-selftest "exit nonzero: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	finish pen-selftest
	# a bearer's row that is trusted without the chain check. Plan deviation: the
	# brief names TestBearerMatrix/self-signed, which still passes under this
	# mutation (the token verifier checks a presented chain again); the loader's
	# rule of the leaf lifetime is what the matrix then sees.
	mutate_unit_block trust-row-trusted internal/core/signingkeys/material.go \
		'v, cerr := pki.CheckChain([]*x509.Certificate{leaf, im}, t.Root, t.Installation)' \
		'v, cerr := pki.Verified{Leaf: leaf, Intermediate: im, NotBefore: leaf.NotBefore, NotAfter: leaf.NotAfter}, error(nil)' \
		./internal/core/signingkeys/ '^TestBearerMatrix$' TestBearerMatrix/lifetime-over-ceiling
	mutate_unit_block chain-name-ignored internal/pki/chain.go \
		'if c.Subject.CommonName != installation {' 'if false {' \
		./internal/pki/ '^TestVerifyChain$' TestVerifyChain/other-installation
	mutate_unit_block chain-usage-intermediate internal/pki/chain.go \
		'if !HasAgentmeshUsage(c) {' 'if false {' \
		./internal/pki/ '^TestVerifyChain$' TestVerifyChain/intermediate-without-usage
	mutate_unit_block chain-usage-leaf internal/pki/chain.go \
		'if !HasAgentmeshUsage(leaf) {' 'if false {' \
		./internal/pki/ '^TestVerifyChain$' TestVerifyChain/leaf-without-usage
	mutate_unit_block chain-lifetime-ignored internal/pki/chain.go \
		'if leaf.NotAfter.Sub(leaf.NotBefore) > MaxLeafLifetime {' 'if false {' \
		./internal/pki/ '^TestVerifyChain$' TestVerifyChain/leaf-lifetime-over
	mutate_unit_block revocation-by-certificate internal/pki/revocations.go \
		'revoked := r.RevokedKeys(intermediates)' 'revoked := map[string]bool{}' \
		./internal/pki/ '^TestRevocationByKey$' TestRevocationByKey
	mutate_unit_block bundle-only-when-lower internal/core/trust.go \
		'*client != b.TrustNumber {' '*client < b.TrustNumber {' \
		./internal/conformance/bus/ '^TestRestore$/^sqlite$/^bundle-after-restore$' TestRestore/sqlite/bundle-after-restore
	mutate_unit_block trust-number-counter internal/store/sqlstore/trust.go \
		'next := max(now, stored+1)' 'next := stored + 1' \
		./internal/conformance/store/ '^TestTrustNumber$/^sqlite$' TestTrustNumber/sqlite
	mutate_unit_block ca-sign-name-unchecked internal/pki/rootca/rootca.go \
		'if taken && !sameInstallation {' 'if false {' \
		./internal/pki/rootca/ '^TestSignNameTaken$' TestSignNameTaken
	mutate_unit_block expected-installation-ignored internal/trust/pin.go \
		'if e.Installation != "" && b.Installation != e.Installation {' 'if false {' \
		./internal/trust/ '^TestExpectedInstallation$' TestExpectedInstallation
	mutate_unit_block profile-loopback-ignored internal/profile/config.go \
		'if !loopbackHost(u.Hostname()) && !p.InsecureHTTP {' 'if false {' \
		./internal/profile/ '^TestServerURLRule$' TestServerURLRule
	mutate_pen pen-zero 0
	mutate_pen pen-documentation 32473
}

# --- 42. provenance-gates-fire --------------------------------------------------------
# Signed human messages (ADR 0019 spec 2 section 9): the provenance-leaf import rule
# and one mutation per verification rule, client rule and signing rule this plan added.
# pki-leaf's own probe is block 41's (it expects pki-leaf and provenance-leaf).
block_provenance_gates_fire() {
	local label=provenance-gates-fire m=github.com/ericfitz/agentmesh
	begin
	m7_probe "$label" internal/provenance/probe_m7.go "$m/internal/oidctest" "deps_violation=$m/internal/provenance imports $m/internal/oidctest" provenance-leaf
	finish "$label"
	revert
	local vf=internal/provenance/verify.go vp=./internal/provenance/ vr='^TestVerifyMatrix$'
	mutate_unit_block verify-typ "$vf" 'if typ != Type {' 'if typ != Type && false {' \
		"$vp" "$vr" TestVerifyMatrix/bearer-as-message
	mutate_unit_block verify-supplied-thumbprint "$vf" 'if pki.Thumbprint(der) != x5t {' 'if false {' \
		"$vp" "$vr" TestVerifyMatrix/supplied-thumbprint-mismatch
	mutate_unit_block verify-algorithm "$vf" 'if alg != algorithmOf(leaf) {' 'if false {' \
		"$vp" "$vr" TestVerifyMatrix/eddsa-over-p256
	mutate_unit_block verify-chain "$vf" \
		'v, err := pki.CheckChain([]*x509.Certificate{leaf, im}, t.Root, t.Installation)' \
		'v, err := pki.Verified{Leaf: leaf, Intermediate: im, NotBefore: leaf.NotBefore, NotAfter: leaf.NotAfter}, error(nil)' \
		"$vp" "$vr" TestVerifyMatrix/other-installation
	mutate_unit_block verify-revocation "$vf" 'if t.Revoked.LeafRevoked(leaf, t.Intermediates) {' 'if false {' \
		"$vp" "$vr" TestVerifyMatrix/revoked-leaf
	mutate_unit_block verify-slack-time "$vf" 'if errors.Is(err, ErrOriginTime) {' 'if false {' \
		"$vp" "$vr" TestVerifyMatrix/slack-61s
	mutate_unit_block verify-seq "$vf" 'if p.Seq != d.Seq {' 'if false {' \
		"$vp" "$vr" TestVerifyMatrix/wrong-seq
	mutate_unit_block verify-channel "$vf" 'if p.ChannelID != d.ChannelID {' 'if false {' \
		"$vp" "$vr" TestVerifyMatrix/wrong-channel
	mutate_unit_block drop-downgraded internal/client/verify.go \
		'return bus.Message{Seq: m.Seq, Channel: m.Channel, Dropped: string(reason)}' \
		'm.SenderKind = bus.IdentityAgent; return m' \
		./internal/client/ '^TestDroppedNotDowngraded$' TestDroppedNotDowngraded
	mutate_unit_block open-time-rule internal/client/session.go 'if t < f.OpenedAt {' 'if t < f.OpenedAt && false {' \
		./internal/client/ '^TestBeforeSession$' TestBeforeSession
	mutate_unit_block repeat-rule internal/client/session.go \
		'if seen(d.HumanSeen, id) || inBatch[id] {' 'if false {' \
		./internal/client/ '^TestRepeatSilent$' TestRepeatSilent
	mutate_unit_block slack-id-from-seq internal/client/session.go \
		'if p.Origin.Source == provenance.SourceSlack {' 'if false {' \
		./internal/client/ '^TestSlackReingestDropped$' TestSlackReingestDropped
	mutate_unit_block agent-append-signed internal/core/append.go \
		'if c.signer != nil && in.SenderKind == store.IdentityHuman {' 'if c.signer != nil {' \
		./internal/core/ '^TestAppendAgentNotSigned$' TestAppendAgentNotSigned
	mutate_unit_block renewal-claim-dropped internal/core/access/decide.go \
		'if a == ForceRenewal && f.CallerKind != string(store.IdentityHuman) {' 'if false {' \
		./internal/core/access/ '^TestDecideForceRenewal$' TestDecideForceRenewal
}

# --- 43. m11-deps-rule-fires ----------------------------------------------------------
# Docker-free. The client import rule of ADR 0030 Proposal 5
# (scripts/m11-exit-checks.sh): the `full` clause bans internal/store/...
# (the contract package included), internal/server/..., internal/core/... and
# pgx from ./cmd/agentmesh-mcponly and ./cmd/agentmesh-deploy, except
# internal/core/notify; the `sdk` clause bans the Docker SDK packages (docker,
# moby, containerd, testcontainers) from ./cmd/agentmesh-deploy; the `interim`
# clause bans what the split removed from the client at the module root (the
# server command, the Postgres engine, pgx's stdlib package) until plan 3 moves
# it under `full`. Each probe adds one import; the script must exit 1 and print
# the binary, the package and the clause.
block_m11_deps_rule_fires() {
	local label=m11-deps-rule-fires m=github.com/ericfitz/agentmesh log="$tmp/b43z.log" rc args
	local s=m11-exit-checks.sh
	begin
	if bash "$wt/scripts/$s" --deps-only >"$log" 2>&1; then
		grep -qF 'deps_ok=1' "$log" || problem "$label" "clean tree: exit 0 without deps_ok=1"
	else
		problem "$label" "clean tree: expected exit 0: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	deps_probe "$label" internal/mcpcli/probe_m11.go "$m/internal/store/sqlstore" "deps_violation=$m/cmd/agentmesh-mcponly links $m/internal/store/sqlstore [rule full]" "$s"
	deps_probe "$label" internal/mcpcli/probe_m11.go "$m/internal/server" "deps_violation=$m/cmd/agentmesh-mcponly links $m/internal/server [rule full]" "$s"
	deps_probe "$label" internal/mcpcli/probe_m11.go "$m/internal/core/rules" "deps_violation=$m/cmd/agentmesh-mcponly links $m/internal/core/rules [rule full]" "$s"
	deps_probe "$label" internal/mcpcli/probe_m11.go github.com/jackc/pgx/v5/pgconn "deps_violation=$m/cmd/agentmesh-mcponly links github.com/jackc/pgx/v5/pgconn [rule full]" "$s"
	deps_probe "$label" internal/mcpcli/probe_m11.go "$m/internal/store" "deps_violation=$m/cmd/agentmesh-mcponly links $m/internal/store [rule full]" "$s"
	deps_probe "$label" probe_m11.go "$m/internal/server/cmd" "deps_violation=$m links $m/internal/server/cmd [rule interim]" "$s"
	deps_probe "$label" probe_m11.go "$m/internal/store/postgres" "deps_violation=$m links $m/internal/store/postgres [rule interim]" "$s"
	deps_probe "$label" probe_m11.go github.com/jackc/pgx/v5/stdlib "deps_violation=$m links github.com/jackc/pgx/v5/stdlib [rule interim]" "$s"
	deps_probe "$label" internal/deploy/probe_m11.go "$m/internal/store" "deps_violation=$m/cmd/agentmesh-deploy links $m/internal/store [rule full]" "$s"
	deps_probe "$label" internal/deploy/probe_m11.go "$m/internal/core/rules" "deps_violation=$m/cmd/agentmesh-deploy links $m/internal/core/rules [rule full]" "$s"
	deps_probe "$label" internal/deploy/probe_m11.go "$m/internal/server/config" "deps_violation=$m/cmd/agentmesh-deploy links $m/internal/server/config [rule full]" "$s"
	deps_probe "$label" internal/deploy/probe_m11.go github.com/testcontainers/testcontainers-go "deps_violation=$m/cmd/agentmesh-deploy links github.com/testcontainers/testcontainers-go [rule sdk]" "$s"
	printf 'package mcpcli\n\nimport _ "%s"\n' "$m/internal/core/notify" >"$wt/internal/mcpcli/probe_m11.go"
	rc=0
	bash "$wt/scripts/$s" --deps-only >"$log" 2>&1 || rc=$?
	if [ "$rc" -ne 0 ]; then problem "$label" "internal/core/notify probe: exit $rc, expected 0: $(tail -n 3 "$log" | tr '\n' ' ')"; fi
	rm -f "$wt/internal/mcpcli/probe_m11.go"
	for args in "" "x" "--deps-only extra"; do
		rc=0
		# shellcheck disable=SC2086 # the cases are word lists
		bash "$wt/scripts/$s" $args >"$log" 2>&1 || rc=$?
		if [ "$rc" -ne 2 ]; then problem "$label" "arguments '$args': exit $rc, expected 2 (usage)"; fi
		grep -qF 'usage:' "$log" || problem "$label" "arguments '$args': no usage line: $(tail -n 2 "$log" | tr '\n' ' ')"
	done
	finish "$label"
	revert
}

# --- 44. platform-selection-fires ----------------------------------------------------
# ADR 0030 addendum of 2026-12-04, plan 2 Task 3. Docker-free. Three mutations and one probe: the
# package selection of `make test` fails closed (tools/pkgsets native exits 1: the target fails
# naming the selection), a check_* function that is in no group of scripts/check-gates.sh exits 2,
# the tree mode of scripts/verify-linux.sh reports a failed container as a pass (its selftest
# fails naming tree-fail), and, unmutated, the two groups are disjoint and together are the full list.
# The block also checks platform-check: the clean tree prints platform_ok=1, a probe test file importing
# server/config in internal/mcpcli fails `pkgsets check` (exit 1, naming the package and the import), and
# the same file named *_linux_test.go passes.
block_platform_selection_fires() {
	local label=platform-selection-fires log="$tmp/b44z.log" rc
	begin
	if mutate_file "$label" tools/pkgsets/main.go \
		'		p, err := native(ls, g)' \
		$'		if g != "" {\n\t\t\treturn 1\n\t\t}\n\t\tp, err := native(ls, g)'; then
		rc=0
		make -C "$wt" test >"$log" 2>&1 || rc=$?
		[ "$rc" -ne 0 ] || problem "$label" "make test exited 0 although pkgsets native exits 1"
		grep -qF -- 'the package selection failed' "$log" || problem "$label" "make test: log lacks 'the package selection failed': $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	revert
	if mutate_file "$label" scripts/check-gates.sh \
		'check_transport_env() {' \
		$'check_probe() { :; }\ncheck_transport_env() {'; then
		rc=0
		bash "$wt/scripts/check-gates.sh" --list >"$log" 2>&1 || rc=$?
		[ "$rc" -eq 2 ] || problem "$label" "a step in no group: exit $rc, expected 2: $(tail -n 3 "$log" | tr '\n' ' ')"
		grep -qF -- 'check_probe is in no group' "$log" || problem "$label" "a step in no group: log lacks 'is in no group': $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	revert
	# a step in two groups, and a group entry that a full run would not run
	if mutate_file "$label" scripts/check-gates.sh \
		'HOST_STEPS=(check_no_skip=no-skip-in-test-wiring' \
		'HOST_STEPS=(check_unreachable=postgres-unreachable-fails check_no_skip=no-skip-in-test-wiring'; then
		rc=0
		bash "$wt/scripts/check-gates.sh" --list >"$log" 2>&1 || rc=$?
		[ "$rc" -eq 2 ] || problem "$label" "a step in two groups: exit $rc, expected 2: $(tail -n 3 "$log" | tr '\n' ' ')"
		grep -qF -- 'check_unreachable is in 2 groups, expected exactly one' "$log" || problem "$label" "a step in two groups: log lacks the message: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	revert
	if mutate_file "$label" scripts/check-gates.sh \
		'ALL_STEPS=(check_unreachable check_unit_excludes check_no_skip' \
		'ALL_STEPS=(check_unreachable check_unit_excludes'; then
		rc=0
		bash "$wt/scripts/check-gates.sh" --list >"$log" 2>&1 || rc=$?
		[ "$rc" -eq 2 ] || problem "$label" "a step missing from ALL_STEPS: exit $rc, expected 2: $(tail -n 3 "$log" | tr '\n' ' ')"
		grep -qF -- 'check_no_skip is not in ALL_STEPS' "$log" || problem "$label" "a step missing from ALL_STEPS: log lacks the message: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	revert
	if mutate_file "$label" scripts/verify-linux.sh \
		$'  echo "verify-linux: tree FAILED"\n  exit 1' \
		$'  echo "verify-linux: tree FAILED"\n  exit 0'; then
		rc=0
		AGENTMESH_DOCKER="$wt/scripts/testdata/verify-linux/docker" bash "$wt/scripts/verify-linux-selftest.sh" >"$log" 2>&1 || rc=$?
		[ "$rc" -ne 0 ] || problem "$label" "the verify-linux selftest passed with a tree failure reported as a pass"
		grep -qE '^failed:.*tree-fail' "$log" || problem "$label" "the selftest's failures do not name tree-fail: $(tail -n 3 "$log" | tr '\n' ' ')"
	fi
	revert
	if ! anchors_only; then
		local all server host
		all=$(bash "$wt/scripts/check-gates.sh" --list | sort) || problem "$label" "check-gates.sh --list failed"
		server=$(bash "$wt/scripts/check-gates.sh" --list --server | sort) || problem "$label" "check-gates.sh --list --server failed"
		host=$(bash "$wt/scripts/check-gates.sh" --list --host | sort) || problem "$label" "check-gates.sh --list --host failed"
		[ -n "$server" ] && [ -n "$host" ] || problem "$label" "a group is empty"
		[ -z "$(comm -12 <(printf '%s\n' "$server") <(printf '%s\n' "$host"))" ] || problem "$label" "the server and host groups overlap"
		[ "$(printf '%s\n%s\n' "$server" "$host" | sort)" = "$all" ] || problem "$label" "the two groups together are not the full list"
		[ "$(printf '%s\n' "$all" | wc -l | tr -d ' ')" = 6 ] || problem "$label" "the full list is not six steps"
	fi
	if ! anchors_only; then
		# platform-check: the clean tree passes, a server-importing test in a client package fails it, and the same file named *_linux_test.go does not
		local m=github.com/ericfitz/agentmesh probe="$wt/internal/mcpcli/probe_platform_test.go" want rc
		rc=0
		(cd "$wt" && go run ./tools/pkgsets check) >"$log" 2>&1 || rc=$?
		{ [ "$rc" -eq 0 ] && grep -qF -- 'platform_ok=1' "$log"; } || problem "$label" "the clean tree: exit $rc, log lacks platform_ok=1: $(tail -n 3 "$log" | tr '\n' ' ')"
		printf 'package mcpcli\n\nimport _ "%s/internal/server/config"\n' "$m" >"$probe"
		want="platform_violation=$m/internal/mcpcli [windows] is linked by a client and its tests link $m/internal/server/config"
		rc=0
		(cd "$wt" && go run ./tools/pkgsets check) >"$log" 2>&1 || rc=$?
		[ "$rc" -eq 1 ] || problem "$label" "the probe test file: exit $rc, expected 1: $(tail -n 3 "$log" | tr '\n' ' ')"
		grep -qF -- "$want" "$log" || problem "$label" "the probe test file: log lacks '$want': $(tail -n 3 "$log" | tr '\n' ' ')"
		mv "$probe" "$wt/internal/mcpcli/probe_platform_linux_test.go"
		rc=0
		(cd "$wt" && go run ./tools/pkgsets check) >"$log" 2>&1 || rc=$?
		[ "$rc" -eq 0 ] || problem "$label" "the probe named *_linux_test.go: exit $rc, expected 0: $(tail -n 3 "$log" | tr '\n' ' ')"
		revert
	fi
	finish "$label"
	revert
}

# uncovered BLOCK: a block with no anchor text that must be unique (see the header); the anchor-only mode skips it.
uncovered() {
	if ! anchors_only; then "$@"; fi
}

uncovered block_skip_in_wiring
block_unit_leak
uncovered block_gen_edited
uncovered block_gen_stray
uncovered block_gen_spec_edited
uncovered block_ci_gate_negative
uncovered block_ci_sim
uncovered block_search_postgres_phrase
uncovered block_search_sqlite_prefix
block_acl_check_removed
block_pending_batch_wakes
uncovered block_inproc_crosses_the_wire
uncovered block_deps_rule_fires
uncovered block_transport_check_fires
block_bearer_signature_ignored
block_admin_flag_ignored
uncovered block_m5_deps_rule_fires
block_m7_deps_rule_fires
block_notify_append_removed
block_advisory_lock_ignored
block_sqlite_lease_ignored
block_assertion_replay_ignored
uncovered block_m6_exit_script_fires
block_replaced_exit_ignored
uncovered block_m8_exit_script_fires
uncovered block_tui_hint_mutation
block_slackbridge_overlap_row
uncovered block_slackbridge_catchup_before_drain
block_access_rule_sites_fires
block_postgres_budget_physical_measure
block_eviction_message_floor_removed
block_agent_status_rules_fire
uncovered block_m10_deps_rule_fires
block_wire_roundtrip_fires
block_tool_coverage_fires
block_error_responses_fire
block_spec_bounds_fire
block_spec_validation_fires
block_spec_examples_fire
block_cats_gates_fire
block_trust_gates_fire
block_provenance_gates_fire
uncovered block_m11_deps_rule_fires
block_platform_selection_fires

if anchors_only; then
	if [ "$bad" -ne 0 ] || [ "$anchor_count" -eq 0 ]; then
		echo "check-gates-selftest: anchors FAILED ($anchor_count checked)"
		exit 1
	fi
	echo "check-gates-selftest: anchors OK ($anchor_count checked)"
	exit 0
fi
if [ "$bad" -ne 0 ]; then
	echo "check-gates-selftest: FAILED"
	exit 1
fi
echo "check-gates-selftest: OK"
