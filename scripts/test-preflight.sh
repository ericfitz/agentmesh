#!/usr/bin/env bash
# The store suites' preflight: the test databases are reachable before a suite runs.
#
#   scripts/test-preflight.sh
#
# With oracle among AGENTMESH_TEST_ENGINES (default postgres,oracle) it checks the
# machine-wide binding ~/.keys/agentmesh-adb-binding.json, the wallet directory and
# the account's key file by name, mode and owner (never a key file's content; the
# binding, which is not a secret, is read with jq), then reads the bound ADB's
# lifecycle state with `oci db autonomous-database get` on the binding's adb_ocid,
# with the profile and region of .local/test-adb.json. On that reply it makes the
# provisioning script's binding checks: the binding's compartment, the configured
# display name and database name, Always Free, OLTP, version 23 or later, mTLS
# required. A difference fails naming the item; a reply that lacks a field fails
# naming the field. A STOPPED database is started once and waited for (bounded at
# 10 minutes); a STARTING one is waited for. A database that is gone or terminated
# fails, printing `bash scripts/provision-test-adb.sh`. It creates nothing, writes no
# file in ~/.keys/, adopts no database and resets no password. With postgres among
# the engines it then runs the local database step, scripts/dev-db.sh up. A run
# without oracle makes no Oracle check and no oci call.
#
# It takes no argument. AGENTMESH_KEYS_DIR and AGENTMESH_LOCAL_DIR override the two
# directories when AGENTMESH_KEYS_SELFTEST=1. DEV_DB_CMD replaces scripts/dev-db.sh for
# the self-test only: it is honored only when AGENTMESH_KEYS_SELFTEST=1,
# AGENTMESH_KEYS_DIR is set and holds the self-test marker .agentmesh-selftest-keys (a
# regular file, no symlink) and is not $HOME/.keys, and refused by name otherwise.
set -euo pipefail

die() {
	echo "test-preflight: $*" >&2
	exit 1
}
say() { echo "test-preflight: $*"; }

(($# == 0)) || die "unknown argument '$1' (test-preflight takes no argument)"
((${BASH_VERSINFO[0]:-0} >= 4)) || die "bash 4 or newer is required (found ${BASH_VERSION:-unknown})"

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
provision="bash scripts/provision-test-adb.sh"

# The local database step's command. The override is refused, naming it, before
# any file is read and before any oci call.
dev_db=("$root/scripts/dev-db.sh")
if [[ -n ${DEV_DB_CMD+x} ]]; then
	[[ ${AGENTMESH_KEYS_SELFTEST:-} == 1 && -n ${AGENTMESH_KEYS_DIR:-} ]] ||
		die "DEV_DB_CMD is set outside a self-test (it needs AGENTMESH_KEYS_SELFTEST=1 and AGENTMESH_KEYS_DIR); refused"
	marker=$AGENTMESH_KEYS_DIR/.agentmesh-selftest-keys
	[[ -f $marker && ! -L $marker ]] ||
		die "DEV_DB_CMD is set but AGENTMESH_KEYS_DIR holds no self-test marker (a regular file .agentmesh-selftest-keys); refused"
	[[ ! $AGENTMESH_KEYS_DIR -ef ${HOME:-/nonexistent}/.keys ]] ||
		die "DEV_DB_CMD is set and AGENTMESH_KEYS_DIR is \$HOME/.keys; refused"
	[[ -n $DEV_DB_CMD ]] || die "DEV_DB_CMD is empty"
	dev_db=("$DEV_DB_CMD")
fi
if [[ -n ${AGENTMESH_KEYS_DIR:-} || -n ${AGENTMESH_LOCAL_DIR:-} ]]; then
	[[ ${AGENTMESH_KEYS_SELFTEST:-} == 1 ]] ||
		die "AGENTMESH_KEYS_DIR or AGENTMESH_LOCAL_DIR is set but AGENTMESH_KEYS_SELFTEST is not 1; the overrides are for self-tests only"
fi
poll_seconds=15
# The interval is set by the self-test only.
if [[ -n ${AGENTMESH_PREFLIGHT_POLL_SECONDS+x} ]]; then
	[[ ${AGENTMESH_KEYS_SELFTEST:-} == 1 ]] ||
		die "AGENTMESH_PREFLIGHT_POLL_SECONDS is set but AGENTMESH_KEYS_SELFTEST is not 1; the override is for self-tests only"
	poll_seconds=$AGENTMESH_PREFLIGHT_POLL_SECONDS
fi
[[ $poll_seconds =~ ^[0-9]+$ ]] || die "AGENTMESH_PREFLIGHT_POLL_SECONDS is not a whole number"
keys_dir=${AGENTMESH_KEYS_DIR:-$HOME/.keys}
local_dir=${AGENTMESH_LOCAL_DIR:-$root/.local}

# The engines: each name known, at least one.
pg=0 ora=0
engines_raw=${AGENTMESH_TEST_ENGINES-postgres,oracle}
[[ -n $engines_raw ]] || die "AGENTMESH_TEST_ENGINES is set and empty (known: postgres, oracle)"
[[ $engines_raw =~ ^[^,]+(,[^,]+)*$ ]] || die "AGENTMESH_TEST_ENGINES '$engines_raw' has an empty entry"
IFS=, read -r -a engines <<<"$engines_raw"
for e in "${engines[@]}"; do
	case $e in
	postgres) pg=1 ;;
	oracle) ora=1 ;;
	*) die "AGENTMESH_TEST_ENGINES names an unknown engine '$e' (known: postgres, oracle)" ;;
	esac
