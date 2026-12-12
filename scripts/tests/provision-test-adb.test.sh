#!/usr/bin/env bash
# shellcheck disable=SC2016 # jq programs and eval'd text, on purpose
# Self-test for scripts/provision-test-adb.sh (create-once) against
# scripts/tests/fake-oci. It reaches no cloud service: the fake is first on PATH
# and the run aborts if "oci" resolves to anything else. Prints one line per
# case and a count.
set -euo pipefail
set +xv

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/tests/selftest-keys.sh
. "$here/selftest-keys.sh"
script="$(cd "$here/.." && pwd)/provision-test-adb.sh"
[[ -f $script ]] || { echo "provision-test-adb.test: $script not found" >&2; exit 1; }
[[ -x $here/fake-oci ]] || { echo "provision-test-adb.test: $here/fake-oci is missing or not executable" >&2; exit 1; }
real_openssl=$(command -v openssl)
real_find=$(command -v find)
real_chmod=$(command -v chmod)
real_mv=$(command -v mv)

top=$(mktemp -d)
# Directories made outside the root (the stand-in of case 41, its sibling, case 39's
# temporary package) are removed with it, however the test ends.
cleanup_extra=()
trap 'rm -rf "$top" ${cleanup_extra[@]+"${cleanup_extra[@]}"}' EXIT
fakebin=$top/bin
mkdir "$fakebin"
printf '#!/bin/sh\nexec bash "%s" "$@"\n' "$here/fake-oci" >"$fakebin/oci"
chmod +x "$fakebin/oci"
export PATH="$fakebin:$PATH"
if [[ $(command -v oci) != "$fakebin/oci" ]]; then
	echo "provision-test-adb.test: oci does not resolve to the fake; refusing to run" >&2
	exit 1
fi

export AGENTMESH_KEYS_SELFTEST=1
export AGENTMESH_PROVISION_POLL_SECONDS=0
# The inherited values are never read: this test sets each itself.
unset AGENTMESH_KEYS_DIR AGENTMESH_LOCAL_DIR ADBSETUP_PKG ADBSETUP_HELPER_EXIT ADBSETUP_HELPER_LOG
# Case 41 moves HOME; the account phase's real go build keeps the caches it has now.
GOCACHE=$(go env GOCACHE) GOMODCACHE=$(go env GOMODCACHE)
export GOCACHE GOMODCACHE
unset FAKE_OCI_FAIL_AT FAKE_OCI_FAIL_AFTER FAKE_OCI_SLEEP_AT FAKE_OCI_EMPTY_LIST FAKE_OCI_ADB_LIST_RAW FAKE_OCI_WALLET_FIFO STUB_FIND STUB_DGST MV_MODE pw

ADMIN=AGENTMESH_TEST_ADB_ADMIN_PW
ACCT=AGENTMESH_TEST_ADB_PW
MARKER=.agentmesh-selftest-keys
HELPER_PKG=./scripts/tests/adbsetup-helper
# acct_phase: 1 from case 36 on, where the account key file is expected.
acct_phase=0
WALLETPW=AGENTMESH_TEST_ADB_WALLET_PW
BINDING=agentmesh-adb-binding.json
config='{"oci_profile":"fakeprofile","oci_region":"fakeregion","compartment_name":"fake-compartment-x","adb_display_name":"fake-adb-display","adb_db_name":"FAKEDB1"}'
match='{id: "fake_adb_51", "compartment-id": "fake_compartment_50", "display-name": "fake-adb-display", "db-name": "FAKEDB1", "lifecycle-state": "AVAILABLE", "is-free-tier": true, "db-workload": "OLTP", "is-mtls-connection-required": true}'

# fresh: a new case directory with keys, local configuration, fake state and TMPDIR.
fresh() {
	c=$(mktemp -d "$top/case.XXXXXX")
	keys=$c/keys local=$c/local state=$c/state tmpd=$c/tmp
	mkdir -m 700 "$keys"
	mkdir "$local" "$state" "$tmpd"
	selftest_mark_keys "$top" "$keys"
	printf '%s\n' "$config" >"$local/test-adb.json"
	echo fake_tenancy_0 >"$state/tenancy"
	echo 1 >"$state/quota"
	export AGENTMESH_KEYS_DIR=$keys AGENTMESH_LOCAL_DIR=$local FAKE_OCI_STATE=$state TMPDIR=$tmpd ADBSETUP_HELPER_LOG=$c/helper.log
	: >"$state/argv.log"
}

out="" rc=0
prov() {
	set +e
	out=$(bash "$script" "$@" 2>&1)
	rc=$?
	set -e
}

calls() { grep -c -F -- "$1" "$state/argv.log" || true; }
cloud_calls() { grep -c -v -x -- '--version' "$state/argv.log" || true; }
mutating_calls() { grep -c -E -- 'create|update|start|generate-wallet' "$state/argv.log" || true; }
# shellcheck disable=SC1090 # a key file of this test's own
keyval() { (set +u; . "$keys/$1"; printf '%s' "${!1}"); }
filesum() { { cat "$@" 2>/dev/null || true; } | shasum -a 256 | cut -d' ' -f1; }
walletsum() { [[ -d $keys/agentmesh-adb-wallet ]] || { echo none; return; }; (cd "$keys/agentmesh-adb-wallet" && find . -type f | sort | xargs cat | shasum -a 256 | cut -d' ' -f1); }
# The mode is the shared probe's; only the modification time needs the per-OS dispatch.
# shellcheck source=scripts/lib/filestat.sh
. "$here/../lib/filestat.sh"
mode() { file_mode "$1"; }
case $(uname -s) in
Darwin)
	mtime_utc() { date -u -r "$(stat -f '%m' "$1")" '+%Y-%m-%dT%H:%M:%SZ'; }
	;;
Linux)
	mtime_utc() { date -u -d "@$(stat -c '%Y' "$1")" '+%Y-%m-%dT%H:%M:%SZ'; }
	;;
*) echo "provision-test-adb.test: unsupported OS $(uname -s)" >&2; exit 1 ;;
esac
binding() { jq -r ".$1 // empty" "$keys/$BINDING" 2>/dev/null || true; }
copyval() { jq -r ".oracle.$1 // empty" "$local/test-db.json" 2>/dev/null || true; }
clear_log() { : >"$state/argv.log"; }
adbs() { jq "$1" "$state/adbs.json" >"$state/x" && mv "$state/x" "$state/adbs.json"; }
bindjq() { jq "$1" "$keys/$BINDING" >"$keys/x" && mv "$keys/x" "$keys/$BINDING" && chmod 600 "$keys/$BINDING"; }
stopped() { grep -q 'stopped, nothing changed' <<<"$out" && grep -q 'manual step' <<<"$out"; }
# stopped_after WHAT: a stop after this run changed something, naming WHAT it did.
stopped_after() { grep -q "stopped after this run .*$1" <<<"$out" && grep -q 'manual step' <<<"$out" && ! grep -q 'nothing changed' <<<"$out"; }
# died_after WHAT [TEXT]: a failure (no manual step) after this run changed something,
# naming WHAT it did. TEXT defaults to the last run's output.
died_after() {
	local t=${2-$out}
	grep -q "stopped after this run .*$1" <<<"$t" && ! grep -q -e 'nothing changed' -e 'nothing was created' <<<"$t"
}
# lone_audit: the lone-file step holds every element of the ruling, and never offers a
# database on its creation time alone.
lone_audit() {
	local e
	for e in 'will not continue while it stands alone' 'only narrows the candidates' 'clock slack' \
		'every OCI profile (tenancy) that any checkout on this machine uses' "each tenancy's home region" 'every compartment' 'OCI Search' \
		'OCI Audit event for CreateAutonomousDatabase with a success (2xx) status' 'whose data.resourceId is that database' 'made by the principal of that profile' \
		'checked on the database itself' 'display name and database name your configuration held then' \
		'at least 1 hour after the modification time (Audit ingestion lag)' "younger than the tenancy's Audit retention" \
		'subcompartments included' 'the database search found no candidate either' 'Otherwise the result is uncertain: keep the file' \
		'exactly one such database' 'record its binding by hand as docs/test-databases.md describes' \
		'If you are uncertain, keep the password file and leave every database and binding untouched' \
		'If this file may have been written or edited by hand, for any reason (the steps of statuses 6 and 7, or the stop for a missing admin password file), its modification time dates that write, not the create' \
		'do not bind and do not terminate from this step; keep the file and leave every candidate untouched' \
		'Only for a file never written or edited by hand does the following apply' \
		'Such a file has no further step here: the stop stays until Eric decides'; do
		grep -qF -- "$e" <<<"$out" || { why="the lone-file step lacks: $e"; return 1; }
	done
	edit_first || return 1
	no_event_conditioned || return 1
	for e in 'it is your test database' 'at or after'; do
		! grep -qF -- "$e" <<<"$out" || { why="the lone-file step still says: $e"; return 1; }
	done
	step_guarded
}
# edit_first: the edit-history decision comes before the whole Audit procedure,
# and the edited branch holds no "at that time".
edit_first() {
	local step pre
	step=$(sed -n 's/^provision-test-adb: manual step: //p' <<<"$out")
	pre=${step%%An earlier create*}
	[[ $pre != "$step" && $pre == *"do not bind and do not terminate from this step"* ]] ||
		{ why="the edit-history decision does not come before the Audit procedure"; return 1; }
	[[ $pre != *"at that time"* ]] || { why="the edited branch says at that time"; return 1; }
	return 0
}
# no_event_conditioned: in the no-event branch, every sentence that offers removing
# the file carries the condition that the file was never edited by hand.
no_event_conditioned() {
	local step s lc
	step=$(sed -n 's/^provision-test-adb: manual step: //p' <<<"$out")
	step=${step//. /$'\n'}
	while IFS= read -r s; do
		lc=${s,,}
		[[ $lc == *"no createautonomousdatabase event by your principal"* && $lc == *remove* ]] || continue
		[[ $lc == *"never written or edited by hand"* ]] || { why="a removal in the no-event branch lacks the hand-edit condition: $s"; return 1; }
	done <<<"$step"
	return 0
}
# console_opening: the manual step opens with the OCID comparison and prints no id.
console_opening() {
	local step
	step=$(sed -n 's/^provision-test-adb: manual step: //p' <<<"$out")
	[[ $step == "in the OCI console, open the database whose OCID equals adb_ocid in $keys/$BINDING"* && $step == *"if they differ, change nothing"* ]] ||
		{ why="the step does not open with the OCID comparison"; return 1; }
	! grep -qE 'fake_[a-z]+_[0-9]+' <<<"$step" || { why="the step prints an id"; return 1; }
}
# hand_write: the step's sentences on writing the admin password file by hand.
hand_write() {
	local e
	for e in "never in or by an agent's session" '24 letters and digits' 'in an editor in your own terminal, not with a shell command and not from an agent' \
		'backup or swap file' "never paste the password into a chat or an agent's prompt" 'no tool writes this file' "export $ADMIN='<password>', and its mode 600"; do
		grep -qF -- "$e" <<<"$out" || { why="the step lacks: $e"; return 1; }
	done
}
# no_terminate_offer: the manual step never offers terminating a database.
no_terminate_offer() {
	local step
	step=$(sed -n 's/^provision-test-adb: manual step: //p' <<<"$out")
	[[ -n $step ]] || { why="no manual step"; return 1; }
	[[ ${step,,} != *terminat* ]] || { why="the manual step offers termination: $step"; return 1; }
}
# step_guarded: every sentence of the manual step that offers removing a file,
# terminating a database or recording a binding carries the link to the original
# create (a database "so linked" by its audited create), or the absence of any create
# event by your principal. A creation time alone never qualifies.
step_guarded() {
	local step s lc
	step=$(sed -n 's/^provision-test-adb: manual step: //p' <<<"$out")
	[[ -n $step ]] || { why="no manual step"; return 1; }
	step=${step//. /$'\n'}
	step=${step//; /$'\n'}
	while IFS= read -r s; do
		lc=${s,,}
		# A prohibition is no offer: the edited branch's "do not bind and do not
		# terminate" is taken out before the sentence is judged.
		lc=${lc//"do not bind and do not terminate"/}
		[[ $lc == *remove* || $lc == *terminat* || $lc == *"record its binding"* ]] || continue
		[[ $lc == *"so linked"* || $lc == *"no createautonomousdatabase event by your principal"* ]] ||
			{ why="an offer without the audit link: $s"; return 1; }
	done <<<"$step"
	return 0
}

run=0 passed=0 failed=0 skipped=0 failed_names=()
why=""
# The synthetic secret values of the current case's key files, in memory only.
secrets=() secret_names=()

# load_secrets: reads the values of the key files. An empty value is never used as a
# pattern (it would match any text); it fails the case with its own reason.
load_secrets() {
	local n v rc=0
	secrets=() secret_names=()
	for n in $ADMIN $WALLETPW $ACCT; do
		[[ -f $keys/$n ]] || continue
		if ! v=$(keyval "$n"); then
			why="${why:+$why; }the key file $n cannot be sourced"
			rc=1
			continue
		fi
		if [[ -z $v ]]; then
			why="${why:+$why; }the key file $n holds an empty value"
			rc=1
			continue
		fi
		secrets+=("$v")
		secret_names+=("$n")
	done
	return $rc
}
# leak_check: no secret value in argv.log or the output. Each value reaches grep in a
# mode-600 pattern file (-f), never as an argument.
leak_check() {
	local i pat=$c/leak-patterns rc=0
	for i in "${!secrets[@]}"; do
		(umask 077 && printf '%s\n' "${secrets[i]}" >"$pat")
		if grep -qF -f "$pat" "$state/argv.log" || grep -qF -f "$pat" <<<"$out"; then
			why="${why:+$why; }value of ${secret_names[i]} leaked"
			rc=1
		fi
		rm -f "$pat"
	done
	return $rc
}
# redact TEXT: prints TEXT with every secret value replaced, then every run of 24 or
# more letters and digits (the shape of a generated password, so a rotated or removed
# value too). The text reaches sed on stdin, never as an argument.
redact() {
	local s=$1 v
	for v in "${secrets[@]}"; do s=${s//"$v"/<redacted>}; done
	printf '%s\n' "$s" | sed -E 's/[A-Za-z0-9]{24,}/<redacted>/g'
}

# hygiene: holds after every passing run. No id in the output, nothing in TMPDIR or
# the staging directory, nothing stray in the keys directory, no lock left.
hygiene() {
	local f
	if grep -qE 'fake_[a-z]+_[0-9]+' <<<"$out"; then why="an id appears in the output"; return 1; fi
	if [[ -n $(ls -A "$tmpd") ]]; then why="files left in TMPDIR: $(ls -A "$tmpd")"; return 1; fi
	if [[ -d $keys/.agentmesh-provision && -n $(ls -A "$keys/.agentmesh-provision") ]]; then why="files left in the staging directory"; return 1; fi
	for f in "$keys"/* "$keys"/.[!.]*; do
		[[ -e $f ]] || continue
		case ${f##*/} in
		"$ADMIN" | "$WALLETPW" | "$BINDING" | agentmesh-adb-wallet | .agentmesh-provision) ;;
		"$MARKER")
			[[ -f $f && ! -L $f ]] || { why="the marker is not a regular file"; return 1; }
			;;
		"$ACCT")
			((acct_phase)) || { why="stray entry in the keys directory: ${f##*/} (before the account phase's cases)"; return 1; }
			;;
		*) why="stray entry in the keys directory: ${f##*/}"; return 1 ;;
		esac
	done
	return 0
}

