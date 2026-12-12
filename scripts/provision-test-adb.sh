#!/usr/bin/env bash
# shellcheck disable=SC2016 # jq programs, on purpose
# Provisions the test Oracle Autonomous Database (Always Free) in OCI. Create-once.
#
#   scripts/provision-test-adb.sh [--oci-only]
#
# Reads .local/test-adb.json (oci_profile, oci_region, compartment_name,
# adb_display_name, adb_db_name). The machine-wide binding, the authority, is
# ~/.keys/agentmesh-adb-binding.json (not secret, mode 600): oci_region,
# tenancy_ocid, compartment_ocid, adb_ocid and the wallet's provenance
# (wallet_adb_ocid, wallet_sha256). Secrets: ~/.keys/AGENTMESH_TEST_ADB_ADMIN_PW,
# ~/.keys/AGENTMESH_TEST_ADB_WALLET_PW and the wallet directory
# ~/.keys/agentmesh-adb-wallet. .local/test-db.json key "oracle" is a derived copy
# for later tasks, rewritten on every successful run; its other keys are kept, and
# no decision is taken from it.
#
# Create-once (Eric's decision): the script only ever creates. It never
# replaces, deletes or overwrites the admin password file, the binding's ids or
# a database. The one exception is the wallet: when its provenance fails, the
# wallet directory and the wallet password file are generated again together.
# Every state it cannot settle unambiguously stops the run and prints the manual
# step (files and steps only, never an id). A stop says what this run already did,
# or that it changed nothing; a failure after the run's first change says what it did:
#   - the bound database is gone or cannot be read;
#   - no binding, but a database of the display name exists (this includes the
#     window after a create whose reply was lost);
#   - a binding without the admin password file, or the password file without a
#     binding (the two must exist together; a lone password file is never to be
#     removed on local evidence: a create from any checkout may have used it);
#   - the binding does not hold (region, tenancy, compartment, database settings).
#
# Second run: changes nothing. Overlapping runs: refused by the lock directory
# ~/.keys/.agentmesh-provision.lock. Every temporary file lives in the
# tool-owned staging directory ~/.keys/.agentmesh-provision/, swept after the
# lock is taken. It prints names, never an id or a secret.
#
# The account phase (Task 6) runs after the OCI phase has succeeded, never after a
# stop or a failure, and not with --oci-only. It builds tools/adbsetup into the
# staging directory (before any key file is generated or credential loaded),
# writes ~/.keys/AGENTMESH_TEST_ADB_PW once if it is missing (create-once), and
# runs the binary through scripts/with-keys.sh; the binary's exit status selects
# the outcome (0 done; 3, 4 and any other status a failure; 5, 6 and 7 a stop
# with its manual step). It needs go on PATH.
#
# AGENTMESH_KEYS_DIR and AGENTMESH_LOCAL_DIR override the two directories for
# self-tests only: they are honored only when AGENTMESH_KEYS_SELFTEST=1.
# ADBSETUP_PKG replaces the package built for the account phase (the self-test's
# helper); it is honored only when AGENTMESH_KEYS_SELFTEST=1, AGENTMESH_KEYS_DIR
# is set, that directory holds the self-test marker .agentmesh-selftest-keys (a
# regular file, no symlink) and is not $HOME/.keys, and refused otherwise.
set -euo pipefail
set +xv
# No automatic export: an inherited allexport would put every value, the generated
# passwords included, in each child's environment.
set +a
umask 077
# pw holds a generated password while it is handed to jq. It is shell-only: an
# export attribute inherited from the caller is dropped here.
unset pw
declare +x pw=''

