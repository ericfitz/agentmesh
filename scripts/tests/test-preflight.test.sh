#!/usr/bin/env bash
# shellcheck disable=SC2016 # variant bodies are eval'd text, on purpose
# Self-test of scripts/test-preflight.sh against the fake oci (scripts/tests/fake-oci)
# and a DEV_DB_CMD stub: it starts no container and contacts nothing. Every keys
# directory is synthetic, made under this test's own temporary root and marked
# through selftest_mark_keys; case 12's $HOME/.keys markers are planted directly.
# Prints one line per case and a count.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/tests/selftest-keys.sh
. "$here/selftest-keys.sh"
script="$(cd "$here/.." && pwd)/test-preflight.sh"
# shellcheck source=scripts/tests/stat-shim.sh
. "$here/stat-shim.sh"

top=$(mktemp -d)
trap 'rm -rf "$top"' EXIT
fakebin=$top/bin
mkdir "$fakebin"
printf '#!/bin/sh\nexec bash "%s" "$@"\n' "$here/fake-oci" >"$fakebin/oci"
chmod +x "$fakebin/oci"
export PATH="$fakebin:$PATH"
export AGENTMESH_KEYS_SELFTEST=1 AGENTMESH_PREFLIGHT_POLL_SECONDS=0 AGENTMESH_TEST_ENGINES=postgres,oracle
# The inherited values are never read: this test sets each itself.
unset AGENTMESH_KEYS_DIR AGENTMESH_LOCAL_DIR DEV_DB_CMD FAKE_OCI_FAIL_AT FAKE_OCI_FAIL_AFTER
real_home=$HOME

MARKER=.agentmesh-selftest-keys
config='{"oci_profile":"fakeprofile","oci_region":"fakeregion","compartment_name":"fake-compartment-x","adb_display_name":"fake-adb-display","adb_db_name":"FAKEDB1"}'
adb='{"id": "fake_adb_51", "compartment-id": "fake_compartment_50", "display-name": "fake-adb-display", "db-name": "FAKEDB1", "lifecycle-state": "AVAILABLE", "is-free-tier": true, "db-workload": "OLTP", "db-version": "23ai", "is-mtls-connection-required": true}'

run=0 passed=0 failed=0
failed_names=()
why=""
result() {
	run=$((run + 1))
	if (($2)); then
		passed=$((passed + 1))
		echo "ok   $run. $1"
	else
		failed=$((failed + 1))
		failed_names+=("$run. $1")
		echo "FAIL $run. $1: $why"
	fi
}
check() {
	if "$@"; then return 0; fi
	why="check failed: $*"
	return 1
}

# fresh: a case directory with a bound, AVAILABLE database and a marked keys directory.
fresh() {
	c=$(mktemp -d "$top/case.XXXXXX")
	keys=$c/keys local=$c/local state=$c/state
	mkdir -m 700 "$keys" "$keys/agentmesh-adb-wallet"
	mkdir "$local" "$state"
	selftest_mark_keys "$top" "$keys"
	printf '%s\n' "$config" >"$local/test-adb.json"
	(umask 077 && printf '{"oci_region": "fakeregion", "tenancy_ocid": "fake_tenancy_0", "compartment_ocid": "fake_compartment_50", "adb_ocid": "fake_adb_51"}\n' >"$keys/agentmesh-adb-binding.json")
	(umask 077 && printf "export AGENTMESH_TEST_ADB_PW='synthetic'\n" >"$keys/AGENTMESH_TEST_ADB_PW")
	echo fake_tenancy_0 >"$state/tenancy"
	printf '[%s]\n' "$adb" >"$state/adbs.json"
	: >"$state/argv.log"
	cat >"$c/devdb" <<STUB
#!/bin/sh
echo "\$*" >>"$c/devdb.log"
exit \${DEVDB_EXIT:-0}
STUB
	chmod +x "$c/devdb"
	export AGENTMESH_KEYS_DIR=$keys AGENTMESH_LOCAL_DIR=$local FAKE_OCI_STATE=$state DEV_DB_CMD=$c/devdb
}
out="" rc=0
pre() {
	set +e
	out=$(bash "$script" "$@" 2>&1)
	rc=$?
	set -e
}
adbs() { jq "$1" "$state/adbs.json" >"$state/x" && mv "$state/x" "$state/adbs.json"; }
# oci_calls: the calls other than the tools check's "oci --version".
oci_calls() { grep -c -v -x -- '--version' "$state/argv.log" || true; }
calls() { grep -c -F -- "$1" "$state/argv.log" || true; }
devdb_ups() { if [[ -e $c/devdb.log ]]; then grep -c -x up "$c/devdb.log" || true; else echo 0; fi; }
# ok0: exit 0 and the local database step ran once, with "up".
ok0() { check [ "$rc" -eq 0 ] && check [ "$(devdb_ups)" -eq 1 ]; }
no_devdb() { [ ! -e "$c/devdb.log" ]; }