# result NAME OK: the secrets checks run whatever the assertions said, and a failure
# line is always redacted.
result() {
	local name=$1 ok=$2
	run=$((run + 1))
	load_secrets || ok=0
	leak_check || ok=0
	if ((ok)) && ! hygiene; then ok=0; fi
	if ((ok)); then
		passed=$((passed + 1))
		echo "PASS $name"
	else
		failed=$((failed + 1))
		failed_names+=("$name")
		redact "FAIL $name (exit $rc) ${why}: $out"
	fi
	why=""
	secrets=() secret_names=()
}

check() {
	if ! "$@"; then
		[[ -n $why ]] || why="failed: $*"
		return 1
	fi
}

# 1. First run.
fresh
prov --oci-only
ok=0
if check [ "$rc" -eq 0 ] &&
	check [ "$(calls 'iam compartment create')" -eq 1 ] &&
	check [ "$(calls 'db autonomous-database create')" -eq 1 ] &&
	check [ "$(calls 'generate-wallet')" -eq 1 ] &&
	check grep -q -- '--generate-type SINGLE' "$state/argv.log" &&
	check [ "$(mode "$keys/$ADMIN")" = 600 ] && check [ "$(mode "$keys/$WALLETPW")" = 600 ] && check [ "$(mode "$keys/$BINDING")" = 600 ] &&
	check grep -qE "^export $ADMIN='[A-Za-z0-9]{24}'\$" "$keys/$ADMIN" &&
	check grep -qE "^export $WALLETPW='[A-Za-z0-9]{24}'\$" "$keys/$WALLETPW" &&
	check [ "$(mode "$keys/agentmesh-adb-wallet")" = 700 ] &&
	check [ "$(jq -r 'keys | sort | join(",")' "$keys/$BINDING")" = "adb_ocid,compartment_ocid,oci_region,tenancy_ocid,wallet_adb_ocid,wallet_sha256" ] &&
	check [ "$(binding wallet_adb_ocid)" = "$(binding adb_ocid)" ] &&
	check [ "$(binding tenancy_ocid)" = fake_tenancy_0 ] &&
	check [ "$(jq -r '.oracle | keys | sort | join(",")' "$local/test-db.json")" = "adb_ocid,compartment_ocid,connect,tenancy_ocid,wallet_adb_ocid,wallet_dir,wallet_sha256" ] &&
	check [ "$(copyval adb_ocid)" = "$(binding adb_ocid)" ] && check [ "$(copyval connect)" = fakedb1_tp ] &&
	check [ "$(jq -r '.[0]."lifecycle-state"' "$state/adbs.json")" = AVAILABLE ] &&
	check [ "$(jq -r '.[0]."admin-pw-sha"' "$state/adbs.json")" = "$(keyval $ADMIN | shasum -a 256 | cut -d' ' -f1)" ]; then
	ok=1
fi
result "first run creates the compartment, one free-tier ADB, the binding and the wallet" $ok

# 2. Second run.
before=$(filesum "$keys/$ADMIN" "$keys/$WALLETPW" "$keys/$BINDING")$(walletsum)
clear_log
prov --oci-only
ok=0
if check [ "$rc" -eq 0 ] && check [ "$(mutating_calls)" -eq 0 ] &&
	check [ "$(filesum "$keys/$ADMIN" "$keys/$WALLETPW" "$keys/$BINDING")$(walletsum)" = "$before" ] &&
	check [ "$(grep -v -x -- '--version' "$state/argv.log" | sed -n 1p | grep -c 'iam compartment list')" -eq 1 ] &&
	check [ "$(grep -v -x -- '--version' "$state/argv.log" | sed -n 2p | grep -c 'iam compartment get')" -eq 1 ]; then
	ok=1
fi
result "second run changes nothing; its first cloud calls are the tenancy and the bound compartment" $ok

# 3. A failed create: the failure says what the run did and keeps the password file;
# the next run stops on the lone password file; after the manual step it creates one.
fresh
FAKE_OCI_FAIL_AT="db autonomous-database create" prov --oci-only
first_rc=$rc first_out=$out
pw_before=$(filesum "$keys/$ADMIN")
clear_log
prov --oci-only
ok=0
if check [ "$first_rc" -ne 0 ] && check died_after 'wrote the admin password file' "$first_out" && check grep -q 'is kept' <<<"$first_out" &&
	check [ "$(grep -c 'did not reach OCI' <<<"$first_out" || true)" -eq 0 ] &&
	check [ "$rc" -ne 0 ] && check stopped && check lone_audit &&
	check [ "$(mutating_calls)" -eq 0 ] && check [ "$(filesum "$keys/$ADMIN")" = "$pw_before" ]; then
	ok=1
fi
rm -f "${keys:?}/${ADMIN:?}"
clear_log
prov --oci-only
if ((ok)) && ! { check [ "$rc" -eq 0 ] && check [ "$(jq 'length' "$state/adbs.json")" -eq 1 ] && check [ "$(calls 'db autonomous-database create')" -eq 1 ]; }; then ok=0; fi
result "after a failed create the next run stops; with neither file present it creates exactly one ADB" $ok

# 4. A run that failed at generate-wallet.
fresh
FAKE_OCI_FAIL_AT="db autonomous-database generate-wallet" prov --oci-only
first_rc=$rc
clear_log
prov --oci-only
ok=0
if check [ "$first_rc" -ne 0 ] && check [ "$rc" -eq 0 ] &&
	check [ "$(calls 'db autonomous-database create')" -eq 0 ] && check [ "$(calls 'generate-wallet')" -eq 1 ] &&
	check [ -f "$keys/agentmesh-adb-wallet/tnsnames.ora" ]; then
	ok=1
fi
result "after a failed wallet step the next run creates no ADB and writes the wallet" $ok