# changes: what this run has done so far, for the lead of a stop or a failure.
changes=()
changed() { changes+=("$1"); }
# lead NOCHANGE: the start of a stop or failure message. After the run's first
# change it names what the run did; before it, it is NOCHANGE.
lead() {
	local did
	if ((${#changes[@]})); then
		did=$(printf '%s, ' "${changes[@]}")
		printf 'provision-test-adb: stopped after this run %s: ' "${did%, }"
	else
		printf 'provision-test-adb: %s' "$1"
	fi
}
die() {
	echo "$(lead '')$*" >&2
	exit 1
}
# stop WHAT STEP: an ambiguous state, and the manual step for it.
stop() {
	echo "$(lead 'stopped, nothing changed: ')$1" >&2
	echo "provision-test-adb: manual step: $2" >&2
	exit 1
}
say() { echo "provision-test-adb: $*"; }
exists() { [[ -e $1 || -L $1 ]]; }

((${BASH_VERSINFO[0]:-0} >= 4)) || die "bash 4 or newer is required (found ${BASH_VERSION:-unknown})"

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# The Always Free ADB limit (OCI service limits, service "database").
limit_service=database
limit_name='adb-free-count'
home_region_note="Always Free databases are created only in the tenancy's home region"
admin_key=AGENTMESH_TEST_ADB_ADMIN_PW
wallet_key=AGENTMESH_TEST_ADB_WALLET_PW
acct_key=AGENTMESH_TEST_ADB_PW
wallet_name=agentmesh-adb-wallet
poll_seconds=${AGENTMESH_PROVISION_POLL_SECONDS:-30}
poll_max=${AGENTMESH_PROVISION_POLL_MAX:-120}

oci_only=0
for a in "$@"; do
	case $a in
	--oci-only) oci_only=1 ;;
	*) die "unknown argument '$a' (accepted: --oci-only)" ;;
	esac
done
# The account phase's package. The override is refused, naming it, before the
# build, before any credential is loaded and before any file is read or written.
adbsetup_pkg=./tools/adbsetup
if [[ -n ${ADBSETUP_PKG+x} ]]; then
	[[ ${AGENTMESH_KEYS_SELFTEST:-} == 1 && -n ${AGENTMESH_KEYS_DIR:-} ]] ||
		die "ADBSETUP_PKG is set outside a self-test (it needs AGENTMESH_KEYS_SELFTEST=1 and AGENTMESH_KEYS_DIR); refused"
	marker=$AGENTMESH_KEYS_DIR/.agentmesh-selftest-keys
	[[ -f $marker && ! -L $marker ]] ||
		die "ADBSETUP_PKG is set but AGENTMESH_KEYS_DIR holds no self-test marker (a regular file .agentmesh-selftest-keys); refused"
	[[ ! $AGENTMESH_KEYS_DIR -ef ${HOME:-/nonexistent}/.keys ]] ||
		die "ADBSETUP_PKG is set and AGENTMESH_KEYS_DIR is \$HOME/.keys; refused"
	[[ $ADBSETUP_PKG =~ ^\./[A-Za-z0-9_./-]+$ ]] || die "ADBSETUP_PKG is not a package path of the form ./dir"
	adbsetup_pkg=$ADBSETUP_PKG
fi
[[ $poll_seconds =~ ^[0-9]+$ ]] || die "AGENTMESH_PROVISION_POLL_SECONDS is not a whole number"
[[ $poll_max =~ ^[1-9][0-9]*$ ]] || die "AGENTMESH_PROVISION_POLL_MAX is not a positive whole number"

if [[ -n ${AGENTMESH_KEYS_DIR:-} || -n ${AGENTMESH_LOCAL_DIR:-} ]]; then
	[[ ${AGENTMESH_KEYS_SELFTEST:-} == 1 ]] ||
		die "AGENTMESH_KEYS_DIR or AGENTMESH_LOCAL_DIR is set but AGENTMESH_KEYS_SELFTEST is not 1; the overrides are for self-tests only"
fi
keys_dir=${AGENTMESH_KEYS_DIR:-$HOME/.keys}
local_dir=${AGENTMESH_LOCAL_DIR:-$root/.local}

bash "$root/scripts/check-tools.sh" oci jq openssl unzip >/dev/null
if ((!oci_only)); then
	command -v go >/dev/null 2>&1 || die "go is not on PATH (the account phase builds tools/adbsetup; run with --oci-only to skip it)"
fi

# .local is checked before anything in it is read.
[[ ! -L $local_dir ]] || die "$local_dir is a symlink"
[[ -d $local_dir ]] || die "$local_dir is not a directory"

# Configuration.
config=$local_dir/test-adb.json
copy_file=$local_dir/test-db.json
[[ -f $config ]] || die "$config not found (keys: oci_profile, oci_region, compartment_name, adb_display_name, adb_db_name)"
jq -e 'type == "object"' "$config" >/dev/null 2>&1 || die "$config is not a JSON object"
want_keys=(oci_profile oci_region compartment_name adb_display_name adb_db_name)
extra=$(jq -r --argjson w "$(printf '%s\n' "${want_keys[@]}" | jq -R . | jq -s .)" 'keys - $w | join(", ")' "$config")
[[ -z $extra ]] || die "$config has unknown key(s): $extra"
cfg() {
	local v
	v=$(jq -r --arg k "$1" 'if (.[$k] | type) == "string" then .[$k] else "" end' "$config")
	[[ -n $v ]] || die "$config: key $1 is missing, empty or not a string"
	[[ $v =~ ^[A-Za-z0-9._-]+$ ]] || die "$config: key $1 holds a character outside [A-Za-z0-9._-]"
	printf '%s' "$v"
}
profile=$(cfg oci_profile)
region=$(cfg oci_region)
comp_name=$(cfg compartment_name)
display_name=$(cfg adb_display_name)
db_name=$(cfg adb_db_name)
# The rule of "oci db autonomous-database create --help" for --db-name.
[[ $db_name =~ ^[A-Za-z][A-Za-z0-9]{0,29}$ ]] ||
	die "$config: key adb_db_name must start with a letter and hold at most 30 letters and digits"
db_name_lc=$(tr '[:upper:]' '[:lower:]' <<<"$db_name")

# read_copy: sets prev to the existing derived copy, or {} when there is none. An
# existing copy must be one readable JSON object; anything else fails, and the file
# is left as it is. Called before any cloud call, and again for the final merge.
prev='{}'
read_copy() {
	[[ ! -L $copy_file ]] || die "$copy_file is a symlink"
	prev='{}'
	exists "$copy_file" || return 0
	[[ -f $copy_file ]] || die "$copy_file is not a regular file"
	prev=$(jq -c -s -e 'select(length == 1 and (.[0] | type == "object")) | .[0]' "$copy_file" 2>/dev/null) ||
		die "$copy_file cannot be read or is not exactly one JSON object; it is left unchanged (fix it, then run again)"
}
read_copy

# The keys directory and the files kept in it. The mode and owner come from the
# shared probe; only the modification time needs the per-OS dispatch.
# shellcheck source=scripts/lib/filestat.sh
. "$root/scripts/lib/filestat.sh"
case $(uname -s) in
Darwin)
	mtime_utc() {
		local s
		s=$(stat -f '%m' "$1") && date -u -r "$s" '+%Y-%m-%dT%H:%M:%SZ'
	}
	;;