# 1. No binding.
fresh
rm -f "${keys:?}/agentmesh-adb-binding.json"
pre
ok=0
if check [ "$rc" -eq 1 ] && check grep -q "agentmesh-adb-binding.json" <<<"$out" && check [ "$(oci_calls)" -eq 0 ] && check no_devdb; then ok=1; fi
result "no binding fails naming the file, with no oci call" $ok

# 2. A binding that does not hold, each on a STOPPED database; a reply without the mTLS field.
ok=1
for variant in \
	'compartment:adbs "map(.\"compartment-id\" = \"fake_compartment_99\")"' \
	'oci_region:jq ".oci_region = \"otherregion\"" "$local/test-adb.json" >"$c/x" && mv "$c/x" "$local/test-adb.json"' \
	'display name:adbs "map(.\"display-name\" = \"fake-adb-other\")"' \
	'database name:adbs "map(.\"db-name\" = \"OTHERDB\")"' \
	'Always Free:adbs "map(.\"is-free-tier\" = false)"' \
	'OLTP:adbs "map(.\"db-workload\" = \"DW\")"' \
	'version 23:adbs "map(.\"db-version\" = \"19c\")"' \
	'mTLS:adbs "map(.\"is-mtls-connection-required\" = false)"' \
	'is-mtls-connection-required:adbs "map(del(.\"is-mtls-connection-required\"))"'; do
	item=${variant%%:*}
	fresh
	adbs 'map(."lifecycle-state" = "STOPPED")'
	eval "${variant#*:}"
	pre
	if ! { check [ "$rc" -eq 1 ] && check grep -qF -- "$item" <<<"$out" && check [ "$(calls 'autonomous-database start')" -eq 0 ] && check no_devdb; }; then
		why="$item: $why"
		ok=0
		break
	fi
done
result "a binding that does not hold fails naming the item or the missing field, with no start" $ok

# 3. AVAILABLE.
fresh
pre
ok=0
if ok0 && check [ "$(calls 'autonomous-database start')" -eq 0 ] && check [ "$(calls 'autonomous-database get')" -eq 1 ]; then ok=1; fi
result "AVAILABLE passes with no start" $ok

# 4. STOPPED: one start, a wait for AVAILABLE.
fresh
adbs 'map(."lifecycle-state" = "STOPPED")'
pre
ok=0
if ok0 && check [ "$(calls 'autonomous-database start')" -eq 1 ] && check [ "$(jq -r '.[0]."lifecycle-state"' "$state/adbs.json")" = AVAILABLE ]; then ok=1; fi
result "STOPPED is started once and waited for" $ok

# 5. STARTING: a wait, no start.
fresh
adbs 'map(."lifecycle-state" = "STARTING")'
pre
ok=0
if ok0 && check [ "$(calls 'autonomous-database start')" -eq 0 ] && check [ "$(calls 'autonomous-database get')" -ge 2 ]; then ok=1; fi
result "STARTING is waited for with no start" $ok

# 6. No such ADB.
fresh
adbs '[]'
pre
ok=0
if check [ "$rc" -eq 1 ] && check grep -qF 'bash scripts/provision-test-adb.sh' <<<"$out" && check [ "$(calls 'autonomous-database start')" -eq 0 ] && check no_devdb; then ok=1; fi
result "a bound database that is gone fails pointing at the provisioning script" $ok