# 5. A create whose reply was lost.
fresh
FAKE_OCI_FAIL_AFTER="db autonomous-database create" prov --oci-only
first_rc=$rc
clear_log
prov --oci-only
ok=0
if check [ "$first_rc" -ne 0 ] && check [ "$rc" -ne 0 ] && check stopped && check [ "$(mutating_calls)" -eq 0 ] && check [ ! -e "$keys/$BINDING" ]; then ok=1; fi
rm -f "${keys:?}/${ADMIN:?}"
clear_log
prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check stopped && check grep -q 'choose different names' <<<"$out" &&
	check [ "$(mutating_calls)" -eq 0 ] && check [ "$(jq 'length' "$state/adbs.json")" -eq 1 ]; }; then ok=0; fi
result "a create whose reply was lost stops every later run, never creating a second ADB" $ok

# 6. The bound database is gone, terminated or unreadable.
ok=1
for variant in 'adbs "[]"' 'adbs "map(.\"lifecycle-state\" = \"TERMINATED\")"' 'export FAKE_OCI_FAIL_AT="db autonomous-database get"'; do
	fresh
	prov --oci-only
	before=$(filesum "$keys/$ADMIN" "$keys/$BINDING")
	eval "$variant"
	clear_log
	prov --oci-only
	unset FAKE_OCI_FAIL_AT
	if ! { check [ "$rc" -ne 0 ] && check stopped && check grep -q 'to start over' <<<"$out" &&
		check grep -q 'only once you have matched its OCID to adb_ocid in' <<<"$out" && check [ "$(grep -c 'independently identified' <<<"$out" || true)" -eq 0 ] &&
		check grep -qF "remove $keys/$BINDING, $keys/$ADMIN and $keys/$ACCT to start over" <<<"$out" &&
		{ [[ $variant != export* ]] || check grep -q 'run again first' <<<"$out"; } &&
		check [ "$(mutating_calls)" -eq 0 ] && check [ "$(filesum "$keys/$ADMIN" "$keys/$BINDING")" = "$before" ]; }; then
		why="$variant: $why"
		ok=0
		break
	fi
done
result "a bound database that is gone, terminated or unreadable stops the run, changing nothing" $ok

# 7. A binding without the admin password file.
fresh
prov --oci-only
rm -f "${keys:?}/${ADMIN:?}"
clear_log
prov --oci-only
ok=0
if check [ "$rc" -ne 0 ] && check stopped && check console_opening && check hand_write && check grep -qF "write it into $keys/$ADMIN yourself" <<<"$out" &&
	check [ "$(cloud_calls)" -eq 0 ] && check [ ! -e "$keys/$ADMIN" ]; then
	ok=1
fi
result "a binding without the admin password file stops, naming the console reset and the file" $ok

# 8. No free-tier quota, or an unknown limit; another limits failure is reported as itself.
fresh
echo 0 >"$state/quota"
prov --oci-only
ok=0
if check [ "$rc" -ne 0 ] && check grep -q 'Always Free' <<<"$out" && check grep -q 'adb-free-count' <<<"$out" &&
	check grep -q 'home region' <<<"$out" && check [ "$(calls 'db autonomous-database create')" -eq 0 ]; then
	ok=1
fi
fresh
echo unknown >"$state/quota"
prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'unknown' <<<"$out" && check [ "$(calls 'db autonomous-database create')" -eq 0 ]; }; then ok=0; fi
fresh
FAKE_OCI_FAIL_AT="limits resource-availability get" prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'limits query' <<<"$out" && check [ "$(calls 'db autonomous-database create')" -eq 0 ]; }; then ok=0; fi
if ((ok)) && grep -q 'unknown' <<<"$out"; then why="reported as unknown"; ok=0; fi
fresh
FAKE_OCI_FAIL_AT="iam compartment create" prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'could not create the compartment' <<<"$out" && check grep -q 'home region' <<<"$out"; }; then ok=0; fi
result "no quota or an unknown limit names the limit; other limits and compartment-create failures name the home region rule" $ok

# 9. Configuration errors and unknown inputs.
fresh
rm -f "${local:?}/test-adb.json"
prov --oci-only
ok=0
if check [ "$rc" -ne 0 ] && check grep -q 'test-adb.json' <<<"$out" && check [ "$(cloud_calls)" -eq 0 ]; then ok=1; fi
jq '.compartment_name = ""' <<<"$config" >"$local/test-adb.json"
prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'compartment_name' <<<"$out" && check [ "$(cloud_calls)" -eq 0 ]; }; then ok=0; fi
jq '. + {extra_key: "x"}' <<<"$config" >"$local/test-adb.json"
prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'extra_key' <<<"$out" && check [ "$(cloud_calls)" -eq 0 ]; }; then ok=0; fi
jq '.adb_db_name = "A123456789012345678901234567890"' <<<"$config" >"$local/test-adb.json"
prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'adb_db_name' <<<"$out" && check [ "$(cloud_calls)" -eq 0 ] && check [ ! -e "$keys/$ADMIN" ]; }; then ok=0; fi
printf '%s\n' "$config" >"$local/test-adb.json"
for arg in --bogus --adopt --reset-admin-password; do
	prov --oci-only "$arg"
	if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q -- "'$arg'" <<<"$out" && check [ "$(cloud_calls)" -eq 0 ]; }; then ok=0; fi
done
set +e
fo=$(oci --profile p iam compartment list --bogus-flag 2>&1)
frc1=$?
fo2=$(oci --profile p db autonomous-database delete 2>&1)
frc2=$?
echo 'not json' >"$c/bad.json"
fo3=$(oci --profile p iam compartment list --from-json "file://$c/bad.json" 2>&1)
frc3=$?
set -e
rm -f "${c:?}/bad.json"
if ((ok)) && ! { check [ "$frc1" -ne 0 ] && check grep -q -- '--bogus-flag' <<<"$fo" && check [ "$frc2" -ne 0 ] && check grep -q 'db autonomous-database delete' <<<"$fo2" &&
	check [ "$frc3" -ne 0 ] && check grep -q -- '--from-json input is not a JSON object' <<<"$fo3"; }; then ok=0; fi
result "missing or unknown configuration, unknown arguments and unknown fake flags are refused" $ok

# 10. A binding with an unknown, mistyped or empty field fails.
ok=1
for variant in '. + {extra: "x"}' '.adb_ocid = 7' '.tenancy_ocid = ""' '.oci_region = ["x"]' 'del(.compartment_ocid)'; do
	fresh
	prov --oci-only
	bindjq "$variant"
	clear_log
	prov --oci-only
	if ! { check [ "$rc" -ne 0 ] && check grep -q "$BINDING" <<<"$out" && check [ "$(mutating_calls)" -eq 0 ]; }; then
		why="$variant: $why"
		ok=0
		break
	fi
done
result "a binding with an unknown, mistyped, empty or missing field fails, with no create" $ok

# 11. Overlapping runs: the lock lives in the keys directory.
fresh
mkdir "$keys/.agentmesh-provision.lock"
prov --oci-only
ok=0
if check [ "$rc" -ne 0 ] && check grep -q '.agentmesh-provision.lock' <<<"$out" && check [ "$(cloud_calls)" -eq 0 ] &&
	check [ -d "$keys/.agentmesh-provision.lock" ]; then
	ok=1
fi
rmdir "$keys/.agentmesh-provision.lock"
result "a run started while another holds the lock fails naming it, with no cloud call" $ok

# 12. Secrets, after a run stopped at generate-wallet.
fresh
FAKE_OCI_FAIL_AT="db autonomous-database generate-wallet" prov --oci-only
ok=0
if check [ "$rc" -ne 0 ] && check [ -f "$keys/$ADMIN" ] && check [ ! -e "$keys/.agentmesh-provision.lock" ] &&
	check [ -z "$(find "$local" -type f ! -name test-adb.json ! -name test-db.json)" ]; then
	ok=1
fi
result "no secret in arguments or output and no leftover input or zip, a stopped run included" $ok

# 13. No binding, but a database of the display name exists.
fresh
jq -n '[{id: "fake_compartment_50", name: "fake-compartment-x", "compartment-id": "fake_tenancy_0", "lifecycle-state": "ACTIVE"}]' >"$state/compartments.json"
jq -n "[$match]" >"$state/adbs.json"
prov --oci-only
ok=0
if check [ "$rc" -ne 0 ] && check stopped && check grep -q 'fake-adb-display' <<<"$out" &&
	check grep -q 'will not use it or create' <<<"$out" && check grep -q 'choose different names' <<<"$out" &&
	check grep -q 'leave every database found untouched' <<<"$out" && check no_terminate_offer &&
	check [ "$(mutating_calls)" -eq 0 ] && check [ ! -e "$keys/$BINDING" ] && check [ ! -e "$keys/$ADMIN" ]; then
	ok=1
fi
fresh
jq -n '[{id: "fake_compartment_50", name: "fake-compartment-x", "compartment-id": "fake_tenancy_0", "lifecycle-state": "ACTIVE"}]' >"$state/compartments.json"
jq -n "[$match, ($match | .id = \"fake_adb_52\")]" >"$state/adbs.json"
prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check stopped && check grep -q '2 databases named fake-adb-display exist' <<<"$out" &&
	check grep -q 'will not use them or create another next to them' <<<"$out" &&
	check grep -q 'leave every database found untouched' <<<"$out" && check no_terminate_offer && check [ "$(mutating_calls)" -eq 0 ] && check [ ! -e "$keys/$ADMIN" ]; }; then
	why="two matches: $why"
	ok=0
fi
result "no binding and one or two databases of the display name: stops with the manual step" $ok

# 14. A binding that does not hold stops, changing nothing.
ok=1
for variant in \
	'adbs "map(.\"compartment-id\" = \"fake_compartment_99\")"' \
	'adbs "map(.\"display-name\" = \"fake-adb-other\")"' \
	'adbs "map(.\"db-name\" = \"OTHERDB\")"' \
	'adbs "map(.\"is-free-tier\" = false)"' \
	'adbs "map(.\"db-workload\" = \"DW\")"' \
	'adbs "map(.\"is-mtls-connection-required\" = false)"' \
	'adbs "map(.\"db-version\" = \"19c\")"' \
	'jq "map(.name = \"renamed-compartment\")" "$state/compartments.json" >"$state/x" && mv "$state/x" "$state/compartments.json"' \
	'echo fake_tenancy_8 >"$state/tenancy"' \
	'bindjq ".oci_region = \"otherregion\""'; do
	fresh
	prov --oci-only
	eval "$variant"
	before=$(filesum "$keys/$ADMIN" "$keys/$BINDING" "$keys/$WALLETPW")$(walletsum)
	clear_log
	prov --oci-only
	if ! { check [ "$rc" -ne 0 ] && check stopped && check [ "$(mutating_calls)" -eq 0 ] &&
		check [ "$(calls 'iam compartment create')" -eq 0 ] &&
		check [ "$(filesum "$keys/$ADMIN" "$keys/$BINDING" "$keys/$WALLETPW")$(walletsum)" = "$before" ]; }; then
		why="$variant: $why"
		ok=0
		break
	fi
