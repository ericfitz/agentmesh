#!/usr/bin/env bash
# Loads sourceable key files from the keys directory and runs a command with them.
#
#   scripts/with-keys.sh [--scan <dir>] NAME... -- command...
#
# Each NAME is a file ~/.keys/NAME holding one line: export NAME='<value>'.
# Without --scan the command replaces this script (exec). With --scan the
# command is run, and afterwards every regular file under <dir> is searched
# for each loaded value; a hit fails the run naming the file and the NAME.
# No value is ever printed or passed as an argument.
# AGENTMESH_KEYS_DIR overrides the keys directory for self-tests only: it is
# honored only when AGENTMESH_KEYS_SELFTEST=1, and refused otherwise.
# The scan finds literal copies of a value only: encoded copies, the command's
# own output and files outside <dir> are not covered, so a clean scan is not
# proof that nothing leaked.
set -euo pipefail

die() {
	echo "with-keys: $*" >&2
	exit 1
}

usage() {
	die "usage: with-keys.sh [--scan <dir>] NAME... -- command..."
}

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=scripts/lib/filestat.sh
. "$here/lib/filestat.sh"

scan_dir=""
if [[ ${1:-} == "--scan" ]]; then
	[[ $# -ge 2 ]] || usage
	scan_dir=$2
	shift 2
	[[ ! -L $scan_dir ]] || die "scan directory $scan_dir is a symlink"
	[[ -d $scan_dir ]] || die "scan directory $scan_dir does not exist or is not a directory"
fi

names=()
while [[ $# -gt 0 && $1 != "--" ]]; do
	names+=("$1")
	shift
done
[[ ${1:-} == "--" ]] || usage
shift
[[ ${#names[@]} -gt 0 ]] || usage
[[ $# -gt 0 ]] || usage

if [[ -n ${AGENTMESH_KEYS_DIR:-} ]]; then
	[[ ${AGENTMESH_KEYS_SELFTEST:-} == 1 ]] ||
		die "AGENTMESH_KEYS_DIR is set but AGENTMESH_KEYS_SELFTEST is not 1; the override is for self-tests only"
	keys_dir=$AGENTMESH_KEYS_DIR
else
	keys_dir=$HOME/.keys
fi
uid=$(id -u)

[[ ! -L $keys_dir ]] || die "keys directory $keys_dir is a symlink"
[[ -d $keys_dir ]] || die "keys directory $keys_dir does not exist"
dstat=$(file_mode_owner "$keys_dir") || die "cannot read the mode and owner of keys directory $keys_dir"
read -r dmode downer <<<"$dstat"
[[ $dmode == 700 ]] || die "keys directory $keys_dir has mode $dmode, want 700"
[[ $downer == "$uid" ]] || die "keys directory $keys_dir is not owned by the caller"

# Trace and verbose output stay off for the rest of this process, which holds
# exported credentials: they would print a value. The command is started through
# env without SHELLOPTS and BASHOPTS, so a child bash does not inherit tracing.
set +xv

for name in "${names[@]}"; do
	[[ $name =~ ^[A-Z][A-Z0-9_]*$ ]] || die "key name '$name' is not of the form [A-Z][A-Z0-9_]*"
	file=$keys_dir/$name
	[[ ! -L $file ]] || die "key file $file is a symlink"
	[[ -e $file ]] || die "key file $file does not exist"
	[[ -f $file ]] || die "key file $file is not a regular file"
	fstat=$(file_mode_owner "$file") || die "cannot read the mode and owner of key file $file"
	read -r fmode fowner <<<"$fstat"
	[[ $fmode == 600 ]] || die "key file $file has mode $fmode, want 600"
	[[ $fowner == "$uid" ]] || die "key file $file is not owned by the caller"
	# An inherited value must not hide a file that fails to set it.
	unset "$name"
	# No trace or verbose output while the file is read, and no output at all:
	# a malformed file's error messages would carry part of the value.
	# shellcheck disable=SC1090
	if ! source "$file" >/dev/null 2>&1; then
		die "key file $file failed to load"
	fi
	[[ -n ${!name:-} ]] || die "key file $file did not set a non-empty $name"
	export "${name?}"
done

if [[ -z $scan_dir ]]; then
	exec env -u SHELLOPTS -u BASHOPTS "$@"
fi

set +e
env -u SHELLOPTS -u BASHOPTS "$@"
status=$?
set -e
[[ ! -L $scan_dir ]] || die "scan directory $scan_dir became a symlink while the command ran"
[[ -d $scan_dir ]] || die "scan directory $scan_dir is no longer a directory"

hits=0
errors=0
list=$(mktemp)
trap 'rm -f "$list"' EXIT
if ! find "$scan_dir" -type f -print0 >"$list" 2>/dev/null; then
	echo "with-keys: scan of $scan_dir is incomplete: find could not traverse all of it" >&2
	errors=$((errors + 1))
fi
while IFS= read -r -d '' f; do
	for name in "${names[@]}"; do
		# The value reaches grep on a file descriptor, never as an argument.
		set +e
		grep -F -q -f <(printf '%s\n' "${!name}") -- "$f" 2>/dev/null
		rc=$?
		set -e
		if ((rc == 0)); then
			echo "with-keys: $f holds the value of $name" >&2
			hits=$((hits + 1))
		elif ((rc > 1)); then
			echo "with-keys: could not read $f" >&2
			errors=$((errors + 1))
			break
		fi
	done
done <"$list"

if ((errors > 0)); then
	echo "with-keys: scan of $scan_dir is incomplete ($errors error(s))" >&2
	exit 1
fi
if ((hits > 0)); then
	echo "with-keys: scan of $scan_dir found $hits key value(s)" >&2
	exit 1
fi
exit "$status"
