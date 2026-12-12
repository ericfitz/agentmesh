#!/usr/bin/env bash
# Sourced by the self-tests of provision-test-adb.sh and test-preflight.sh: the
# one helper that writes the self-test marker .agentmesh-selftest-keys.
#
#   selftest_mark_keys <root> <dir>
#
# <root> is the calling self-test's own temporary root (made with mktemp);
# <dir> is a keys directory that the self-test made under it. The marker lets
# a script honor its self-test overrides (ADBSETUP_PKG, DEV_DB_CMD) for that
# directory, so it is written nowhere else: <dir> must lie under <root> by
# physical path (cd -P, pwd -P; the root followed by a slash, so a sibling
# whose name begins with the root's name does not pass), must not be a
# symlink, and must not be $HOME/.keys by device and inode (-ef). Anything
# else is refused before anything is written. The real ~/.keys never holds
# the marker.

selftest_mark_keys() {
	local root=${1:-} dir=${2:-} proot pdir
	if [[ -z $root || -z $dir ]]; then
		echo "selftest_mark_keys: usage: selftest_mark_keys <root> <dir>" >&2
		return 1
	fi
	if [[ -L $dir ]]; then
		echo "selftest_mark_keys: $dir is a symlink; no marker written" >&2
		return 1
	fi
	if [[ ! -d $dir || ! -d $root ]]; then
		echo "selftest_mark_keys: $dir or $root is not a directory; no marker written" >&2
		return 1
	fi
	if [[ $dir -ef ${HOME:-/nonexistent}/.keys ]]; then
		echo "selftest_mark_keys: $dir is \$HOME/.keys; no marker written" >&2
		return 1
	fi
	proot=$(cd -P -- "$root" && pwd -P) || return 1
	pdir=$(cd -P -- "$dir" && pwd -P) || return 1
	if [[ $pdir != "$proot"/* ]]; then
		echo "selftest_mark_keys: $dir does not lie under the self-test's root $root; no marker written" >&2
		return 1
	fi
	(umask 077 && : >"$pdir/.agentmesh-selftest-keys")
}