# 7. TERMINATED.
fresh
adbs 'map(."lifecycle-state" = "TERMINATED")'
pre
ok=0
if check [ "$rc" -eq 1 ] && check grep -qF 'bash scripts/provision-test-adb.sh' <<<"$out" && check [ "$(calls 'autonomous-database start')" -eq 0 ] && check no_devdb; then ok=1; fi
result "a terminated bound database fails pointing at the provisioning script" $ok

# 8. A missing wallet directory.
fresh
rmdir "${keys:?}/agentmesh-adb-wallet"
pre
ok=0
if check [ "$rc" -eq 1 ] && check grep -q 'agentmesh-adb-wallet' <<<"$out" && check [ "$(oci_calls)" -eq 0 ] && check no_devdb; then ok=1; fi
result "a missing wallet directory fails naming it, with no oci call" $ok

# 9. A key file of mode 644.
fresh
chmod 644 "$keys/AGENTMESH_TEST_ADB_PW"
pre
ok=0
if check [ "$rc" -eq 1 ] && check grep -q 'AGENTMESH_TEST_ADB_PW has mode 644' <<<"$out" && check [ "$(oci_calls)" -eq 0 ] && check no_devdb; then ok=1; fi
result "a key file of mode 644 fails naming it, with no oci call" $ok

# 9b. The mode and owner probe under a GNU-like and a BSD-like stat (GNU
# `stat -f` prints a filesystem report and exits 0), and under junk.
for flavor in gnu bsd; do
	mk_stat_shim "$top/stat-$flavor" "$flavor"
	fresh
	PATH="$top/stat-$flavor:$PATH" pre
	ok=0
	if ok0 && check [ "$(calls 'autonomous-database get')" -eq 1 ]; then ok=1; fi
	result "AVAILABLE passes under a $flavor-like stat" $ok
	fresh
	chmod 644 "$keys/AGENTMESH_TEST_ADB_PW"
	PATH="$top/stat-$flavor:$PATH" pre
	ok=0
	if check [ "$rc" -eq 1 ] && check grep -q 'AGENTMESH_TEST_ADB_PW has mode 644' <<<"$out" && check [ "$(oci_calls)" -eq 0 ]; then ok=1; fi
	result "a key file of mode 644 is refused under a $flavor-like stat" $ok
done
mk_stat_shim "$top/stat-junk" junk
fresh
PATH="$top/stat-junk:$PATH" pre
ok=0
if check [ "$rc" -eq 1 ] && check grep -q "$keys" <<<"$out" && check [ "$(oci_calls)" -eq 0 ] && check no_devdb; then ok=1; fi
result "an unreadable mode is refused naming the path, with no oci call" $ok

# 10. postgres only: no Oracle check at all (no binding even), no oci call.
fresh
rm -f "${keys:?}/agentmesh-adb-binding.json"
AGENTMESH_TEST_ENGINES=postgres pre
ok=0
if ok0 && check [ "$(oci_calls)" -eq 0 ]; then ok=1; fi
result "postgres only makes no Oracle check and no oci call" $ok

# 11. The local database step fails.
fresh
DEVDB_EXIT=1 pre
ok=0
if check [ "$rc" -eq 1 ] && check grep -q 'the local database step' <<<"$out"; then ok=1; fi
result "a failed local database step fails naming it" $ok

# 12. A start refused because another preflight started the database first:
# the state is read again and waited for. A start refused on a database still
# STOPPED fails naming the state.
fresh
adbs 'map(."lifecycle-state" = "STOPPED")'
FAKE_OCI_FAIL_AFTER="db autonomous-database start" pre
ok=0
if ok0 && check [ "$(calls 'autonomous-database start')" -eq 1 ] && check grep -q 'another preflight started it' <<<"$out"; then ok=1; fi
fresh
adbs 'map(."lifecycle-state" = "STOPPED")'
FAKE_OCI_FAIL_AT="db autonomous-database start" pre
if ((ok)) && ! { check [ "$rc" -eq 1 ] && check grep -q 'state STOPPED' <<<"$out" && check no_devdb; }; then why="still stopped: $why"; ok=0; fi
result "a start refused after another preflight began it waits; one refused on a stopped database fails" $ok