Linux)
	mtime_utc() {
		local s
		s=$(stat -c '%Y' "$1") && date -u -d "@$s" '+%Y-%m-%dT%H:%M:%SZ'
	}
	;;
*) die "unsupported operating system $(uname -s) (Darwin or Linux)" ;;
esac
uid=$(id -u)
# secure PATH KIND(file|dir): refuses a symlink, the wrong type, mode or owner.
secure() {
	local m o mo want=600
	[[ ! -L $1 ]] || die "$1 is a symlink"
	if [[ $2 == dir ]]; then
		[[ -d $1 ]] || die "$1 is not a directory"
		want=700
	else
		[[ -f $1 ]] || die "$1 is not a regular file"
	fi
	mo=$(file_mode_owner "$1") || die "cannot read the mode and owner of $1"
	read -r m o <<<"$mo"
	[[ $m == "$want" ]] || die "$1 has mode $m, want $want"
	[[ $o == "$uid" ]] || die "$1 is not owned by the caller"
}
exists "$keys_dir" || die "keys directory $keys_dir does not exist (create it with mode 700)"
secure "$keys_dir" dir
binding_file=$keys_dir/agentmesh-adb-binding.json
admin_file=$keys_dir/$admin_key
wallet_pw_file=$keys_dir/$wallet_key
acct_file=$keys_dir/$acct_key
wallet_dir=$keys_dir/$wallet_name
stage_root=$keys_dir/.agentmesh-provision