done
((pg || ora)) || die "AGENTMESH_TEST_ENGINES selects no engine"

local_step() {
	((pg)) || return 0
	"${dev_db[@]}" up || die "the local database step (scripts/dev-db.sh up) failed"
}

if ((!ora)); then
	local_step
	say "ok (postgres only: no Oracle check)"
	exit 0
fi

bash "$root/scripts/check-tools.sh" oci jq >/dev/null

uid=$(id -u)
# shellcheck source=scripts/lib/filestat.sh
. "$root/scripts/lib/filestat.sh"
# secure PATH dir|file: no symlink, the type, mode 700 or 600, owned by the caller.
secure() {
	local m o mo want=600
	[[ ! -L $1 ]] || die "$1 is a symlink"
	if [[ $2 == dir ]]; then
		[[ -d $1 ]] || die "$1 does not exist or is not a directory"
		want=700
	else
		[[ -f $1 ]] || die "$1 does not exist or is not a regular file"
	fi
	mo=$(file_mode_owner "$1") || die "cannot read the mode and owner of $1"
	read -r m o <<<"$mo"
	[[ $m == "$want" ]] || die "$1 has mode $m, want $want"
	[[ $o == "$uid" ]] || die "$1 is not owned by the caller"
}

binding_file=$keys_dir/agentmesh-adb-binding.json
wallet_dir=$keys_dir/agentmesh-adb-wallet
acct_file=$keys_dir/AGENTMESH_TEST_ADB_PW
config=$local_dir/test-adb.json

[[ -e $keys_dir || -L $keys_dir ]] || die "keys directory $keys_dir does not exist; run $provision"
secure "$keys_dir" dir
[[ -e $binding_file || -L $binding_file ]] || die "$binding_file does not exist: no test ADB is bound on this machine; run $provision"
secure "$binding_file" file
secure "$wallet_dir" dir
secure "$acct_file" file

bget() { jq -r --arg k "$1" '.[$k] | strings' "$binding_file"; }
jq -e 'type == "object"' "$binding_file" >/dev/null 2>&1 || die "$binding_file is not a JSON object"
b_region=$(bget oci_region) b_comp=$(bget compartment_ocid) b_adb=$(bget adb_ocid)
for k in oci_region compartment_ocid adb_ocid; do
	[[ -n $(bget "$k") ]] || die "$binding_file lacks $k"
done

[[ -f $config ]] || die "$config not found (keys: oci_profile, oci_region, compartment_name, adb_display_name, adb_db_name)"
jq -e 'type == "object"' "$config" >/dev/null 2>&1 || die "$config is not a JSON object"
cfg() { jq -r --arg k "$1" '.[$k] | strings' "$config"; }
profile=$(cfg oci_profile) region=$(cfg oci_region) display_name=$(cfg adb_display_name) db_name=$(cfg adb_db_name)
for k in oci_profile oci_region adb_display_name adb_db_name; do
	[[ -n $(cfg "$k") ]] || die "$config lacks $k"