done
result "a binding that does not hold (compartment, names, free tier, OLTP, mTLS, version, tenancy, region) stops" $ok

# 15. A wallet whose provenance does not hold is regenerated; the admin password is untouched.
fresh
prov --oci-only
admin_before=$(filesum "$keys/$ADMIN")
wpw_before=$(filesum "$keys/$WALLETPW")
bindjq '.wallet_adb_ocid = "fake_adb_98"'
clear_log
prov --oci-only
ok=0
if check [ "$rc" -eq 0 ] && check [ "$(calls 'generate-wallet')" -eq 1 ] && check [ "$(calls 'db autonomous-database create')" -eq 0 ] &&
	check grep -q -- "--autonomous-database-id $(binding adb_ocid)" <<<"$(grep generate-wallet "$state/argv.log")" &&
	check [ "$(binding wallet_adb_ocid)" = "$(binding adb_ocid)" ] &&
	check [ "$(filesum "$keys/$ADMIN")" = "$admin_before" ] && check [ "$(filesum "$keys/$WALLETPW")" != "$wpw_before" ]; then
	ok=1
fi
sha_before=$(binding wallet_sha256)
echo "# changed" >>"$keys/agentmesh-adb-wallet/sqlnet.ora"
clear_log
prov --oci-only
if ((ok)) && ! { check [ "$rc" -eq 0 ] && check [ "$(calls 'generate-wallet')" -eq 1 ] &&
	check [ "$(binding wallet_sha256)" != "$sha_before" ] &&
	check [ "$(grep -c '# changed' "$keys/agentmesh-adb-wallet/sqlnet.ora" || true)" -eq 0 ] &&
	check [ "$(filesum "$keys/$ADMIN")" = "$admin_before" ]; }; then ok=0; fi
result "a wallet whose provenance does not hold is regenerated; the admin password file is untouched" $ok

# 16. The wait loop: STOPPING is waited through, then started; AVAILABLE_NEEDS_ATTENTION fails naming it.
fresh
prov --oci-only
adbs 'map(."lifecycle-state" = "STOPPING")'
clear_log
prov --oci-only
ok=0
if check [ "$rc" -eq 0 ] && check [ "$(calls 'autonomous-database start')" -eq 1 ] &&
	check [ "$(calls 'autonomous-database get')" -ge 3 ]; then
	ok=1
fi
adbs 'map(."lifecycle-state" = "RESTARTING")'
prov --oci-only
if ((ok)) && ! check [ "$rc" -eq 0 ]; then why="RESTARTING: $why"; ok=0; fi
adbs 'map(."lifecycle-state" = "AVAILABLE_NEEDS_ATTENTION")'
prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'AVAILABLE_NEEDS_ATTENTION' <<<"$out"; }; then ok=0; fi
result "STOPPING and RESTARTING are waited through, a stopped database started; AVAILABLE_NEEDS_ATTENTION fails naming it" $ok

# 17. A password candidate containing "admin" is never used. The candidate is served
# only to "rand -base64" (the password generator), never to stagetemp's "rand -hex".
# admin_free_password: the admin password holds no "admin" (no value is printed).
admin_free_password() {
	local v
	v=$(keyval $ADMIN)
	[[ -n $v && ! ${v,,} =~ admin ]] || { why="the admin password contains admin"; return 1; }
}
fresh
stub=$c/stubbin
mkdir "$stub"
cat >"$stub/openssl" <<STUB
#!/bin/sh
if [ "\$1" = rand ] && [ "\$2" = -base64 ] && [ ! -e "$c/admin-served" ]; then
	: >"$c/admin-served"
	echo "xAdmin9Kq2Lm4Np6Rs8Tv0WxYz1Ab3Cd5Ef7Gh9Ij2Kl4Mn6"
	exit 0
fi
exec "$real_openssl" "\$@"
STUB
chmod +x "$stub/openssl"
PATH="$stub:$PATH" prov --oci-only
ok=0
if check [ "$rc" -eq 0 ] && check [ -e "$c/admin-served" ] &&
	check admin_free_password; then
	ok=1
fi
result "a password candidate containing admin is discarded" $ok

# 18. Key and wallet files with the wrong mode, or a symlink, are refused.
ok=1
for variant in 'chmod 644 "$keys/$ADMIN"' 'chmod 644 "$keys/$BINDING"' 'chmod 644 "$keys/agentmesh-adb-wallet/tnsnames.ora"' 'chmod 755 "$keys/agentmesh-adb-wallet"' \
	'mv "$keys/$WALLETPW" "$c/w" && ln -s "$c/w" "$keys/$WALLETPW"' \
	'(umask 077 && : >"$keys/agentmesh-adb-wallet/..hidden")' \
	'(umask 077 && : >"$keys/agentmesh-adb-wallet/a b")' \
	'mkdir -m 700 "$keys/agentmesh-adb-wallet/sub"'; do
	fresh
	prov --oci-only
	eval "$variant"
	clear_log
	prov --oci-only
	if ! { check [ "$rc" -ne 0 ] && check [ "$(cloud_calls)" -eq 0 ]; }; then
		why="$variant: $why"
		ok=0
		break
	fi
	chmod 600 "$keys/$ADMIN" "$keys/$BINDING" "$keys/agentmesh-adb-wallet/tnsnames.ora" 2>/dev/null || true
	chmod 700 "$keys/agentmesh-adb-wallet"
	rm -f "${keys:?}/${WALLETPW:?}"
done
out=""
result "a key, binding or wallet file with the wrong mode, a symlink, or an unexpected wallet entry is refused" $ok

# 19. A killed run leaves no lock or temporary file; only the staging directory is swept.
fresh
set +e
FAKE_OCI_SLEEP_AT="db autonomous-database generate-wallet" bash "$script" --oci-only >"$c/bg.out" 2>&1 &
pid=$!
for _ in $(seq 1 100); do
	[[ -e $state/sleeping ]] && break
	perl -e 'select(undef, undef, undef, 0.1)'
done
kill -TERM "$pid"
[[ -s $state/sleeping ]] && kill -TERM "$(cat "$state/sleeping")" 2>/dev/null
wait "$pid"
krc=$?
set -e
out=$(cat "$c/bg.out")
ok=0
if check [ -e "$state/sleeping" ] && check [ "$krc" -ne 0 ] && check [ ! -e "$keys/.agentmesh-provision.lock" ]; then ok=1; fi
(umask 077 && : >"$keys/.agentmesh-provision/stale1" && : >"$keys/.provision.unrelated")
prov --oci-only
if ((ok)) && ! { check [ "$rc" -eq 0 ] && check [ ! -e "$keys/.agentmesh-provision/stale1" ] && check [ -e "$keys/.provision.unrelated" ]; }; then ok=0; fi
rm -f "${keys:?}/.provision.unrelated"
result "a killed run leaves no lock; a later run sweeps only the staging directory" $ok

# 20. A closed stdout or a closed pipe releases the lock and leaves nothing behind.
fresh
set +e
bash "$script" --oci-only >&- 2>/dev/null
crc=$?
bash "$script" --oci-only 2>/dev/null | true
set -e
ok=0
if check [ "$crc" -ne 0 ] && check [ ! -e "$keys/.agentmesh-provision.lock" ]; then ok=1; fi
out=""
result "a closed stdout or pipe releases the lock and leaves no temporary file" $ok

# 28. A rerun keeps other keys in "oracle" and other top-level keys of the copy.
fresh
prov --oci-only
jq '.oracle.identity_attr = "kept1" | .other = "kept2"' "$local/test-db.json" >"$c/x" && mv "$c/x" "$local/test-db.json"
prov --oci-only
ok=0
if check [ "$rc" -eq 0 ] && check [ "$(copyval identity_attr)" = kept1 ] && check [ "$(jq -r .other "$local/test-db.json")" = kept2 ] &&
	check [ "$(copyval adb_ocid)" = "$(binding adb_ocid)" ]; then ok=1; fi
result "the copy keeps other keys in oracle and other top-level keys" $ok

# 21. A second worktree on the same machine uses the machine-wide binding.
fresh
prov --oci-only
before=$(filesum "$keys/$ADMIN" "$keys/$BINDING" "$keys/$WALLETPW")$(walletsum)
local=$c/local2
mkdir "$local"
cp "$c/local/test-adb.json" "$local/"
export AGENTMESH_LOCAL_DIR=$local
clear_log
prov --oci-only
ok=0
if check [ "$rc" -eq 0 ] && check [ "$(mutating_calls)" -eq 0 ] &&
	check [ "$(filesum "$keys/$ADMIN" "$keys/$BINDING" "$keys/$WALLETPW")$(walletsum)" = "$before" ] &&
	check [ "$(copyval adb_ocid)" = "$(binding adb_ocid)" ]; then
	ok=1
fi
result "a second worktree uses the machine-wide binding and writes its own copy, changing nothing" $ok

# 22. The fake refuses a create below 23, without mTLS, or not OLTP.
fresh
ok=1
for body in '{"dbVersion":"19c","isMtlsConnectionRequired":true,"dbWorkload":"OLTP"}' '{"dbVersion":"23ai","isMtlsConnectionRequired":false,"dbWorkload":"OLTP"}' '{"dbVersion":"23ai","isMtlsConnectionRequired":true,"dbWorkload":"DW"}'; do
	jq --argjson b "$body" -n '{compartmentId: "fake_compartment_1", displayName: "d", dbName: "D", adminPassword: "x", isFreeTier: true} + $b' >"$c/in.json"
	set +e
	oci db autonomous-database create --from-json "file://$c/in.json" >/dev/null 2>&1
	frc=$?
	set -e
	[[ $frc -ne 0 ]] || { why="fake accepted $body"; ok=0; }
done
rm -f "${c:?}/in.json"
out=""
result "the fake refuses a create below version 23, without mTLS, or not OLTP" $ok

# 23. The first-use name check: TERMINATING counts as a match; a malformed list reply stops.
ok=1
for raw in TERMINATING '{"data": null}' '{"other": []}' '{"data": {}}' '[]' 'not json' '{"data": ["x"]}'; do
	fresh
	jq -n '[{id: "fake_compartment_50", name: "fake-compartment-x", "compartment-id": "fake_tenancy_0", "lifecycle-state": "ACTIVE"}]' >"$state/compartments.json"
	if [[ $raw == TERMINATING ]]; then
		jq -n "[$match | .\"lifecycle-state\" = \"TERMINATING\"]" >"$state/adbs.json"
		prov --oci-only
	else
		FAKE_OCI_ADB_LIST_RAW=$raw prov --oci-only
	fi
	if ! { check [ "$rc" -ne 0 ] && check [ "$(calls 'db autonomous-database create')" -eq 0 ] && check [ ! -e "$keys/$ADMIN" ] &&
		check [ ! -e "$keys/$BINDING" ]; }; then
		why="$raw: $why"
		ok=0
		break
	fi
	if [[ $raw == TERMINATING ]] && ! check stopped; then why="$raw: $why"; ok=0; break; fi
	if [[ $raw != TERMINATING ]] && ! check grep -q 'unexpected shape; no database was created' <<<"$out"; then why="$raw: $why"; ok=0; break; fi