# One run at a time, across every checkout on this machine.
lock=$keys_dir/.agentmesh-provision.lock
own_lock=0
copy_lock=$local_dir/test-db.json.lock
own_copy_lock=0
temps=()
tempfiles=()
# release_copy_lock: the one removal of the copy lock, under this run's ownership
# flag; the exit cleanup and the release before the account phase both call it.
release_copy_lock() {
	if ((own_copy_lock)); then rmdir "$copy_lock" 2>/dev/null || true; fi
	own_copy_lock=0
}
cleanup() {
	local t
	for t in ${temps[@]+"${temps[@]}"}; do rm -rf "$t"; done
	for t in ${tempfiles[@]+"${tempfiles[@]}"}; do rm -f "$t"; done
	release_copy_lock
	if ((own_lock)); then rmdir "$lock" 2>/dev/null || true; fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
trap 'exit 141' PIPE
mkdir "$lock" 2>/dev/null || die "another run holds the lock $lock (if none is running, remove that directory)"
own_lock=1

# The tool-owned staging directory: the only place swept, and the run's TMPDIR.
if exists "$stage_root"; then
	secure "$stage_root" dir
	find "$stage_root" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
else
	mkdir -m 700 "$stage_root"
fi
export TMPDIR=$stage_root

# stagetemp VAR [-d]: sets VAR to a new path in the staging directory, registered
# for removal before anything is written to it. Never call it in a subshell.
stagetemp() {
	local __st
	__st=$stage_root/$(openssl rand -hex 8)
	temps+=("$__st")
	if [[ ${2:-} == -d ]]; then mkdir -m 700 "$__st"; else (set -o noclobber && : >"$__st"); fi
	printf -v "$1" '%s' "$__st"
}

for f in "$binding_file" "$admin_file" "$wallet_pw_file" "$acct_file"; do
	! exists "$f" || secure "$f" file
done
# wallet_name_ok NAME: the only entry names a wallet may hold.
wallet_name_ok() { [[ $1 =~ ^[A-Za-z0-9._-]+$ && $1 != .* ]]; }
if exists "$wallet_dir"; then
	secure "$wallet_dir" dir
	# The listing goes to a file first: a failed listing fails the run, never a partial check.
	listing=''
	stagetemp listing
	find "$wallet_dir" -mindepth 1 -maxdepth 1 -print0 >"$listing" || die "could not list the wallet directory $wallet_dir"
	while IFS= read -r -d '' f; do
		wallet_name_ok "${f##*/}" || die "the wallet directory $wallet_dir holds an unexpected entry (remove the directory; the next run generates a new wallet)"
		secure "$f" file
	done <"$listing"
	rm -f "$listing"
fi

# ocx: oci with the profile and region. Its error text goes to a staging file
# and is never shown: the CLI's own messages can carry ids.
ocierr_file=''
stagetemp ocierr_file
ocx() {
	oci --profile "$profile" --region "$region" "$@" 2>"$ocierr_file"
}
is_not_found() { grep -q -e '"status": 404' -e 'NotAuthorizedOrNotFound' "$ocierr_file"; }
# field JSON PATH LABEL: a string from oci output, or a failure naming it.
field() {
	local v
	v=$(jq -r "$2 // empty | strings" <<<"$1" 2>/dev/null) || true
	[[ -n $v ]] || die "oci output has no $3"
	printf '%s' "$v"
}

start_over="remove $binding_file, $admin_file and $acct_file to start over, once the bound database is gone: terminate it in the console only once you have matched its OCID to adb_ocid in $binding_file (recorded from its create), or wait until OCI has reclaimed it"
# The console steps (the missing admin password file, statuses 5, 6 and 7)
# open with the OCID comparison; they print no id.
ocid_check="in the OCI console, open the database whose OCID equals adb_ocid in $binding_file, comparing the two yourself on this machine; if they differ, change nothing, in the console or in any file"
newpw_step="set a new ADMIN password in the console (this also unlocks ADMIN); generate it yourself, in your own terminal, never in or by an agent's session, in the generator's form: 24 letters and digits, with an upper-case letter, a lower-case letter and a digit, and without \"admin\"; before the next run, write it into $admin_file yourself, in an editor in your own terminal, not with a shell command and not from an agent's session; keep the file's one line, export $admin_key='<password>', and its mode 600; check afterwards that the editor left no backup or swap file in $keys_dir; never paste the password into a chat or an agent's prompt; no tool writes this file; then run the script again"
read_failed="a read can fail for a while: if the database $display_name still exists in the console, run again first; if it is gone, $start_over"
# lone_step: the manual step for an admin password file without a binding. The file
# is never to be removed on local evidence: a create from any checkout on this
# machine, with any profile, region, compartment or names, may have reached OCI with
# it. A creation time only narrows the candidates; only the audited create links one.
lone_step() {
	local when
	when=$(mtime_utc "$admin_file") || when='unknown (the file cannot be read here)'
	printf '%s' "keep $admin_file; the script will not continue while it stands alone. If this file may have been written or edited by hand, for any reason (the steps of statuses 6 and 7, or the stop for a missing admin password file), its modification time dates that write, not the create: do not bind and do not terminate from this step; keep the file and leave every candidate untouched. Such a file has no further step here: the stop stays until Eric decides. Only for a file never written or edited by hand does the following apply. An earlier create from any checkout on this machine may have reached OCI with it. The modification time, $when, only narrows the candidates: allow a few minutes of clock slack around it. Search every OCI profile (tenancy) that any checkout on this machine uses, in each tenancy's home region (Always Free databases exist only there), across every compartment; OCI Search, with a structured query on autonomousdatabase resources whose timeCreated is near that time, is the quick way. Logging Search over the _Audit log, subcompartments included, is the quick way to search Audit (oci audit event list covers one compartment, without subcompartments). A candidate is yours only when it is independently linked to the original create: an OCI Audit event for CreateAutonomousDatabase with a success (2xx) status, whose data.resourceId is that database's OCID, made by the principal of that profile (each tenancy has its own) at that time, and the display name and database name, checked on the database itself, are the display name and database name your configuration held then, and exactly one such database. If exactly one database is so linked, record its binding by hand as docs/test-databases.md describes, or terminate it and, once it is TERMINATED, remove $admin_file and run again. If the file was never written or edited by hand, and there is no CreateAutonomousDatabase event by your principal with a success status around that time, and the search ran at least 1 hour after the modification time (Audit ingestion lag), and the file is younger than the tenancy's Audit retention, and the search covered every compartment, subcompartments included, of each tenancy in its home region, by that profile's principal, and the database search found no candidate either, then no database was created from the file: remove $admin_file and run again. Otherwise the result is uncertain: keep the file. If you are uncertain, keep the password file and leave every database and binding untouched"
}
# race_step: the manual step when the binding appeared while this run held the lock.
race_step() {
	printf '%s' "keep $binding_file and $admin_file. Another process wrote the binding while this run held the lock, after this run created the database $display_name in $comp_name. Make sure no other provisioning is running, then reconcile in the console as docs/test-databases.md describes before you change either file"
}

# The binding.
have_binding=0
b_region='' b_tenancy='' b_comp='' b_adb='' w_adb='' w_sha=''
if exists "$binding_file"; then
	jq -e 'type == "object"' "$binding_file" >/dev/null 2>&1 || die "$binding_file is not a JSON object"
	extra=$(jq -r 'keys - ["oci_region", "tenancy_ocid", "compartment_ocid", "adb_ocid", "wallet_adb_ocid", "wallet_sha256"] | join(", ")' "$binding_file")
	[[ -z $extra ]] || die "$binding_file has unknown key(s): $extra"
	for k in oci_region tenancy_ocid compartment_ocid adb_ocid wallet_adb_ocid wallet_sha256; do
		jq -e --arg k "$k" 'has($k) | not' "$binding_file" >/dev/null ||
			jq -e --arg k "$k" '.[$k] | type == "string" and length > 0' "$binding_file" >/dev/null ||
			die "$binding_file: $k is not a non-empty string"
	done
	bget() { jq -r --arg k "$1" '.[$k] // empty' "$binding_file"; }
	b_region=$(bget oci_region) b_tenancy=$(bget tenancy_ocid) b_comp=$(bget compartment_ocid) b_adb=$(bget adb_ocid)
	w_adb=$(bget wallet_adb_ocid) w_sha=$(bget wallet_sha256)
	for k in oci_region tenancy_ocid compartment_ocid adb_ocid; do
		[[ -n $(bget $k) ]] || die "$binding_file lacks $k"
	done
	have_binding=1
	[[ $b_region == "$region" ]] ||
		stop "the configured oci_region differs from the region in $binding_file" "set oci_region in $config back to the bound region, or $start_over"
	exists "$admin_file" ||
		stop "$binding_file exists but the admin password file $admin_file is missing" "$ocid_check. Then $newpw_step"
elif exists "$admin_file"; then
	step=$(lone_step)
	stop "the admin password file $admin_file exists without a binding ($binding_file): an earlier create may have reached OCI with it" "$step"
fi

# The profile's tenancy: the root compartment, which has no parent.
comps=$(ocx iam compartment list --include-root --all) || die "could not list the tenancy's compartments"
tenancy=$(jq -r '[.data[]? | select(."compartment-id" == null or ."compartment-id" == .id) | .id | strings]
	| if length == 1 then .[0] else empty end' <<<"$comps")
[[ -n $tenancy ]] || die "could not tell the profile's tenancy (no single root compartment in the listing)"

if ((have_binding)); then
	[[ $tenancy == "$b_tenancy" ]] || stop "the profile resolves to another tenancy than $binding_file" "set oci_profile in $config to a profile of the bound tenancy, or $start_over"
	c=$(ocx iam compartment get --compartment-id "$b_comp") || stop "the bound compartment cannot be read" "check the compartment $comp_name in the console, or $start_over"
	# A field is read before it is compared: a die inside [[ $(...) ]] would exit only the subshell.
	v=$(field "$c" '.data.name' 'compartment name') || exit 1
	[[ $v == "$comp_name" ]] ||
		stop "the bound compartment is not named $comp_name" "set compartment_name in $config to the bound compartment's name, or $start_over"
	v=$(field "$c" '.data."lifecycle-state"' 'compartment state') || exit 1
	[[ $v == ACTIVE ]] || stop "the bound compartment $comp_name is not active" "$start_over"
	comp=$b_comp
	say "compartment $comp_name: kept"
else
	matches=$(jq -r --arg n "$comp_name" --arg t "$tenancy" \
		'[.data[]? | select(.name == $n and .id != $t and ."lifecycle-state" == "ACTIVE") | .id] | join(" ")' <<<"$comps")
	read -r -a ids <<<"$matches"
	if ((${#ids[@]} > 1)); then
		stop "${#ids[@]} active compartments named $comp_name exist in the tenancy" "rename or delete the extra compartments in the console"
	elif ((${#ids[@]} == 1)); then
		comp=${ids[0]}
		say "compartment $comp_name: found"
	else
		c=$(ocx iam compartment create --compartment-id "$tenancy" --name "$comp_name" \
			--description "agentmesh test databases" --wait-for-state ACTIVE) || die "could not create the compartment $comp_name ($home_region_note, and compartments are created through it)"
		changed "created the compartment $comp_name"
		comp=$(field "$c" '.data.id' 'compartment id')
		say "compartment $comp_name: created"
	fi
fi

# settings_ok JSON: the live database is the configured one, exactly.
settings_ok() {
	local v what="the database $display_name"
	v=$(field "$1" '.data."compartment-id"' 'database compartment') || exit 1
	[[ $v == "$comp" ]] || stop "$what is in another compartment than $comp_name" "$start_over"
	v=$(field "$1" '.data."display-name"' 'display name') || exit 1
	[[ $v == "$display_name" ]] ||
		stop "the bound database's display name is not $display_name" "set adb_display_name in $config to the bound database's display name, or $start_over"
	v=$(field "$1" '.data."db-name"' 'database name') || exit 1
	[[ ${v,,} == "$db_name_lc" ]] ||
		stop "the bound database's database name is not $db_name" "set adb_db_name in $config to the bound database's name, or $start_over"
	jq -e '.data."is-free-tier" == true' <<<"$1" >/dev/null || stop "$what is not an Always Free database" "$start_over"
	jq -e '.data."db-workload" == "OLTP"' <<<"$1" >/dev/null || stop "$what is not a transaction-processing (OLTP) database" "$start_over"
	jq -e '.data."is-mtls-connection-required" == true' <<<"$1" >/dev/null || stop "$what does not require mTLS" "require mutual TLS for it in the console, or $start_over"
	jq -e '.data."db-version" | strings | (capture("^(?<m>[0-9]+)").m // "0" | tonumber) >= 23' <<<"$1" >/dev/null 2>&1 ||
		stop "$what does not run version 23 or later" "$start_over"
}

# genpw FILE NAME: sets pw to 24 of [A-Za-z0-9] (one of each class, no "admin")
# and writes "export NAME='<pw>'" to FILE. The value stays in memory: it is never
# read back from a file. pw is declared shell-only at the top.
genpw() {
	pw=''
	while ! [[ ${#pw} -eq 24 && $pw =~ [A-Z] && $pw =~ [a-z] && $pw =~ [0-9] && ! ${pw,,} =~ admin ]]; do
		pw=$(openssl rand -base64 96 | tr -dc 'A-Za-z0-9' | cut -c1-24)
	done
	printf "export %s='%s'\n" "$2" "$pw" >"$1"
	chmod 600 "$1"
}
# pwjson VAR FILTER: sets VAR to a --from-json input file made by FILTER from pw,
# which reaches jq on stdin (printf is a builtin: no argument list).
pwjson() {
	local __out
	stagetemp __out
	printf '%s' "$pw" | jq -Rs "$2" >"$__out"
	printf -v "$1" '%s' "$__out"
}
# put SRC DEST STEPFN: moves SRC to DEST only if DEST does not exist (create-once);
# otherwise it stops with the manual step that STEPFN prints.
put() {
	local step
	if exists "$2"; then
		step=$("$3")
		stop "$2 appeared during the run" "$step"
	fi
	# GNU mv 9.2 and later exits 1 when -n skips an existing target; BSD mv exits 0.
	# The status is handled here, so the stop below still prints its manual step.
	if ! mv -n "$1" "$2"; then
		exists "$2" || die "could not move $1 to $2"
	fi
	if [[ -e $1 ]]; then
		step=$("$3")
		stop "$2 appeared during the run" "$step"
	fi
}

# The database.
adb=""
adb_json=""
created=0
if ((have_binding)); then
	adb_json=$(ocx db autonomous-database get --autonomous-database-id "$b_adb") ||
		stop "the bound database cannot be read (gone, or not visible to this profile)" "$read_failed"
	st=$(field "$adb_json" '.data."lifecycle-state"' 'database state')
	[[ $st != TERMINATED && $st != TERMINATING ]] || stop "the bound database is $st" "$start_over"
	adb=$b_adb
	settings_ok "$adb_json"
	say "database $display_name: kept"
	say "key file $admin_key: kept"
else
	list=$(ocx db autonomous-database list --compartment-id "$comp" --display-name "$display_name" \
		--lifecycle-state-not-equal-to TERMINATED --all) || die "could not list the databases in $comp_name"
	# The CLI prints nothing for an empty list; anything else must be {data: [...]}.
	n=0
	if [[ -n ${list//[[:space:]]/} ]]; then
		jq -e 'type == "object" and (.data | type) == "array" and all(.data[]; type == "object")' <<<"$list" >/dev/null 2>&1 ||
			die "the database list for $comp_name has an unexpected shape; no database was created"
		# Every same-name database not TERMINATED counts, TERMINATING included.
		n=$(jq -r '[.data[] | select(."lifecycle-state" != "TERMINATED")] | length' <<<"$list")
	fi
	if ((n > 0)); then
		if ((n == 1)); then
			found="a database named $display_name exists" obj=it
		else
			found="$n databases named $display_name exist" obj=them
		fi
		stop "$found in $comp_name and this machine has no binding ($binding_file); the script will not use $obj or create another next to $obj" \
			"choose different names (adb_display_name and adb_db_name) in $config and run again; leave every database found untouched"
	fi
	if ! q=$(ocx limits resource-availability get --service-name "$limit_service" --limit-name "$limit_name" --compartment-id "$tenancy"); then
		is_not_found && die "the Always Free Autonomous Database limit $limit_name is unknown to the limits service ($home_region_note)"
		die "the limits query for $limit_name failed"
	fi
	avail=$(jq -r '.data.available // empty' <<<"$q")
	[[ $avail =~ ^[0-9]+$ ]] || die "the Always Free Autonomous Database limit $limit_name reported no availability"
	((avail >= 1)) || die "no Always Free Autonomous Database quota left (limit $limit_name; $home_region_note)"
	vers=$(ocx db autonomous-db-version list --compartment-id "$comp" --db-workload OLTP --all) || die "could not list the database versions"
	version=$(jq -r '[.data[]? | select(."is-free-tier-enabled" == true and ."db-workload" == "OLTP") | .version | strings
		| select((capture("^(?<m>[0-9]+)").m // "0" | tonumber) >= 23)]
		| sort_by(capture("^(?<m>[0-9]+)").m | tonumber) | last // empty' <<<"$vers")
	[[ -n $version ]] || die "no Always Free database version of 23 or later is offered ($home_region_note)"
	# The password file is written before the create, so a create whose reply is lost keeps it.
	newpw='' input=''
	stagetemp newpw
	genpw "$newpw" "$admin_key"
	put "$newpw" "$admin_file" lone_step
	changed "wrote the admin password file $admin_file"
	pwjson input "$(jq -n -c --arg c "$comp" --arg n "$display_name" --arg d "$db_name" --arg v "$version" \
		'{compartmentId: $c, displayName: $n, dbName: $d, dbVersion: $v, dbWorkload: "OLTP", isFreeTier: true, isMtlsConnectionRequired: true}') + {adminPassword: .}"
	pw=''
	r=$(ocx db autonomous-database create --from-json "file://$input") ||
		die "the database create failed ($home_region_note); it may still have reached OCI, so $admin_file is kept: run again for the manual step"
	rm -f "$input"
	changed "created the database $display_name"
	adb=$(field "$r" '.data.id' 'database id')
	b=''
	stagetemp b
	jq -n --arg r "$region" --arg t "$tenancy" --arg c "$comp" --arg a "$adb" \
		'{oci_region: $r, tenancy_ocid: $t, compartment_ocid: $c, adb_ocid: $a}' >"$b"
	put "$b" "$binding_file" race_step
	changed "wrote the binding $binding_file"
	created=1
	say "database $display_name: created (version $version)"
	say "key file $admin_key: written"
	say "binding $binding_file: written"
fi

# wait_available: waits for AVAILABLE, checking the live settings on every read;
# a stopped database is started.
wait_available() {
	local i started=0 st
	for ((i = 0; ; i++)); do
		adb_json=$(ocx db autonomous-database get --autonomous-database-id "$adb") ||
			stop "the bound database cannot be read (gone, or not visible to this profile)" "$read_failed"
		settings_ok "$adb_json"
		st=$(field "$adb_json" '.data."lifecycle-state"' 'database state')
		case $st in
		AVAILABLE) return 0 ;;
		STOPPED)
			((!started)) || die "the database $display_name stopped again after a start"
			ocx db autonomous-database start --autonomous-database-id "$adb" >/dev/null || die "could not start the database $display_name"
			started=1
			changed "started the database $display_name"
			say "database $display_name: started"
			;;
		PROVISIONING | STARTING | STOPPING | RESTARTING | UPDATING | UPGRADING | RESTORE_IN_PROGRESS | BACKUP_IN_PROGRESS | SCALE_IN_PROGRESS | MAINTENANCE_IN_PROGRESS) ;;
		TERMINATED | TERMINATING) stop "the bound database is $st" "$start_over" ;;
		*) die "the database $display_name is in state $st" ;;
		esac
		((i < poll_max)) || die "the database $display_name did not become AVAILABLE in time"
		sleep "$poll_seconds"
	done
}
wait_available
: "$created"

# The wallet. Its provenance covers every file, in sorted order.
# wallet_sum DIR: sets wsum to one SHA-256 over each file's name and SHA-256. The
# listing and every digest must succeed: a partial manifest is never recorded or
# accepted. Call it directly, never in a subshell (it registers staging files).
wsum=''
wallet_sum() {
	local list manifest f h
	wsum=''
	list='' manifest=''
	stagetemp list
	stagetemp manifest
	(cd "$1" && find . -type f -print0 | LC_ALL=C sort -z) >"$list" || die "could not list the wallet files in $1"
	[[ -s $list ]] || die "the wallet directory $1 holds no file"
	while IFS= read -r -d '' f; do
		h=$(openssl dgst -sha256 -r "$1/${f#./}") || die "could not hash the wallet file ${f#./}"
		h=${h%% *}
		[[ $h =~ ^[0-9a-f]{64}$ ]] || die "could not hash the wallet file ${f#./}"
		printf '%s %s\n' "$f" "$h" >>"$manifest"
	done <"$list"
	h=$(openssl dgst -sha256 -r "$manifest") || die "could not hash the wallet manifest"
	h=${h%% *}
	[[ $h =~ ^[0-9a-f]{64}$ ]] || die "could not hash the wallet manifest"
	rm -f "$list" "$manifest"
	wsum=$h
}
# Candidate service names, only from get's connection values: the part after the
# last "/" of an easy-connect string, the whole value when it has neither "/"
# nor "(", or the service_name of a descriptor.
db_services() {
	jq -r '.data."connection-strings" // {} | ((."all-connection-strings" // {}) | to_entries[] | .value | strings),
		((.profiles // [])[] | .value | strings)' <<<"$adb_json" |
		sed -E -n -e 's/.*\([Ss][Ee][Rr][Vv][Ii][Cc][Ee]_[Nn][Aa][Mm][Ee]=([^)]+)\).*/\1/p' \
			-e '/\(/!{s#^.*/([^/]+)$#\1#;p;}'
}
alias=${db_name_lc}_tp
# tns_service DIR: the service name of the alias in DIR/tnsnames.ora.
tns_service() {
	local line s
	line=$(grep -i -E "^${alias}[[:space:]]*=" "$1/tnsnames.ora" | head -n 1) || true
	[[ -n $line ]] || die "the wallet's tnsnames.ora has no entry $alias"
	s=$(sed -E -n 's/.*\([Ss][Ee][Rr][Vv][Ii][Cc][Ee]_[Nn][Aa][Mm][Ee]=([^)]+)\).*/\1/p' <<<"$line")
	[[ -n $s ]] || die "the wallet's entry $alias has no service name"
	printf '%s' "$s"
}
check_service() {
	local svc services
	svc=$(tns_service "$1")
	services=$(db_services)
	[[ -n $services ]] || die "the database reported no connection strings"
	grep -qxF -- "$svc" <<<"$services" || die "the wallet's service for $alias is not among the database's connection strings"
}
# set_binding_wallet ID SHA: records the wallet's provenance (temporary file and mv).
set_binding_wallet() {
	local t
	stagetemp t
	jq --arg a "$1" --arg s "$2" '. + {wallet_adb_ocid: $a, wallet_sha256: $s}' "$binding_file" >"$t"
	chmod 600 "$t"
	mv "$t" "$binding_file"
}

wallet_ok=0
if [[ $w_adb == "$adb" && -n $w_sha && -f $wallet_pw_file && -f $wallet_dir/cwallet.sso && -f $wallet_dir/tnsnames.ora ]]; then
	wallet_sum "$wallet_dir"
	[[ $wsum != "$w_sha" ]] || wallet_ok=1
fi
if ((!wallet_ok)); then
	newwpw='' zip='' input='' stage='' old=''
	stagetemp newwpw
	genpw "$newwpw" "$wallet_key"
	stagetemp zip
	rm -f "$zip"
	# A .zip name: a zip tool given a name without it appends one.
	zip=$zip.zip
	temps+=("$zip")
	pwjson input '{password: .}'
	pw=''
	ocx db autonomous-database generate-wallet --autonomous-database-id "$adb" --generate-type SINGLE \
		--file "$zip" --from-json "file://$input" >/dev/null || die "the wallet generation failed"
	rm -f "$input"
	# zipinfo prints two header lines, one line per entry and one totals line.
	# Every entry line must describe a regular file ("-"); nothing is filtered out.
	# Each listing must succeed in full before it is read.
	z=$(unzip -Z1 "$zip") || die "could not list the wallet zip"
	[[ -n $z ]] || die "the wallet zip is empty"
	mapfile -t names <<<"$z"
	z=$(unzip -Z "$zip") || die "could not list the wallet zip"
	mapfile -t lines <<<"$z"
	((${#names[@]} > 0 && ${#lines[@]} == ${#names[@]} + 3)) || die "the wallet zip listing has an unexpected shape"
	for entry in "${lines[@]:2:${#names[@]}}"; do
		[[ $entry == -* ]] || die "the wallet zip holds an entry that is not a regular file"
	done
	for entry in "${names[@]}"; do
		wallet_name_ok "$entry" || die "the wallet zip holds an unexpected entry"
	done
	stagetemp stage -d
	unzip -q "$zip" -d "$stage" || die "could not unpack the wallet"
	rm -f "$zip"
	odd=$(find "$stage" -mindepth 1 ! -type f) || die "could not list the unpacked wallet"
	[[ -z $odd ]] || die "the unpacked wallet holds an entry that is not a regular file"
	[[ -f $stage/cwallet.sso && -f $stage/tnsnames.ora ]] || die "the wallet lacks cwallet.sso or tnsnames.ora"
	find "$stage" -type f -exec chmod 600 {} +
	check_service "$stage"
	# The candidate's digest is taken in staging (its paths are relative), before the
	# installed wallet and its password are replaced: a failed digest keeps that pair.
	wallet_sum "$stage"
	w_sha=$wsum
	# The swap: the old wallet and its password go to staging (removed on exit).
	verb=wrote
	if exists "$wallet_dir" || exists "$wallet_pw_file"; then verb=replaced; fi
	stagetemp old -d
	if exists "$wallet_dir"; then mv "$wallet_dir" "$old/wallet"; fi
	mv "$stage" "$wallet_dir"
	mv "$newwpw" "$wallet_pw_file"
	changed "$verb the wallet $wallet_name and its password file $wallet_key"
	set_binding_wallet "$adb" "$w_sha"
	changed "recorded the wallet's provenance in $binding_file"
	say "wallet $wallet_name: generated"
	say "key file $wallet_key: written"
else
	check_service "$wallet_dir"
	say "wallet $wallet_name: kept"
fi

# The derived copy for later tasks, rewritten on every successful run. It is
# published through an exclusive temporary file in its own directory; other keys
# are kept. It is read again here, and an unreadable or malformed copy is left as it is.
[[ ! -L $local_dir && -d $local_dir ]] || die "$local_dir is a symlink or not a directory"
# The read, merge and rename run under .local/test-db.json.lock, which
# scripts/dev-db.sh takes too, so neither drops the other's key. It is never
# taken over: a lock left by a run that died is removed by hand. It is held
# only around the read, merge and rename, so a short bounded wait is enough.
copy_wait=10
until mkdir "$copy_lock" 2>/dev/null; do
	((copy_wait > 0)) || die "another run holds the lock $copy_lock (if none is running, remove that directory)"
	sleep 1
	copy_wait=$((copy_wait - 1))
done
own_copy_lock=1
read_copy
t=$(mktemp "$local_dir/.test-db.json.XXXXXXXX") || die "could not create a temporary file in $local_dir"
tempfiles+=("$t")
jq --arg t "$tenancy" --arg c "$comp" --arg a "$adb" --arg w "$wallet_dir" --arg n "$alias" --arg s "$w_sha" \
	'.oracle = ((.oracle | if type == "object" then . else {} end) + {tenancy_ocid: $t, compartment_ocid: $c, adb_ocid: $a, wallet_dir: $w, connect: $n, wallet_adb_ocid: $a, wallet_sha256: $s})' <<<"$prev" >"$t"
mv -f "$t" "$copy_file"
say "connect $alias: recorded in $copy_file"
# The copy lock is released here: the account phase's tool merges its own keys
# into the copy under the same lock.
release_copy_lock

if ((oci_only)); then
	say "done (--oci-only: the account phase was not run)"
	exit 0
fi

# The account phase. The manual steps of its stops; each prints no id.
account_step="$ocid_check. Then, as ADMIN, in the console's SQL tool, drop the user am_test_admin, then run the script again, which creates it with the password in $acct_file"
admin_pw_step="$ocid_check. Then set ADMIN's password there to the value already in $admin_file (the password change also unlocks ADMIN), then run the script again. No tool rewrites the key file; read the value from the file yourself and never paste it into a chat or an agent's prompt. If the console refuses that value, as it refuses a recent password, take this step instead: $newpw_step"
admin_locked_step="$ocid_check. Then $newpw_step. The database is kept: change nothing else"
acct_race_step() {
	printf '%s' "keep $acct_file and run the script again; the next run uses it as any key file that exists"
}

# The tool is built first, in this script's own environment (no password in it),
# before the key file is generated and before any credential is loaded. go run is
# not used: its exit status is not the program's.
bin=''
stagetemp bin
rm -f "$bin"
(cd "$root" && go build -o "$bin" "$adbsetup_pkg") || die "the build of $adbsetup_pkg (go build) failed; the account phase loaded nothing and wrote nothing"

if exists "$acct_file"; then
	secure "$acct_file" file
	say "key file $acct_key: kept"
else
	newapw=''
	stagetemp newapw
	genpw "$newapw" "$acct_key"
	pw=''
	put "$newapw" "$acct_file" acct_race_step
	changed "wrote the account key file $acct_file"
	say "key file $acct_key: written"
fi

# with-keys.sh replaces itself with the binary (exec): the status read here is
# the binary's own. A failure of the wrapper itself (exit 1) is "any other status".
set +e
bash "$root/scripts/with-keys.sh" "$admin_key" "$acct_key" -- "$bin" --keys-dir "$keys_dir" --local-dir "$local_dir"
st=$?
set -e
case $st in
0) say "done" ;;
5) stop "the account am_test_admin exists and its login with the key file's password was refused" "$account_step" ;;
6) stop "ADMIN's login was refused as a wrong password" "$admin_pw_step" ;;
7) stop "ADMIN is locked, or its password has expired or expires soon" "$admin_locked_step" ;;
3) die "the wallet connection to the database failed before any login was answered; the design's fallback (TLS without a wallet, plus an access list) needs Eric, because it publishes an address" ;;
4) die "adbsetup failed (its own output above names the item or the code)" ;;
*) die "the account phase failed with status $st" ;;
esac