done
[[ $region == "$b_region" ]] || die "the configured oci_region differs from the region in $binding_file"

ocx() { oci --profile "$profile" --region "$region" "$@"; }
# read_adb: sets reply to the bound database's get reply; a failed read fails the gate.
read_adb() {
	reply=$(ocx db autonomous-database get --autonomous-database-id "$b_adb" 2>/dev/null) ||
		die "the bound test ADB could not be read (it may be gone); run $provision"
}
# field JSON FILTER NAME: prints a field of the reply, failing naming it when absent.
field() {
	local v
	v=$(jq -r "$2 | select(. != null) | tostring" <<<"$1" 2>/dev/null) || die "the reply lacks the field $3"
	[[ -n $v ]] || die "the reply lacks the field $3"
	printf '%s' "$v"
}
# settings_ok: the provisioning script's binding checks, on the reply.
settings_ok() {
	local v
	v=$(field "$reply" '.data."compartment-id"' 'compartment-id')
	[[ $v == "$b_comp" ]] || die "the bound database is in another compartment than the binding's compartment_ocid"
	v=$(field "$reply" '.data."display-name"' 'display-name')
	[[ $v == "$display_name" ]] || die "the bound database's display name is not $display_name"
	v=$(field "$reply" '.data."db-name"' 'db-name')
	[[ ${v,,} == "${db_name,,}" ]] || die "the bound database's database name is not $db_name"
	v=$(field "$reply" '.data."is-free-tier"' 'is-free-tier')
	[[ $v == true ]] || die "the bound database is not an Always Free database"
	v=$(field "$reply" '.data."db-workload"' 'db-workload')
	[[ $v == OLTP ]] || die "the bound database is not a transaction-processing (OLTP) database"
	v=$(field "$reply" '.data."db-version"' 'db-version')
	if ! [[ $v =~ ^([0-9]+) ]] || ((BASH_REMATCH[1] < 23)); then
		die "the bound database does not run version 23 or later"
	fi
	v=$(field "$reply" '.data."is-mtls-connection-required"' 'is-mtls-connection-required')
	[[ $v == true ]] || die "the bound database does not require mTLS"
}

# The wait is bounded at 10 minutes, counted in reads (at least one per second).
poll_max=$((600 / (poll_seconds > 0 ? poll_seconds : 1)))

read_adb
state=$(field "$reply" '.data."lifecycle-state"' 'lifecycle-state')
case $state in
TERMINATED | TERMINATING) die "the bound test ADB is $state; run $provision" ;;
esac
settings_ok
case $state in
AVAILABLE) ;;
STOPPED)
	if ocx db autonomous-database start --autonomous-database-id "$b_adb" >/dev/null 2>&1; then
		say "the bound test ADB was STOPPED: started"
	else
		# Another preflight may have started it first: read the state again,
		# and wait when it is starting or available.
		read_adb
		state=$(field "$reply" '.data."lifecycle-state"' 'lifecycle-state')
		case $state in
		STARTING | AVAILABLE) say "the start was refused, and the bound test ADB is $state (another preflight started it): waiting" ;;
		*) die "the start of the bound test ADB failed (state $state)" ;;
		esac
	fi
	;;
STARTING) say "the bound test ADB is STARTING: waiting" ;;
*) die "the bound test ADB is $state, neither AVAILABLE, STOPPED nor STARTING; try again later" ;;
esac
n=0
while [[ $state != AVAILABLE ]]; do
	((n < poll_max)) || die "the bound test ADB did not become AVAILABLE within 10 minutes (last state $state)"
	((n == 0)) || sleep "$poll_seconds"
	n=$((n + 1))
	read_adb
	state=$(field "$reply" '.data."lifecycle-state"' 'lifecycle-state')
	case $state in
	AVAILABLE | STARTING | STOPPED) ;;
	*) die "the bound test ADB became $state while starting" ;;
	esac
done
say "the bound test ADB is AVAILABLE"
local_step
say "ok"