done
# After this run created the compartment, the failure says so.
fresh
FAKE_OCI_ADB_LIST_RAW='{"data": {}}' prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check died_after 'created the compartment fake-compartment-x' &&
	check [ "$(calls 'db autonomous-database create')" -eq 0 ] && check [ ! -e "$keys/$ADMIN" ]; }; then
	why="compartment created: $why"
	ok=0
fi
result "the first-use name check stops on a TERMINATING match or a malformed list reply, saying what the run did" $ok

# 24. The real CLI prints nothing for an empty list; a first run still works.
fresh
FAKE_OCI_EMPTY_LIST=silent prov --oci-only
ok=0
if check [ "$rc" -eq 0 ] && check [ "$(calls 'db autonomous-database create')" -eq 1 ] && check [ -e "$keys/$BINDING" ]; then ok=1; fi
silent_out=$(FAKE_OCI_EMPTY_LIST=silent oci db autonomous-database list --compartment-id fake_compartment_77 --all)
loud_out=$(oci db autonomous-database list --compartment-id fake_compartment_77 --all)
if ((ok)) && ! { check [ -z "$silent_out" ] && check [ "$(jq -c . <<<"$loud_out")" = '{"data":[]}' ]; }; then ok=0; fi
result "an empty list printed as nothing or as an empty data array both lead to a create" $ok

# 25. The copy for later tasks is published through an exclusive temporary file.
fresh
# The old predictable names were test-db.json.tmp.<pid> and .new; "exec" keeps the pid.
target=$c/outside
(umask 077 && echo untouched >"$target")
set +e
out=$(bash -c 'ln -s "$1" "$2/test-db.json.tmp.$$" && mkdir "$2/test-db.json.tmp.$$.new" && echo "$$" >"$3/pid" && exec bash "$4" --oci-only' \
	_ "$target" "$local" "$c" "$script" 2>&1)
rc=$?
set -e
p=$(cat "$c/pid")
ok=0
if check [ "$rc" -eq 0 ] && check [ "$(cat "$target")" = untouched ] && check [ -L "$local/test-db.json.tmp.$p" ] &&
	check [ -d "$local/test-db.json.tmp.$p.new" ] && check [ "$(copyval adb_ocid)" = "$(binding adb_ocid)" ] &&
	check [ -z "$(find "$local" -name '.test-db.json.*')" ]; then
	ok=1
fi
rm -rf "${local:?}/test-db.json.tmp.$p" "${local:?}/test-db.json.tmp.$p.new" "${c:?}/pid"
# A symlinked copy file or a symlinked .local directory is refused.
rm -f "$local/test-db.json"
ln -s "$target" "$local/test-db.json"
prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'test-db.json' <<<"$out" && check [ "$(cat "$target")" = untouched ]; }; then ok=0; fi
rm -f "$local/test-db.json"
mv "$local" "$c/reallocal"
ln -s "$c/reallocal" "$local"
prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'symlink' <<<"$out" && check [ ! -e "$c/reallocal/test-db.json" ]; }; then ok=0; fi
# A symlinked .local is refused before its configuration is read.
mkdir "$c/emptylocal"
ln -s "$c/emptylocal" "$c/locallink"
AGENTMESH_LOCAL_DIR=$c/locallink prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'locallink is a symlink' <<<"$out" &&
	check [ "$(grep -c 'not found' <<<"$out" || true)" -eq 0 ]; }; then ok=0; fi
result "the copy is published through an exclusive temporary file; planted names and symlinks are never written through" $ok

# 26. A stop after the run changed something says what it did.
fresh
FAKE_OCI_FAIL_AT="db autonomous-database get" prov --oci-only
ok=0
if check [ "$rc" -ne 0 ] && check stopped_after 'created the database' && check grep -q 'wrote the admin password file' <<<"$out" &&
	check grep -q 'run again first' <<<"$out" && check [ -e "$keys/$BINDING" ]; then
	ok=1
fi
clear_log
prov --oci-only
if ((ok)) && ! { check [ "$rc" -eq 0 ] && check [ "$(calls 'db autonomous-database create')" -eq 0 ]; }; then ok=0; fi
result "a failed first read after a successful create says what the run did, and the next run continues" $ok

# 27. A wallet zip entry that is not a regular file is refused, whatever its type.
fresh
FAKE_OCI_WALLET_FIFO=1 prov --oci-only
ok=0
if check [ "$rc" -ne 0 ] && check grep -q 'not a regular file' <<<"$out" && check [ ! -e "$keys/agentmesh-adb-wallet" ] &&
	check [ -z "$(binding wallet_sha256)" ]; then
	ok=1
fi
result "a wallet zip entry of an unrecognized type (a FIFO) is refused" $ok

# 29. A create whose reply was lost in checkout A, then checkout B, configured for
# another region, compartment and names, on the same key store: B stops before any
# cloud call, keeps the password file, prints its modification time, and never
# advises removing it without the reconciliation condition. The manual step's own
# path then works: a binding recorded by hand for A's database completes from A.
fresh
FAKE_OCI_FAIL_AFTER="db autonomous-database create" prov --oci-only
first_rc=$rc
pw_before=$(filesum "$keys/$ADMIN")
when=$(mtime_utc "$keys/$ADMIN")
local_a=$local
local=$c/local-b
mkdir "$local"
jq '.oci_region = "otherregion" | .compartment_name = "fake-compartment-y" | .adb_display_name = "fake-adb-b" | .adb_db_name = "FAKEDB2"' \
	<<<"$config" >"$local/test-adb.json"
export AGENTMESH_LOCAL_DIR=$local
clear_log
prov --oci-only
ok=0
if check [ "$first_rc" -ne 0 ] && check [ "$rc" -ne 0 ] && check stopped && check [ "$(cloud_calls)" -eq 0 ] &&
	check [ "$(filesum "$keys/$ADMIN")" = "$pw_before" ] && check [ ! -e "$keys/$BINDING" ] &&
	check grep -q "manual step: keep .*$ADMIN" <<<"$out" && check grep -qF -- "The modification time, $when, only narrows the candidates" <<<"$out" &&
	check lone_audit && check [ "$(grep -c -e 'did not reach OCI' -e 'to start over' <<<"$out" || true)" -eq 0 ]; then
	ok=1
fi
# The file's time moved forward past the create (as a hand edit would): the step is the same.
step_before=$(sed -n 's/^provision-test-adb: manual step: //p' <<<"$out")
touch "$keys/$ADMIN"
when2=$(mtime_utc "$keys/$ADMIN")
prov --oci-only
step_after=$(sed -n 's/^provision-test-adb: manual step: //p' <<<"$out")
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check lone_audit && check [ "${step_after//"$when2"/T}" = "${step_before//"$when"/T}" ]; }; then
	why="after touch: $why"
	ok=0
fi
local=$local_a
export AGENTMESH_LOCAL_DIR=$local
(umask 077 && jq -n --arg c "$(jq -r '.[0].id' "$state/compartments.json")" --arg a "$(jq -r '.[0].id' "$state/adbs.json")" \
	'{oci_region: "fakeregion", tenancy_ocid: "fake_tenancy_0", compartment_ocid: $c, adb_ocid: $a}' >"$keys/$BINDING")
clear_log
prov --oci-only
if ((ok)) && ! { check [ "$rc" -eq 0 ] && check [ "$(calls 'db autonomous-database create')" -eq 0 ] && check [ "$(calls 'generate-wallet')" -eq 1 ] &&
	check [ "$(filesum "$keys/$ADMIN")" = "$pw_before" ] && check [ "$(binding wallet_adb_ocid)" = "$(binding adb_ocid)" ]; }; then
	why="binding recorded by hand: $why"
	ok=0
fi
result "a lone password file from another checkout is kept, with a guarded reconciliation step; a binding recorded by hand completes" $ok

# 30. The harness itself: a failure line is redacted whatever the assertions said (a
# rotated value by its shape), and an empty key value fails as itself, never as a
# pattern that matches everything. result runs in a subshell: the counters stay.
fresh
probe=Zq8Lr2Mx7Np4Ks1Vt6Wy3Hb0
rotated=Ab3Cd5Ef7Gh9Ij2Kl4Mn6Pq8
(umask 077 && printf "export %s='%s'\n" "$ADMIN" "$probe" >"$keys/$ADMIN")
out="the run printed $probe and $rotated" rc=1
line=$(result "probe: a failed assertion" 0)
ok=1
[[ $line == FAIL* ]] || { why="the probe did not fail"; ok=0; }
[[ $line != *"$probe"* && $line != *"$rotated"* ]] || { why="the probe's failure line shows a value"; ok=0; }
[[ $line == *"value of $ADMIN leaked"* ]] || { why="the probe's failure line does not report the leak"; ok=0; }
(umask 077 && printf "export %s=''\n" "$ADMIN" >"$keys/$ADMIN")
out="any output at all" rc=0
line=$(result "probe: an empty value" 1)
if ((ok)) && ! [[ $line == FAIL* && $line == *"holds an empty value"* && $line != *leaked* ]]; then why="an empty value was not reported as itself"; ok=0; fi
rm -f "${keys:?}/${ADMIN:?}"
out="" rc=0
result "the harness redacts failure output whatever the assertions said and refuses an empty key value" $ok

# 31. A wallet listing or digest that fails is never accepted or recorded. The find
# stub lists all but the hidden entry and tnsnames.ora, then fails: STUB_FIND=enum for
# the listing of the wallet directory, STUB_FIND=sum for the digest's listing (the only
# "find ."), wherever it runs. With STUB_DGST=1 the openssl stub fails the digest of
# any tnsnames.ora (the script digests only wallet files).
wstub=$top/wstub
mkdir "$wstub"
cat >"$wstub/find" <<STUB
#!/bin/sh
hit=0
case "\${STUB_FIND:-}" in
enum) case "\$1" in */agentmesh-adb-wallet) hit=1 ;; esac ;;
sum) [ "\$1" = . ] && hit=1 ;;
esac
if [ \$hit = 1 ]; then
	"$real_find" "\$@" | perl -0 -ne 'print unless /hidden|tnsnames/'
	exit 1