# 13. Unknown input is refused before any oci call: an argument, an engine, an
# empty engine list or entry, and the poll override outside the self-test.
ok=1
for v in 'pre --fast' 'AGENTMESH_TEST_ENGINES=mysql pre' 'AGENTMESH_TEST_ENGINES= pre' 'AGENTMESH_TEST_ENGINES=postgres, pre' \
	'rc=0; out=$(env -u AGENTMESH_KEYS_SELFTEST -u AGENTMESH_KEYS_DIR -u AGENTMESH_LOCAL_DIR -u DEV_DB_CMD bash "$script" 2>&1) || rc=$?'; do
	fresh
	eval "$v"
	want=--fast
	case $v in *mysql*) want=mysql ;; *ENGINES=*) want=AGENTMESH_TEST_ENGINES ;; *env\ -u*) want=AGENTMESH_PREFLIGHT_POLL_SECONDS ;; esac
	if ! { check [ "$rc" -eq 1 ] && check grep -q -- "$want" <<<"$out" && check [ "$(oci_calls)" -eq 0 ] && check no_devdb; }; then
		why="$v: $why"
		ok=0
		break
	fi
done
result "an unknown argument, engine or override is refused before any oci call" $ok

# 14. DEV_DB_CMD's condition, with HOME at a synthetic directory.
synth=$top/home-a
mkdir -p "$synth"
mkdir -m 700 "$synth/.keys"
(umask 077 && printf "export SYNTHETIC_KEY='synthetic'\n" >"$synth/.keys/SYNTHETIC_KEY")
export HOME=$synth
ok=1
refused() {
	if ! { check [ "$rc" -eq 1 ] && check grep -q 'DEV_DB_CMD' <<<"$out" && check [ "$(oci_calls)" -eq 0 ] && check no_devdb; }; then
		why="$1: $why"
		return 1
	fi
}
fresh
rc=0
out=$(unset AGENTMESH_KEYS_SELFTEST AGENTMESH_KEYS_DIR AGENTMESH_LOCAL_DIR; bash "$script" 2>&1) || rc=$?
refused 'no AGENTMESH_KEYS_SELFTEST' || ok=0
if ((ok)); then fresh; rc=0; out=$(unset AGENTMESH_KEYS_DIR; bash "$script" 2>&1) || rc=$?; refused 'no AGENTMESH_KEYS_DIR' || ok=0; fi
if ((ok)); then fresh; rc=0; out=$(AGENTMESH_KEYS_DIR='' bash "$script" 2>&1) || rc=$?; refused 'empty AGENTMESH_KEYS_DIR' || ok=0; fi
if ((ok)); then fresh; rm -f "${keys:?}/${MARKER:?}"; pre; refused 'no marker' || ok=0; fi
if ((ok)); then
	fresh; rm -f "${keys:?}/${MARKER:?}"; : >"$c/real-marker"; ln -s "$c/real-marker" "$keys/$MARKER"; pre; refused 'symlinked marker' || ok=0
fi
: >"$synth/.keys/$MARKER"
ln -s "$synth/.keys" "$top/home-link"
for kd in "$synth/.keys" "$top/home-link" "$synth/.keys/../.keys"; do
	((ok)) || break
	fresh
	rc=0
	out=$(AGENTMESH_KEYS_DIR=$kd bash "$script" 2>&1) || rc=$?
	refused "\$HOME/.keys as $kd" || ok=0
done
if ((ok)); then
	fresh
	mkdir -p "$top/home-b"
	mkdir -m 700 "$top/home-b/.keys"
	rc=0
	out=$(AGENTMESH_KEYS_DIR=$top/home-b/.keys bash "$script" 2>&1) || rc=$?
	refused 'split home without a marker' || ok=0
fi
export HOME=$real_home
result "DEV_DB_CMD is honored only for a marked self-test keys directory that is not \$HOME/.keys" $ok

echo "$run run, $passed passed, $failed failed"
if ((failed > 0)); then
	printf 'failed: %s\n' "${failed_names[@]}"
	exit 1
fi