fi
exec "$real_find" "\$@"
STUB
cat >"$wstub/openssl" <<STUB
#!/bin/sh
if [ "\$1" = dgst ] && [ -n "\${STUB_DGST:-}" ]; then
	for a in "\$@"; do last=\$a; done
	case "\$last" in *tnsnames.ora) exit 1 ;; esac
fi
exec "$real_openssl" "\$@"
STUB
chmod +x "$wstub/find" "$wstub/openssl"
ok=1
# The listing of a kept wallet fails: a planted entry would go unseen.
fresh
prov --oci-only
(umask 077 && : >"$keys/agentmesh-adb-wallet/..hidden")
before=$(filesum "$keys/$BINDING" "$keys/$WALLETPW")$(walletsum)
clear_log
STUB_FIND=enum PATH="$wstub:$PATH" prov --oci-only
if ! { check [ "$rc" -ne 0 ] && check grep -q 'could not list' <<<"$out" && check [ "$(calls 'generate-wallet')" -eq 0 ] &&
	check [ "$(filesum "$keys/$BINDING" "$keys/$WALLETPW")$(walletsum)" = "$before" ]; }; then
	why="listing: $why"
	ok=0
fi
rm -f "$keys/agentmesh-adb-wallet/..hidden"
# The digest of a kept wallet cannot list its files: no regeneration, nothing changes.
fresh
prov --oci-only
before=$(filesum "$keys/$BINDING" "$keys/$WALLETPW")$(walletsum)
clear_log
STUB_FIND=sum PATH="$wstub:$PATH" prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'could not list' <<<"$out" && check [ "$(calls 'generate-wallet')" -eq 0 ] &&
	check [ "$(filesum "$keys/$BINDING" "$keys/$WALLETPW")$(walletsum)" = "$before" ]; }; then
	why="digest at reuse: $why"
	ok=0
fi
# The digest of a new wallet cannot list its files: no provenance is recorded; the next run completes.
fresh
STUB_FIND=sum PATH="$wstub:$PATH" prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'could not list' <<<"$out" && check [ -z "$(binding wallet_sha256)" ]; }; then
	why="digest at record: $why"
	ok=0
fi
clear_log
prov --oci-only
if ((ok)) && ! { check [ "$rc" -eq 0 ] && check [ -n "$(binding wallet_sha256)" ] && check [ "$(calls 'db autonomous-database create')" -eq 0 ]; }; then
	why="after digest at record: $why"
	ok=0
fi
# One file's digest fails: no provenance is recorded.
fresh
STUB_DGST=1 PATH="$wstub:$PATH" prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'could not hash' <<<"$out" && check [ -z "$(binding wallet_sha256)" ]; }; then
	why="file digest: $why"
	ok=0
fi
# A refresh of a kept wallet whose candidate digest fails: the digest is taken in
# staging, so the installed wallet, its password file and the binding are untouched.
fresh
prov --oci-only
bindjq '.wallet_adb_ocid = "fake_adb_98"'
before=$(filesum "$keys/$BINDING" "$keys/$WALLETPW")$(walletsum)
clear_log
STUB_DGST=1 PATH="$wstub:$PATH" prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'could not hash' <<<"$out" && check [ "$(calls 'generate-wallet')" -eq 1 ] &&
	check [ "$(filesum "$keys/$BINDING" "$keys/$WALLETPW")$(walletsum)" = "$before" ]; }; then
	why="refresh with a failed candidate digest: $why"
	ok=0
fi
# A failure after the swap, on a second run, says the run replaced the wallet: an oci
# wrapper corrupts the derived copy right after generate-wallet, so the final read fails.
fresh
prov --oci-only
bindjq '.wallet_adb_ocid = "fake_adb_98"'
cstub=$c/cstub
mkdir "$cstub"
cat >"$cstub/oci" <<STUB
#!/bin/sh
bash "$here/fake-oci" "\$@"
rc=\$?
case "\$*" in *"generate-wallet"*) [ \$rc = 0 ] && echo 'not json' >"$local/test-db.json" ;; esac
exit \$rc
STUB
chmod +x "$cstub/oci"
clear_log
PATH="$cstub:$PATH" prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'test-db.json cannot be read' <<<"$out" &&
	check died_after 'replaced the wallet agentmesh-adb-wallet and its password file AGENTMESH_TEST_ADB_WALLET_PW'; }; then
	why="failure after the swap: $why"
	ok=0
fi
result "a failed wallet listing or digest is never accepted or recorded, and a failure after the swap says so" $ok

# 32. The password variable never reaches a child process, whether the caller exported
# a variable named pw or the shell inherited allexport. The chmod stub (genpw runs it
# while the password is held) records that it ran, and whether a variable named pw is
# in its environment, never its value.
estub=$top/estub
mkdir "$estub"
cat >"$estub/chmod" <<STUB
#!/bin/sh
: >>"\$FAKE_OCI_STATE/chmod-ran"
if [ -n "\${pw+x}" ]; then : >>"\$FAKE_OCI_STATE/pw-in-env"; fi
exec "$real_chmod" "\$@"
STUB
"$real_chmod" +x "$estub/chmod"
fresh
pw=synthetic-marker-not-a-secret PATH="$estub:$PATH" prov --oci-only
ok=0
if check [ "$rc" -eq 0 ] && check [ -e "$state/chmod-ran" ] && check [ ! -e "$state/pw-in-env" ]; then ok=1; fi
fresh
set +e
out=$(env SHELLOPTS=allexport PATH="$estub:$PATH" bash "$script" --oci-only 2>&1)
rc=$?
set -e
if ((ok)) && ! { check [ "$rc" -eq 0 ] && check [ -e "$state/chmod-ran" ] && check [ ! -e "$state/pw-in-env" ]; }; then
	why="allexport: $why"
	ok=0
fi
result "the password variable never reaches a child's environment (an exported pw, or allexport)" $ok

# 33. An existing copy that cannot be read, or is not exactly one JSON object, fails
# the run before any cloud call and keeps its bytes.
ok=1
for variant in unreadable '[1, 2]' '{"a": 1} {"b": 2}' 'not json' empty; do
	if [[ $variant == unreadable && $(id -u) == 0 ]]; then
		skipped=$((skipped + 1))
		echo "SKIP the unreadable-copy variant of case 33 (running as root: chmod 000 does not block reads)"
		continue
	fi
	fresh
	case $variant in
	unreadable) printf '{"other": "x"}\n' >"$local/test-db.json" ;;
	empty) : >"$local/test-db.json" ;;
	*) printf '%s\n' "$variant" >"$local/test-db.json" ;;
	esac
	before=$(filesum "$local/test-db.json")
	[[ $variant != unreadable ]] || chmod 000 "$local/test-db.json"
	prov --oci-only
	chmod 600 "$local/test-db.json"
	if ! { check [ "$rc" -ne 0 ] && check grep -q 'test-db.json cannot be read or is not exactly one JSON object' <<<"$out" &&
		check [ "$(cloud_calls)" -eq 0 ] && check [ "$(filesum "$local/test-db.json")" = "$before" ]; }; then
		why="$variant: $why"
		ok=0
		break
	fi
done
result "an unreadable copy, or one that is not exactly one JSON object, fails before any cloud call and keeps its bytes" $ok

# 34. A reply that lacks a field fails naming the field, never as a mismatch.
ok=1
for variant in 'jq "map(del(.name))" "$state/compartments.json" >"$state/x" && mv "$state/x" "$state/compartments.json"' \
	'adbs "map(del(.\"display-name\"))"'; do
	fresh
	prov --oci-only
	eval "$variant"
	clear_log
	prov --oci-only
	if ! { check [ "$rc" -ne 0 ] && check grep -q 'oci output has no' <<<"$out" &&
		check [ "$(grep -c -e 'is not named' -e 'display name is not' <<<"$out" || true)" -eq 0 ] && check [ "$(mutating_calls)" -eq 0 ]; }; then
		why="$variant: $why"
		ok=0
		break
	fi
done
result "a reply that lacks the compartment name or the display name fails naming it, not as a mismatch" $ok

# 35. A file that appears while this run holds the lock is never replaced, and the stop
# never advises removing it. The admin password file appears during the password's
# generation (an openssl stub plants it): the manual step is the guarded lone-file step.
# The binding appears right after the create (an oci wrapper plants it): the stop says
# what the run did and keeps both files.
fresh
rstub=$c/rstub
mkdir "$rstub"
cat >"$rstub/openssl" <<STUB
#!/bin/sh
if [ "\$1" = rand ] && [ "\$2" = -base64 ] && [ ! -e "$c/planted" ]; then
	: >"$c/planted"
	(umask 077 && printf "export $ADMIN='plantedbyanotherprocess'\n" >"$keys/$ADMIN")
fi
exec "$real_openssl" "\$@"
STUB
chmod +x "$rstub/openssl"
PATH="$rstub:$PATH" prov --oci-only
ok=0
if check [ "$rc" -ne 0 ] && check [ -e "$c/planted" ] && check grep -q "$ADMIN appeared during the run" <<<"$out" &&
	check grep -q "manual step: keep .*$ADMIN" <<<"$out" && check step_guarded &&
	check grep -q "plantedbyanotherprocess" "$keys/$ADMIN" && check [ "$(calls 'db autonomous-database create')" -eq 0 ]; then
	ok=1
fi
fresh
bstub=$c/bstub
mkdir "$bstub"
cat >"$bstub/oci" <<STUB
#!/bin/sh
bash "$here/fake-oci" "\$@"
rc=\$?
case "\$*" in
*"db autonomous-database create"*)
	if [ \$rc = 0 ]; then
		(umask 077 && echo '{"oci_region": "fakeregion", "tenancy_ocid": "fake_tenancy_0", "compartment_ocid": "fake_compartment_77", "adb_ocid": "fake_adb_77"}' >"$keys/$BINDING")
	fi
	;;
esac
exit \$rc
STUB
chmod +x "$bstub/oci"
PATH="$bstub:$PATH" prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check stopped_after 'created the database fake-adb-display' &&
	check grep -q "$BINDING appeared during the run" <<<"$out" && check grep -q "manual step: keep .*$BINDING and .*$ADMIN" <<<"$out" &&
	check [ "$(jq -r .adb_ocid "$keys/$BINDING")" = fake_adb_77 ] && check [ -f "$keys/$ADMIN" ]; }; then
	why="binding: $why"
	ok=0
fi
# GNU mv 9.2 and later exits 1 when -n skips an existing target. The mv stub plants the
# target and refuses (MV_MODE=plant): the stop and its manual step are still printed.
# A move that fails with no target (MV_MODE=fail) fails naming the move.
fresh
mstub=$c/mstub
mkdir "$mstub"
cat >"$mstub/mv" <<STUB
#!/bin/sh
if [ "\$1" = -n ] && [ "\${3##*/}" = "$ADMIN" ] && [ ! -e "\$3" ]; then
	case "\${MV_MODE:-}" in
	plant) (umask 077 && printf "export $ADMIN='plantedbygnumv'\n" >"\$3"); exit 1 ;;
	fail) exit 1 ;;
	esac
fi
exec "$real_mv" "\$@"
STUB
chmod +x "$mstub/mv"
MV_MODE=plant PATH="$mstub:$PATH" prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q "$ADMIN appeared during the run" <<<"$out" &&
	check grep -q "manual step: keep .*$ADMIN" <<<"$out" && check step_guarded &&
	check grep -q "plantedbygnumv" "$keys/$ADMIN" && check [ "$(calls 'db autonomous-database create')" -eq 0 ]; }; then
	why="GNU mv -n: $why"
	ok=0
fi
fresh
MV_MODE=fail PATH="$mstub:$PATH" prov --oci-only
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q "could not move" <<<"$out" && check [ ! -e "$keys/$ADMIN" ] &&
	check [ "$(calls 'db autonomous-database create')" -eq 0 ]; }; then
	why="failed move: $why"
	ok=0
fi
result "a password file or binding that appears during the run is kept, and the stop never advises removing it" $ok

# The derived copy is written under .local/test-db.json.lock, shared with
# scripts/dev-db.sh: a held lock stops the run before the copy is read, the
# lock is not taken over, and the copy (with dev-db.sh's postgres key) is left
# as it was. Once the lock is gone the next run keeps the postgres key.
fresh
printf '{"postgres": {"host": "127.0.0.1", "port": 55433}}\n' >"$local/test-db.json"
mkdir "$local/test-db.json.lock"
copy_before=$(filesum "$local/test-db.json")
prov --oci-only
ok=0
if check [ "$rc" -ne 0 ] && check grep -q "test-db.json.lock" <<<"$out" && check [ -d "$local/test-db.json.lock" ] &&
	check [ "$(filesum "$local/test-db.json")" = "$copy_before" ]; then
	ok=1
fi
rmdir "$local/test-db.json.lock"
clear_log
prov --oci-only
if ((ok)) && ! { check [ "$rc" -eq 0 ] && check [ "$(jq -r .postgres.port "$local/test-db.json")" = 55433 ] &&
	check [ "$(copyval connect)" = fakedb1_tp ] && check [ ! -e "$local/test-db.json.lock" ]; }; then ok=0; fi
result "a held test-db.json lock stops the copy's write; after it is gone the postgres key survives" $ok

# The account phase (Task 6). From here on every run builds the helper through
# ADBSETUP_PKG (the real go build, the real with-keys.sh, a compiled program);
# the account's key file is expected in the keys directory.
acct_phase=1
export ADBSETUP_PKG=$HELPER_PKG
helper_runs() { if [[ -e $c/helper.log ]]; then grep -c -x end "$c/helper.log" || true; else echo 0; fi; }
# helper_args: the arguments of the helper's last run, one line.
helper_args() { awk '/^exe /{a=""} /^arg /{a=a (a==""?"":" ") substr($0,5)} END{print a}' "$c/helper.log" 2>/dev/null || true; }
acct_form() { grep -qE "^export $ACCT='[A-Za-z0-9]{24}'\$" "$keys/$ACCT" && [ "$(wc -l <"$keys/$ACCT" | tr -d ' ')" = 1 ]; }
mode600() { [[ $(ls -l "$1") == -rw-------* ]]; }
no_phase() { [ "$(helper_runs)" -eq 0 ] && [ ! -e "$keys/$ACCT" ]; }

# 36. After a first run the phase ran once, after the OCI phase, with both password
# variables, no password and no --set-password among its arguments; the account key
# file exists with mode 600 in the generator's form; the binary was built in staging.
fresh
prov
ok=0
pstage=$(cd -P "$keys/.agentmesh-provision" 2>/dev/null && pwd -P || echo none)
if check [ "$rc" -eq 0 ] && check [ "$(helper_runs)" -eq 1 ] &&
	check [ "$(helper_args)" = "--keys-dir $keys --local-dir $local" ] &&
	check grep -qx "env $ADMIN" "$c/helper.log" && check grep -qx "env $ACCT" "$c/helper.log" &&
	check [ "$(grep -c -e set-password -e "$(keyval "$ADMIN")" -e "$(keyval "$ACCT")" "$c/helper.log" || true)" -eq 0 ] &&
	check grep -q -e "^exe $pstage/" -e "^exe $keys/.agentmesh-provision/" "$c/helper.log" && check mode600 "$keys/$ACCT" && check acct_form &&
	check [ "$(calls 'generate-wallet')" -eq 1 ] && check hygiene; then
	ok=1
fi
result "the account phase runs once after a first run, built in staging, and writes its key file" $ok

# 37. A second run runs it once more with the same arguments; the key file is kept.
acct_before=$(filesum "$keys/$ACCT")
prov
ok=0
if check [ "$rc" -eq 0 ] && check [ "$(helper_runs)" -eq 2 ] && check [ "$(helper_args)" = "--keys-dir $keys --local-dir $local" ] &&
	check [ "$(filesum "$keys/$ACCT")" = "$acct_before" ] && check hygiene; then
	ok=1
fi
# Status 5 on a first run: a stop that names the key file it wrote.
fresh
ADBSETUP_HELPER_EXIT=5 prov
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check stopped_after "wrote the account key file $keys/$ACCT" &&
	check grep -q 'manual step: in the OCI console, .*as ADMIN, .*drop the user am_test_admin' <<<"$out"; }; then
	why="status 5, first run: $why"
	ok=0
fi
acct_before=$(filesum "$keys/$ACCT")
ADBSETUP_HELPER_EXIT=5 prov
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check stopped && check grep -q 'manual step: in the OCI console, .*as ADMIN, .*drop the user am_test_admin' <<<"$out" &&
	check [ "$(filesum "$keys/$ACCT")" = "$acct_before" ]; }; then
	why="status 5, later run: $why"
	ok=0
fi
# The key file appears while the run generates it: kept, and the phase did not run.
fresh
prov --oci-only
astub=$c/astub
mkdir "$astub"
cat >"$astub/openssl" <<STUB
#!/bin/sh
if [ "\$1" = rand ] && [ "\$2" = -base64 ] && [ ! -e "$c/planted" ]; then
	: >"$c/planted"
	(umask 077 && printf "export $ACCT='plantedbyanotherprocess'\n" >"$keys/$ACCT")
fi
exec "$real_openssl" "\$@"
STUB
chmod +x "$astub/openssl"
PATH="$astub:$PATH" prov
planted=$(filesum "$keys/$ACCT")
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check [ -e "$c/planted" ] && check grep -q "$ACCT appeared during the run" <<<"$out" &&
	check grep -q "manual step: keep .*$ACCT and run the script again" <<<"$out" &&
	check grep -q plantedbyanotherprocess "$keys/$ACCT" && check [ "$(helper_runs)" -eq 0 ]; }; then
	why="planted key file: $why"
	ok=0
fi
prov
if ((ok)) && ! { check [ "$rc" -eq 0 ] && check [ "$(helper_runs)" -eq 1 ] && check [ "$(filesum "$keys/$ACCT")" = "$planted" ]; }; then
	why="after the planted key file: $why"
	ok=0
fi
result "a second run runs the phase again and keeps the key file; status 5 stops; a planted key file is kept" $ok

# 38. A run that failed at generate-wallet, then the run that completes it.
fresh
FAKE_OCI_FAIL_AT="db autonomous-database generate-wallet" prov
first_rc=$rc first_runs=$(helper_runs)
prov
ok=0
if check [ "$first_rc" -ne 0 ] && check [ "$first_runs" -eq 0 ] && check [ "$rc" -eq 0 ] && check [ "$(helper_runs)" -eq 1 ]; then ok=1; fi
result "after a failed generate-wallet the phase runs once, in the completing run" $ok

# 39. The phase does not run, and its key file is not written, after a stop or a
# failure of the OCI phase (Task 3's states, re-created without --oci-only), with
# --oci-only, or when the build fails.
# Case 35's state: an openssl stub plants the admin password file during its generation.
pstub=$top/pstub
mkdir "$pstub"
cat >"$pstub/openssl" <<STUB
#!/bin/sh
if [ "\$1" = rand ] && [ "\$2" = -base64 ] && [ ! -e "\$PLANT_DIR/planted" ]; then
	: >"\$PLANT_DIR/planted"
	(umask 077 && printf "export $ADMIN='plantedbyanotherprocess'\n" >"\$PLANT_DIR/keys/$ADMIN")
fi
exec "$real_openssl" "\$@"
STUB
chmod +x "$pstub/openssl"
# shellcheck disable=SC2034 # read by the eval'd variants
comp50='[{id: "fake_compartment_50", name: "fake-compartment-x", "compartment-id": "fake_tenancy_0", "lifecycle-state": "ACTIVE"}]'
ok=1
for variant in \
	'jq -n "$comp50" >"$state/compartments.json"; jq -n "[$match]" >"$state/adbs.json"; prov' \
	'jq -n "$comp50" >"$state/compartments.json"; FAKE_OCI_ADB_LIST_RAW="not json" prov' \
	'FAKE_OCI_WALLET_FIFO=1 prov' \
	'FAKE_OCI_FAIL_AFTER="db autonomous-database create" prov --oci-only; jq ".oci_region = \"otherregion\" | .compartment_name = \"fake-compartment-y\" | .adb_display_name = \"fake-adb-b\" | .adb_db_name = \"FAKEDB2\"" <<<"$config" >"$local/test-adb.json"; prov' \
	'STUB_FIND=sum PATH="$wstub:$PATH" prov' \
	'prov --oci-only; adbs "map(del(.\"display-name\"))"; prov' \
	'PLANT_DIR=$c PATH="$pstub:$PATH" prov' \
	'FAKE_OCI_FAIL_AT="db autonomous-database create" prov' \
	'FAKE_OCI_FAIL_AFTER="db autonomous-database create" prov; prov' \
	'prov --oci-only; adbs "[]"; prov' \
	'prov --oci-only; adbs "map(.\"lifecycle-state\" = \"TERMINATED\")"; prov' \
	'prov --oci-only; rm -f "${keys:?}/${ADMIN:?}"; prov' \
	'prov --oci-only; adbs "map(.\"compartment-id\" = \"fake_compartment_99\")"; prov' \
	'prov --oci-only; adbs "map(.\"db-name\" = \"OTHERDB\")"; prov' \
	'FAKE_OCI_FAIL_AT="db autonomous-database get" prov' \
	'FAKE_OCI_FAIL_AT="db autonomous-database create" prov; prov' \
	'printf "[1]\n" >"$local/test-db.json"; prov' \
	'prov --oci-only'; do
	fresh
	eval "$variant"
	if ! { { [[ $variant == 'prov --oci-only' ]] || check [ "$rc" -ne 0 ]; } && check no_phase; }; then
		why="$variant: $why"
		ok=0
		break
	fi
done
if ((ok)); then
	fresh
	# A package that fails to compile, made for this run only (go's ./... skips "_" directories).
	broken=$(mktemp -d "$here/_adbsetup-broken.XXXXXX")
	cleanup_extra+=("$broken")
	printf 'package main\n\nfunc main() { notDefined() }\n' >"$broken/main.go"
	ADBSETUP_PKG=./scripts/tests/${broken##*/} prov
	rm -rf "${broken:?}"
	if ! { check [ "$rc" -ne 0 ] && check grep -q 'go build' <<<"$out" && check grep -q 'notDefined' <<<"$out" && check no_phase && check [ ! -e "$c/helper.log" ]; }; then
		why="build failure: $why"
		ok=0
	fi
fi
result "the phase does not run after an OCI-phase stop or failure, with --oci-only, or when its build fails" $ok

# 40. The statuses, through the real wrapper and the compiled helper.
fresh
prov --oci-only
sums_before=$(filesum "$keys/$ADMIN" "$keys/$WALLETPW" "$keys/$BINDING")
ok=1
declare -A outs=()
for st in 3 4 5 6 7 9; do
	ADBSETUP_HELPER_EXIT=$st prov
	outs[$st]=$out
	step=$(sed -n 's/^provision-test-adb: manual step: //p' <<<"$out")
	common=0
	check [ "$rc" -ne 0 ] && check leak_check && check [ "$(grep -c -i -e 'to start over' -e terminat <<<"$out" || true)" -eq 0 ] && common=1
	r=0
	case $st in
	3) check grep -q 'wallet connection' <<<"$out" && check [ -z "$step" ] || r=1 ;;
	4) check grep -q 'adbsetup failed' <<<"$out" && check [ -z "$step" ] && check grep -q 'adbsetup-helper: exiting with status 4' <<<"$out" || r=1 ;;
	5) { check grep -q 'drop the user am_test_admin' <<<"$step" && check console_opening; } || r=1 ;;
	6) { check grep -q "^in the OCI console, open the database whose OCID equals adb_ocid in $keys/$BINDING" <<<"$step" &&
		check grep -q 'if they differ, change nothing' <<<"$step" &&
		check grep -qF "set ADMIN's password there to the value already in $keys/$ADMIN" <<<"$step" &&
		check grep -q 'No tool rewrites the key file' <<<"$step" && check grep -q 'read the value from the file yourself' <<<"$step" &&
		check grep -q "never paste it into a chat or an agent's prompt" <<<"$step" &&
		check grep -q 'as it refuses a recent password, take this step instead: set a new ADMIN password' <<<"$step" && check console_opening; } || r=1 ;;
	7) { check grep -q "^in the OCI console, open the database whose OCID equals adb_ocid in $keys/$BINDING" <<<"$step" &&
		check grep -q 'if they differ, change nothing' <<<"$step" &&
		check grep -qF 'set a new ADMIN password in the console (this also unlocks ADMIN)' <<<"$step" &&
		check grep -q '24 letters and digits' <<<"$step" && check grep -q "never in or by an agent's session" <<<"$step" &&
		check grep -qF "write it into $keys/$ADMIN yourself, in an editor in your own terminal, not with a shell command and not from an agent's session" <<<"$step" &&
		check grep -qF "export $ADMIN='<password>', and its mode 600" <<<"$step" && check grep -q 'backup or swap file' <<<"$step" &&
		check grep -q 'no tool writes this file' <<<"$step" && check grep -q "never paste the password into a chat or an agent's prompt" <<<"$step" &&
		check [ "$(grep -c 'value already in' <<<"$step" || true)" -eq 0 ] && check console_opening && check hand_write; } || r=1 ;;
	9) check grep -q 'failed with status 9' <<<"$out" && check [ -z "$step" ] || r=1 ;;
	esac
	if ((r != 0 || !common)); then
		why="status $st: $why"
		ok=0
		break
	fi
done
if ((ok)); then
	acct_sum=$(filesum "$keys/$ACCT")
	distinct=$(for st in 3 4 5 6 7 9; do printf '%s' "${outs[$st]}" | shasum -a 256; done | sort -u | wc -l | tr -d ' ')
	if ! { check [ "$distinct" -eq 6 ] && check [ "$(filesum "$keys/$ADMIN" "$keys/$WALLETPW" "$keys/$BINDING")" = "$sums_before" ] &&
		check [ "$(filesum "$keys/$ACCT")" = "$acct_sum" ] && check hygiene; }; then
		ok=0
	fi
fi
# The wrapper's own failure: a key file that sets another variable.
fresh
prov --oci-only
(umask 077 && printf "export OTHER_VARIABLE='x'\n" >"$keys/$ACCT")
acct_sum=$(filesum "$keys/$ACCT")
prov
if ((ok)) && ! { check [ "$rc" -ne 0 ] && check grep -q 'failed with status 1' <<<"$out" && check grep -qF "key file $keys/$ACCT" <<<"$out" &&
	check [ "$(grep -c 'manual step' <<<"$out" || true)" -eq 0 ] && check [ ! -e "$c/helper.log" ] &&
	check [ "$(filesum "$keys/$ACCT")" = "$acct_sum" ]; }; then
	why="wrapper failure: $why"
	ok=0
fi
# The planted file is not a key file: the closing secrets check would refuse it.
rm -f "${keys:?}/${ACCT:?}"
result "each status of the phase has its own outcome, and the wrapper's failure is a failure" $ok

# 41. The override's condition, with HOME at a synthetic directory.
real_home=$HOME
standin=$(env -u TMPDIR mktemp -d)
cleanup_extra+=("$standin")
sib=${top}-sibling
mkdir -p "$sib"
cleanup_extra+=("$sib")
synth=$top/home-a
mkdir -p "$synth"
mkdir -m 700 "$synth/.keys"
(umask 077 && printf "export SYNTHETIC_KEY='synthetic'\n" >"$synth/.keys/SYNTHETIC_KEY")
export HOME=$synth
ok=1
# refused LABEL: the last run was refused naming ADBSETUP_PKG, before anything.
refused() {
	if ! { check [ "$rc" -ne 0 ] && check grep -q 'ADBSETUP_PKG' <<<"$out" && check [ "$(cloud_calls)" -eq 0 ] &&
		check [ ! -e "$c/helper.log" ] && check [ ! -e "$local/test-db.json" ] && check [ ! -e "$keys/$ADMIN" ]; }; then
		why="$1: $why"
		return 1
	fi
}
fresh
rc=0
out=$(unset AGENTMESH_KEYS_SELFTEST; bash "$script" 2>&1) || rc=$?
refused 'no AGENTMESH_KEYS_SELFTEST' || ok=0
if ((ok)); then fresh; rc=0; out=$(unset AGENTMESH_KEYS_DIR; bash "$script" 2>&1) || rc=$?; refused 'no AGENTMESH_KEYS_DIR' || ok=0; fi
if ((ok)); then fresh; rc=0; out=$(AGENTMESH_KEYS_DIR='' bash "$script" 2>&1) || rc=$?; refused 'empty AGENTMESH_KEYS_DIR' || ok=0; fi
if ((ok)); then fresh; rm -f "${keys:?}/${MARKER:?}"; prov; refused 'no marker' || ok=0; fi
if ((ok)); then
	fresh; rm -f "${keys:?}/${MARKER:?}"; : >"$c/real-marker"; ln -s "$c/real-marker" "$keys/$MARKER"; prov; refused 'symlinked marker' || ok=0
fi
if ((ok)); then fresh; rm -f "${keys:?}/${MARKER:?}"; mkdir "$keys/$MARKER"; prov; refused 'marker directory' || ok=0; fi
# The synthetic $HOME/.keys: its marker is planted here directly (the helper refuses it).
: >"$synth/.keys/$MARKER"
home_before=$(find "$synth/.keys" -mindepth 1 | sort | tr '\n' ' ')$(filesum "$synth/.keys/$MARKER")
ln -s "$synth/.keys" "$top/home-link"
for kd in "$synth/.keys" "$top/home-link" "$synth/.keys/../.keys"; do
	((ok)) || break
	fresh
	rc=0
	out=$(AGENTMESH_KEYS_DIR=$kd bash "$script" 2>&1) || rc=$?
	refused "\$HOME/.keys as $kd" || ok=0
done
# The split home: HOME at one directory, AGENTMESH_KEYS_DIR naming .keys in a second.
if ((ok)); then
	fresh
	mkdir -p "$top/home-b"
	mkdir -m 700 "$top/home-b/.keys"
	keys=$top/home-b/.keys
	export AGENTMESH_KEYS_DIR=$keys
	prov
	refused 'split home without a marker' || ok=0
	if ((ok)); then
		selftest_mark_keys "$top" "$keys"
		prov
		if ! { check [ "$rc" -eq 0 ] && check [ "$(helper_runs)" -eq 1 ]; }; then why="split home with the marker: $why"; ok=0; fi
	fi
fi
# The marker's own rule.
if ((ok)); then
	export AGENTMESH_KEYS_DIR=$standin
	fresh
	if ! { check [ ! -e "$standin/$MARKER" ] && check [ -f "$keys/$MARKER" ] &&
		check [ "$AGENTMESH_KEYS_DIR" = "$keys" ]; }; then why="inherited AGENTMESH_KEYS_DIR: $why"; ok=0; fi
	ln -s "$standin" "$top/standin-link"
	mkdir -p "$top/inner"
	for d in "$standin" "$top/standin-link" "$top/inner/../.." "$sib"; do
		((ok)) || break
		if selftest_mark_keys "$top" "$d" 2>/dev/null; then why="the marker helper accepted $d"; ok=0; fi
	done
	if ((ok)) && ! { check [ ! -e "$standin/$MARKER" ] && check [ ! -e "$sib/$MARKER" ] && check [ ! -e "$top/../$MARKER" ]; }; then
		why="a refused directory holds a marker: $why"
		ok=0
	fi
	if ((ok)); then
		if selftest_mark_keys "$top" "$synth/.keys" 2>/dev/null; then why="the marker helper accepted \$HOME/.keys"; ok=0; fi
		home_after=$(find "$synth/.keys" -mindepth 1 | sort | tr '\n' ' ')$(filesum "$synth/.keys/$MARKER")
		[[ $home_after == "$home_before" ]] || { why="\$HOME/.keys changed"; ok=0; }
	fi
fi
export HOME=$real_home
rm -rf "${standin:?}" "${sib:?}"
result "ADBSETUP_PKG is honored only for a marked self-test keys directory that is not \$HOME/.keys" $ok

echo "$run run, $passed passed, $failed failed, $skipped skipped"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
